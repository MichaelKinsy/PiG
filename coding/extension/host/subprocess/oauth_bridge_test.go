package subprocess

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding/extension"
)

// oauthProxyRig wires a host-side Conn to a raw client net.Conn that a test
// drives as the extension side of the oauth protocol.
type oauthProxyRig struct {
	host   *Host
	me     *managedExt
	client net.Conn
}

func newOAuthProxyRig(t *testing.T) *oauthProxyRig {
	t.Helper()
	// net.Pipe avoids the ~104-char unix-socket path limit that long test names
	// blow past on macOS; framing works over any stream.
	serverConn, client := net.Pipe()

	ctx, cancel := context.WithCancel(context.Background())
	conn := NewConn("example-extension", serverConn)
	conn.Start(ctx)

	me := withConn(&managedExt{config: ExtConfig{Name: "example-extension"}}, conn)
	host := &Host{}

	t.Cleanup(func() {
		me.shuttingDown.Store(true)
		cancel()
		if err := client.Close(); err != nil {
			t.Errorf("close OAuth test peer: %v", err)
		}
		if err := conn.Close("test done"); err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, net.ErrClosed) && !errors.Is(err, io.ErrClosedPipe) {
			t.Errorf("close OAuth test host: %v", err)
		}
	})
	return &oauthProxyRig{host: host, me: me, client: client}
}

func writeFramed(t *testing.T, w net.Conn, env Envelope) {
	t.Helper()
	data, err := json.Marshal(env)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var l [4]byte
	binary.BigEndian.PutUint32(l[:], uint32(len(data)))
	if _, err := w.Write(l[:]); err != nil {
		t.Fatalf("write len: %v", err)
	}
	if _, err := w.Write(data); err != nil {
		t.Fatalf("write payload: %v", err)
	}
}

func readFramed(t *testing.T, r net.Conn) Envelope {
	t.Helper()
	env, err := tryReadFramed(r)
	if err != nil {
		t.Fatalf("read framed: %v", err)
	}
	return env
}

// tryReadFramed reads one framed envelope, returning an error instead of failing
// the test, for looping fake-extension goroutines that exit when the host closes
// the connection at cleanup.
func tryReadFramed(r net.Conn) (Envelope, error) {
	_ = r.SetReadDeadline(time.Now().Add(3 * time.Second))
	var l [4]byte
	if _, err := io.ReadFull(r, l[:]); err != nil {
		return Envelope{}, err
	}
	buf := make([]byte, binary.BigEndian.Uint32(l[:]))
	if _, err := io.ReadFull(r, buf); err != nil {
		return Envelope{}, err
	}
	var env Envelope
	if err := json.Unmarshal(buf, &env); err != nil {
		return Envelope{}, err
	}
	return env, nil
}

func TestOAuthCallbackInitiationFollowsRealCallbackEntry(t *testing.T) {
	tests := []struct {
		name string
		run  func(oauthLoginSession, context.Context) error
	}{
		{name: "prompt", run: func(session oauthLoginSession, ctx context.Context) error {
			_, err := session.OnPrompt(ctx, ai.OAuthPrompt{})
			return err
		}},
		{name: "select", run: func(session oauthLoginSession, ctx context.Context) error {
			_, err := session.OnSelect(ctx, ai.OAuthSelectPrompt{})
			return err
		}},
		{name: "manual code", run: func(session oauthLoginSession, ctx context.Context) error {
			_, err := session.OnManualCodeInput(ctx, ai.AuthManualCodePrompt{})
			return err
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			entered := false
			callback := func() (string, error) {
				entered = true
				return "ok", nil
			}
			session := initiatedOAuthLoginSession(ai.OAuthLoginCallbacks{
				OnPrompt:          func(ai.OAuthPrompt) (string, error) { return callback() },
				OnSelect:          func(ai.OAuthSelectPrompt) (string, error) { return callback() },
				OnManualCodeInput: callback,
			})
			ctx := extension.WithCallInitiation(context.Background(), func() {
				if !entered {
					t.Error("OAuth lane released before real callback entry")
				}
			})
			if err := test.run(session, ctx); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// GetAPIKey is deterministic in credentials, so the proxy caches the resolved
// bearer and only re-RPCs when credentials change.
func TestOAuthProxy_GetAPIKeyCachesPerCredential(t *testing.T) {
	rig := newOAuthProxyRig(t)
	p := &oauthProxy{host: rig.host, me: rig.me, name: "example-extension", cfg: ProviderOAuthConfig{HasGetAPIKey: true}}

	var reqCount atomic.Int32
	go func() {
		for {
			req, err := tryReadFramed(rig.client)
			if err != nil || req.Request == nil || req.Request.Method != MethodOAuthGetAPIKey {
				return
			}
			reqCount.Add(1)
			var w OAuthCredentialsWire
			_ = json.Unmarshal(req.Request.Args, &w)
			res, _ := json.Marshal(OAuthAPIKeyResult{APIKey: "key-for-" + w.Access})
			writeFramed(t, rig.client, Envelope{Type: MsgResponse, ID: req.ID, Response: &ResponsePayload{Result: res}})
		}
	}()

	creds1 := ai.OAuthCredentials{Access: "a1", Expires: 1}
	if got := p.GetAPIKey(creds1); got != "key-for-a1" {
		t.Fatalf("GetAPIKey(a1) = %q", got)
	}
	if got := p.GetAPIKey(creds1); got != "key-for-a1" { // served from cache
		t.Fatalf("GetAPIKey(a1) cached = %q", got)
	}
	if got := p.GetAPIKey(ai.OAuthCredentials{Access: "a2", Expires: 2}); got != "key-for-a2" {
		t.Fatalf("GetAPIKey(a2) = %q", got)
	}
	if n := reqCount.Load(); n != 2 {
		t.Fatalf("get_api_key RPCs = %d, want 2 (the repeat of a1 must hit the cache)", n)
	}
}

// Login publishes the host callbacks, sends oauth_login, and while it is in
// flight the extension's oauth.cb.* calls route back through handleIncoming to
// those callbacks; a value-returning prompt round-trips to the extension.
func TestOAuthProxy_LoginRelaysCallbacks(t *testing.T) {
	rig := newOAuthProxyRig(t)
	go rig.host.handleIncoming(rig.me, rig.me.connection())

	p := &oauthProxy{host: rig.host, me: rig.me, name: "example-provider", cfg: ProviderOAuthConfig{HasLogin: true}}

	// The provider name ("example-provider") is deliberately distinct from the
	// extension name (rig.me.config.Name == "example-extension"): the login session must be
	// keyed by extension name so the oauth.cb.* calls, which carry only the
	// extension identity, route back. Equal names would mask that regression.

	deviceCh := make(chan ai.OAuthDeviceCodeInfo, 1)
	cb := ai.OAuthLoginCallbacks{
		OnDeviceCode: func(i ai.OAuthDeviceCodeInfo) { deviceCh <- i },
		OnPrompt:     func(pr ai.OAuthPrompt) (string, error) { return "typed:" + pr.Message, nil },
	}

	type loginRes struct {
		creds ai.OAuthCredentials
		err   error
	}
	done := make(chan loginRes, 1)
	go func() {
		creds, err := p.Login(cb)
		done <- loginRes{creds, err}
	}()

	// Extension side.
	req := readFramed(t, rig.client)
	if req.Request == nil || req.Request.Method != MethodOAuthLogin {
		t.Fatalf("first request = %+v, want oauth_login", req.Request)
	}
	// Fire onDeviceCode, then read its ack.
	dc, _ := json.Marshal(OAuthDeviceCodeInfoWire{UserCode: "WXYZ", VerificationURI: "https://verify"})
	writeFramed(t, rig.client, Envelope{Type: MsgCall, ID: "cb1", Call: &CallPayload{Method: CallOAuthOnDeviceCode, Args: dc}})
	if ack := readFramed(t, rig.client); ack.Type != MsgCallResult || ack.ID != "cb1" {
		t.Fatalf("onDeviceCode ack = %+v", ack)
	}
	// Prompt, then read the returned value.
	pr, _ := json.Marshal(OAuthPromptWire{Message: "URL"})
	writeFramed(t, rig.client, Envelope{Type: MsgCall, ID: "cb2", Call: &CallPayload{Method: CallOAuthOnPrompt, Args: pr}})
	promptRes := readFramed(t, rig.client)
	if promptRes.CallResult == nil || promptRes.CallResult.Result == nil {
		t.Fatalf("onPrompt result = %+v", promptRes.CallResult)
	}
	var inp OAuthInputResult
	if err := json.Unmarshal(promptRes.CallResult.Result, &inp); err != nil {
		t.Fatalf("unmarshal prompt result: %v", err)
	}
	// Respond to login with creds echoing the prompt value.
	credWire, _ := json.Marshal(OAuthCredentialsWire{Access: inp.Value, Expires: 999})
	writeFramed(t, rig.client, Envelope{Type: MsgResponse, ID: req.ID, Response: &ResponsePayload{Result: credWire}})

	select {
	case dc := <-deviceCh:
		if dc.UserCode != "WXYZ" || dc.VerificationURI != "https://verify" {
			t.Fatalf("device code not relayed to host callback: %+v", dc)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("onDeviceCode never reached the host callback")
	}

	res := <-done
	if res.err != nil {
		t.Fatalf("login error: %v", res.err)
	}
	if res.creds.Access != "typed:URL" {
		t.Fatalf("login creds Access = %q, want the round-tripped prompt value", res.creds.Access)
	}
}

// RefreshToken RPCs oauth_refresh and returns the refreshed credentials.
func TestOAuthProxy_RefreshToken(t *testing.T) {
	rig := newOAuthProxyRig(t)
	p := &oauthProxy{host: rig.host, me: rig.me, name: "example-extension", cfg: ProviderOAuthConfig{HasRefresh: true}}

	go func() {
		req := readFramed(t, rig.client)
		if req.Request == nil || req.Request.Method != MethodOAuthRefresh {
			return
		}
		res, _ := json.Marshal(OAuthCredentialsWire{Access: "fresh", Refresh: "r2", Expires: 42})
		writeFramed(t, rig.client, Envelope{Type: MsgResponse, ID: req.ID, Response: &ResponsePayload{Result: res}})
	}()

	got, err := p.RefreshToken(ai.OAuthCredentials{Access: "stale", Refresh: "r1"})
	if err != nil {
		t.Fatalf("RefreshToken: %v", err)
	}
	if got.Access != "fresh" || got.Refresh != "r2" || got.Expires != 42 {
		t.Fatalf("RefreshToken = %+v", got)
	}
}

// A provider that does not opt into a credential store must not satisfy
// ai.OAuthCredentialStore, so core falls back to auth.json; one that does must.
func TestOAuthProxy_CredentialStoreIsConditional(t *testing.T) {
	base := &oauthProxy{name: "example-extension", cfg: ProviderOAuthConfig{}}
	if _, ok := any(base).(ai.OAuthCredentialStore); ok {
		t.Fatal("plain oauthProxy must not implement OAuthCredentialStore")
	}
	withStore := &oauthProxyWithStore{oauthProxy: base}
	if _, ok := any(withStore).(ai.OAuthCredentialStore); !ok {
		t.Fatal("oauthProxyWithStore must implement OAuthCredentialStore")
	}
}

// oauth.cb.onManualCodeInput answers a flow's manual_code prompt with its message and placeholder when the call carries them (Pi showAuthPrompt,
// interactive-mode.ts:6282-6283), and with Pi's default message when it carries none; a caller without a prompt callback is answered through its plain manual-code input.
func TestOAuthManualCodeCallbackCarriesThePrompt(t *testing.T) {
	prompts := func(got *[]ai.AuthManualCodePrompt, plain *int) ai.OAuthLoginCallbacks {
		return ai.OAuthLoginCallbacks{
			OnManualCodePromptContext: func(_ context.Context, prompt ai.AuthManualCodePrompt) (string, error) {
				*got = append(*got, prompt)
				return "prompted", nil
			},
			OnManualCodeInput: func() (string, error) { *plain++; return "plain", nil },
		}
	}
	answer := func(t *testing.T, callbacks ai.OAuthLoginCallbacks, args string) string {
		t.Helper()
		h := &Host{}
		h.setOAuthLoginSession("ext", callbacks)
		result, err := h.handleOAuthCallback(context.Background(), "ext", &CallPayload{Method: CallOAuthOnManualCodeInput, Args: json.RawMessage(args)})
		if err != nil {
			t.Fatal(err)
		}
		var value OAuthInputResult
		if err := json.Unmarshal(result.Result, &value); err != nil {
			t.Fatal(err)
		}
		return value.Value
	}
	var got []ai.AuthManualCodePrompt
	plain := 0
	if value := answer(t, prompts(&got, &plain), `{"type":"manual_code","message":"Enter the emailed code","placeholder":"123456"}`); value != "prompted" ||
		len(got) != 1 || got[0] != (ai.AuthManualCodePrompt{Message: "Enter the emailed code", Placeholder: "123456"}) || plain != 0 {
		t.Fatalf("a prompt-carrying call answered %q through prompts %+v and %d plain inputs", value, got, plain)
	}
	// A legacy onManualCodeInput() with no prompt is asked as Pi's adaptOAuth does (provider-composer.ts:363): the manual_code prompt "Paste the authorization code".
	got, plain = nil, 0
	for _, args := range []string{``, `{}`, `null`} {
		if value := answer(t, prompts(&got, &plain), args); value != "prompted" {
			t.Fatalf("a call with args %q answered %q, want the prompt callback", args, value)
		}
	}
	if want := (ai.AuthManualCodePrompt{Message: "Paste the authorization code"}); len(got) != 3 || got[0] != want || got[1] != want || got[2] != want || plain != 0 {
		t.Fatalf("promptless calls ran prompts %+v and %d plain inputs, want three %+v", got, plain, want)
	}
	plain = 0
	if value := answer(t, ai.OAuthLoginCallbacks{OnManualCodeInput: func() (string, error) { plain++; return "plain", nil }}, `{"message":"Enter the emailed code"}`); value != "plain" || plain != 1 {
		t.Fatalf("a caller without a prompt callback answered %q after %d plain inputs", value, plain)
	}
}

func TestAttachProviderOperations_WiresOAuthCallbacks(t *testing.T) {
	rig := newOAuthProxyRig(t)
	go func() {
		for {
			req, err := tryReadFramed(rig.client)
			if err != nil || req.Request == nil {
				return
			}
			switch req.Request.Method {
			case MethodOAuthGetAPIKey:
				var w OAuthCredentialsWire
				_ = json.Unmarshal(req.Request.Args, &w)
				res, _ := json.Marshal(OAuthAPIKeyResult{APIKey: "bridged:" + w.Access})
				writeFramed(t, rig.client, Envelope{Type: MsgResponse, ID: req.ID, Response: &ResponsePayload{Result: res}})
			case MethodOAuthRefresh:
				var w OAuthCredentialsWire
				_ = json.Unmarshal(req.Request.Args, &w)
				res, _ := json.Marshal(OAuthCredentialsWire{Access: "refreshed:" + w.Access, Refresh: w.Refresh, Expires: 9999999999999})
				writeFramed(t, rig.client, Envelope{Type: MsgResponse, ID: req.ID, Response: &ResponsePayload{Result: res}})
			}
		}
	}()

	raw := json.RawMessage(`{"name":"Sub OAuth","oauth":{"name":"Sub OAuth","has_login":true,"has_refresh":true,"has_get_api_key":true}}`)
	var cfg extension.ProviderConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("unmarshal config: %v", err)
	}
	if cfg.OAuth == nil {
		t.Fatal("expected decoded OAuth config")
	}
	rig.host.attachProviderOperations(rig.me, ProviderDecl{Name: "sub-oauth", Config: raw}, &cfg)

	if cfg.OAuth.Login == nil {
		t.Fatal("expected Login callback to be wired")
	}
	if cfg.OAuth.GetAPIKey == nil {
		t.Fatal("expected GetAPIKey callback to be wired")
	}
	if got := cfg.OAuth.GetAPIKey(extension.OAuthCredentials{Access: "tok-1", Expires: 4102444800000}); got != "bridged:tok-1" {
		t.Fatalf("GetAPIKey = %q, want %q", got, "bridged:tok-1")
	}
	if cfg.OAuth.RefreshToken == nil {
		t.Fatal("expected RefreshToken callback to be wired")
	}
	refreshed, err := cfg.OAuth.RefreshToken(t.Context(), extension.OAuthCredentials{Access: "stale", Refresh: "r1", Expires: 1})
	if err != nil {
		t.Fatalf("RefreshToken error: %v", err)
	}
	if refreshed.Access != "refreshed:stale" || refreshed.Refresh != "r1" {
		t.Fatalf("RefreshToken = %+v, want Access=%q Refresh=%q", refreshed, "refreshed:stale", "r1")
	}
	if cfg.OAuth.GetAPIKeyContext == nil {
		t.Fatal("expected GetAPIKeyContext callback to be wired")
	}
	if got, err := cfg.OAuth.GetAPIKeyContext(t.Context(), extension.OAuthCredentials{Access: "tok-1", Expires: 4102444800000}); err != nil || got != "bridged:tok-1" {
		t.Fatalf("GetAPIKeyContext = (%q, %v), want (%q, nil)", got, err, "bridged:tok-1")
	}

	t.Run("has_refresh true and has_get_api_key false leaves GetAPIKey nil", func(t *testing.T) {
		raw := json.RawMessage(`{"name":"Refresh Only","oauth":{"name":"Refresh Only","has_refresh":true,"has_get_api_key":false}}`)
		var cfg extension.ProviderConfig
		if err := json.Unmarshal(raw, &cfg); err != nil {
			t.Fatalf("unmarshal config: %v", err)
		}
		rig.host.attachProviderOperations(rig.me, ProviderDecl{Name: "refresh-only", Config: raw}, &cfg)
		if cfg.OAuth.RefreshToken == nil {
			t.Fatal("expected RefreshToken callback to be wired")
		}
		if cfg.OAuth.GetAPIKey != nil {
			t.Fatal("expected GetAPIKey to remain nil when has_get_api_key is false")
		}
		if cfg.OAuth.GetAPIKeyContext != nil {
			t.Fatal("expected GetAPIKeyContext to remain nil when has_get_api_key is false")
		}
	})

	t.Run("failing getApiKey RPC propagates error", func(t *testing.T) {
		failRig := newOAuthProxyRig(t)
		go func() {
			req, err := tryReadFramed(failRig.client)
			if err != nil || req.Request == nil {
				return
			}
			writeFramed(t, failRig.client, Envelope{
				Type: MsgResponse,
				ID:   req.ID,
				Response: &ResponsePayload{
					Error: &ErrorInfo{Code: "INTERNAL", Message: "getApiKey exploded"},
				},
			})
		}()

		raw := json.RawMessage(`{"name":"Failing Key","oauth":{"name":"Failing Key","has_get_api_key":true}}`)
		var cfg extension.ProviderConfig
		if err := json.Unmarshal(raw, &cfg); err != nil {
			t.Fatalf("unmarshal config: %v", err)
		}
		failRig.host.attachProviderOperations(failRig.me, ProviderDecl{Name: "failing-key", Config: raw}, &cfg)
		if cfg.OAuth.GetAPIKeyContext == nil {
			t.Fatal("expected GetAPIKeyContext callback to be wired")
		}
		key, err := cfg.OAuth.GetAPIKeyContext(t.Context(), extension.OAuthCredentials{Access: "tok-err", Expires: 4102444800000})
		if err == nil {
			t.Fatalf("expected error from failing getApiKey RPC, got key=%q", key)
		}
		if !strings.Contains(err.Error(), "getApiKey exploded") {
			t.Fatalf("GetAPIKeyContext error = %q, want substring %q", err.Error(), "getApiKey exploded")
		}
		if key != "" {
			t.Fatalf("expected empty key on error, got %q", key)
		}
	})
}
