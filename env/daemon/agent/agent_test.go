package agent

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

func TestStateRoundTripAndPrivateCredentials(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	st := NewState(dir)
	if cfg, err := st.Agent(); err != nil || cfg != nil {
		t.Fatalf("empty Agent() = (%+v, %v), want (nil, nil)", cfg, err)
	}
	pub := "https://abc.rdtun.example"
	cfg := &AgentConfig{
		Gateway:        "https://radius.example",
		ServerID:       "s",
		OrganizationID: "o",
		PrincipalID:    "p",
		PublicOrigin:   &pub,
		Service:        &ServiceRecord{Kind: "launchd", Name: "dev.pi.env"},
	}
	if err := st.WriteAgent(cfg); err != nil {
		t.Fatalf("WriteAgent: %v", err)
	}
	got, err := st.Agent()
	if err != nil {
		t.Fatalf("Agent: %v", err)
	}
	if got.Gateway != cfg.Gateway || got.ServerID != cfg.ServerID || got.OrganizationID != cfg.OrganizationID ||
		got.PrincipalID != cfg.PrincipalID || got.PublicOrigin == nil || *got.PublicOrigin != pub ||
		got.Service == nil || *got.Service != *cfg.Service {
		t.Fatalf("Agent() = %+v, want %+v", got, cfg)
	}
	creds := &Credentials{AccessToken: "a", RefreshToken: "r", ExpiresAt: 5}
	if err := st.WriteCredentials(creds); err != nil {
		t.Fatalf("WriteCredentials: %v", err)
	}
	gotCreds, err := st.Credentials()
	if err != nil || *gotCreds != *creds {
		t.Fatalf("Credentials() = (%+v, %v), want %+v", gotCreds, err, creds)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(st.Path("credentials.json"))
		if err != nil {
			t.Fatalf("Stat credentials.json: %v", err)
		}
		if mode := info.Mode().Perm(); mode != 0o600 {
			t.Fatalf("credentials.json mode = %o, want 0600", mode)
		}
	}
}

func TestOriginAdmits(t *testing.T) {
	const forward = "https://fwd--abc--x1.rdtun.example"
	if got := classifyOrigin(forward, forward); got != sourceForward {
		t.Fatalf("classifyOrigin(forward) = %v, want sourceForward", got)
	}
	if got := classifyOrigin("https://fwd--abc--y2.rdtun.example", forward); got != sourceMachine {
		t.Fatalf("classifyOrigin(sibling) = %v, want sourceMachine", got)
	}
	if got := classifyOrigin("https://fwd--abc--y2.rdtun.example", "https://pub--abc--x1.rdtun.example"); got != sourceMachine {
		t.Fatalf("classifyOrigin(sibling from pub) = %v, want sourceMachine", got)
	}
	for _, radius := range []string{
		"https://pub--abc--y2.rdtun.example",
		"https://fwd--other--y2.rdtun.example",
		"https://abc.rdtun.example",
		"https://rdtun.example",
		"http://fwd--abc--y2.rdtun.example",
		"https://fwd--abc--.rdtun.example",
	} {
		if got := classifyOrigin(radius, forward); got != sourceRadius {
			t.Fatalf("classifyOrigin(%q) = %v, want sourceRadius", radius, got)
		}
	}
	for _, elsewhere := range []string{
		"https://example.com",
		"null",
		"https://rdtun.example.evil.com",
		"https://evilrdtun.example",
	} {
		if got := classifyOrigin(elsewhere, forward); got != sourceElsewhere {
			t.Fatalf("classifyOrigin(%q) = %v, want sourceElsewhere", elsewhere, got)
		}
	}

	check := func(kind, method string, origins []string, want bool) {
		t.Helper()
		if got := Admits(kind, method, origins, forward); got != want {
			t.Fatalf("Admits(%q, %q, %v) = %v, want %v", kind, method, origins, got, want)
		}
	}
	check("ws", "GET", nil, true)
	check("ws", "GET", []string{forward}, true)
	check("ws", "GET", []string{"https://fwd--abc--y2.rdtun.example"}, true)
	check("ws", "GET", []string{"https://example.com"}, false)
	check("ws", "GET", []string{"https://pub--evil--z.rdtun.example"}, false)
	check("ws", "GET", []string{"null"}, false)
	check("http", "POST", []string{"https://accounts.example.com"}, true)
	check("http", "GET", []string{"https://pub--evil--z.rdtun.example"}, true)
	check("http", "POST", []string{"https://pub--evil--z.rdtun.example"}, false)
	check("http", "OPTIONS", []string{"https://pub--evil--z.rdtun.example"}, false)
	check("http", "POST", []string{"https://fwd--abc--y2.rdtun.example"}, true)
}

func TestVisitorsCapsAndTake(t *testing.T) {
	v := NewVisitors()
	sockets := make([]*Visit, 0, MaxVisitorSockets)
	for range MaxVisitorSockets {
		visit := v.Admit("a", VisitSocket, nil)
		if visit == nil {
			t.Fatal("expected socket visit admitted")
		}
		sockets = append(sockets, visit)
	}
	if v.Admit("b", VisitSocket, nil) != nil {
		t.Fatal("expected socket cap reached")
	}
	req := v.Admit("a", VisitRequest, nil)
	if req == nil {
		t.Fatal("requests should count apart from sockets")
	}
	for _, s := range sockets {
		s.Release()
	}
	if s := v.Admit("b", VisitSocket, nil); s == nil {
		t.Fatal("expected slot freed after release")
	} else {
		s.Release()
	}
	req.Release()

	var ended atomic.Int32
	mkEnd := func() func() { return func() { ended.Add(1) } }
	v1 := v.Admit("a", VisitSocket, mkEnd())
	v2 := v.Admit("a", VisitRequest, mkEnd())
	other := v.Admit("b", VisitSocket, mkEnd())
	defer other.Release()
	for _, end := range v.Take("a") {
		end()
	}
	if ended.Load() != 2 || !v1.Ended() || !v2.Ended() || other.Ended() {
		t.Fatalf("ended=%d v1=%v v2=%v other=%v", ended.Load(), v1.Ended(), v2.Ended(), other.Ended())
	}
	if len(v.Take("a")) != 0 {
		t.Fatal("expected no remaining visits for a")
	}
}

func TestForwardsLifecycleLimitsAndVisitors(t *testing.T) {
	origin := "https://0123abcd.rdtun.example"
	path := filepath.Join(t.TempDir(), "forwards.json")
	store, err := OpenForwards(path, &origin)
	if err != nil {
		t.Fatalf("OpenForwards: %v", err)
	}
	tag := map[string]any{"p2": "i", "session": "s"}
	res, ferr := store.Handle("forwardSet", map[string]any{"port": 5173, "tag": tag})
	if ferr != nil {
		t.Fatalf("forwardSet: %v", ferr)
	}
	fwd := res["forward"].(map[string]any)
	id := fwd["id"].(string)
	if len(id) != 10 || !validForwardID(id) {
		t.Fatalf("id = %q", id)
	}
	if fwd["url"] != "https://fwd--0123abcd--"+id+".rdtun.example" {
		t.Fatalf("url = %v", fwd["url"])
	}
	if _, hasPub := fwd["publicUrl"]; hasPub {
		t.Fatalf("unexpected publicUrl on private forward: %v", fwd["publicUrl"])
	}

	// Idempotent update by port + tag.
	again, ferr := store.Handle("forwardSet", map[string]any{"port": 5173, "tag": tag, "public": true, "name": "vite"})
	if ferr != nil {
		t.Fatalf("forwardSet again: %v", ferr)
	}
	againFwd := again["forward"].(map[string]any)
	if againFwd["id"] != id || againFwd["publicUrl"] != "https://pub--0123abcd--"+id+".rdtun.example" {
		t.Fatalf("again = %+v", againFwd)
	}

	// Visitor admitted to public forward is ended when port changes, public turns off, or forward is removed.
	var ended atomic.Int32
	kind, _, visit := store.Admit(id, VisitSocket, func() { ended.Add(1) })
	if kind != AdmissionAdmitted || visit == nil {
		t.Fatalf("Admit = %v", kind)
	}
	// Rename does not end visitor.
	if _, ferr := store.Handle("forwardSet", map[string]any{"id": id, "port": 5173, "name": "renamed"}); ferr != nil {
		t.Fatalf("rename: %v", ferr)
	}
	if visit.Ended() {
		t.Fatal("rename should not end visitor")
	}
	// Port change ends visitor.
	if _, ferr := store.Handle("forwardSet", map[string]any{"id": id, "port": 5174}); ferr != nil {
		t.Fatalf("port change: %v", ferr)
	}
	if !visit.Ended() || ended.Load() != 1 {
		t.Fatalf("port change should end visitor: ended=%v count=%d", visit.Ended(), ended.Load())
	}

	// Remove by tag.
	rem, ferr := store.Handle("forwardRemove", map[string]any{"tag": tag})
	if ferr != nil || rem["removed"] != 1 {
		t.Fatalf("forwardRemove = (%+v, %v)", rem, ferr)
	}

	// Validation: port 0, long name, missing id, >50 forwards, empty remove.
	if _, ferr := store.Handle("forwardSet", map[string]any{"port": 0}); ferr == nil || ferr.Code != "EINVAL" {
		t.Fatalf("port 0 ferr = %v", ferr)
	}
	if _, ferr := store.Handle("forwardSet", map[string]any{"port": 1, "name": strings.Repeat("x", 41)}); ferr == nil || ferr.Code != "EINVAL" {
		t.Fatalf("long name ferr = %v", ferr)
	}
	if _, ferr := store.Handle("forwardSet", map[string]any{"port": 1, "id": "nope"}); ferr == nil || ferr.Code != "ENOENT" {
		t.Fatalf("missing id ferr = %v", ferr)
	}
	for port := 1; port <= 50; port++ {
		if _, ferr := store.Handle("forwardSet", map[string]any{"port": port}); ferr != nil {
			t.Fatalf("port %d: %v", port, ferr)
		}
	}
	if _, ferr := store.Handle("forwardSet", map[string]any{"port": 51}); ferr == nil || ferr.Code != "EINVAL" {
		t.Fatalf("51st forward ferr = %v", ferr)
	}
	if _, ferr := store.Handle("forwardRemove", map[string]any{}); ferr == nil || ferr.Code != "EINVAL" {
		t.Fatalf("empty remove ferr = %v", ferr)
	}
}
