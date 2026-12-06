package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestRelayHostOwnerHTTP404AndForwardProxy(t *testing.T) {
	// Local target HTTP server behind the forward.
	localSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Seen-Host", r.Header.Get("X-Forwarded-Host"))
		_, _ = io.WriteString(w, "hello-from-local:"+r.URL.Path)
	}))
	defer localSrv.Close()
	_, portStr, _ := strings.Cut(strings.TrimPrefix(localSrv.URL, "http://"), ":")
	localPort, _ := strconv.Atoi(portStr)

	st := NewState(filepath.Join(t.TempDir(), "state"))
	origin := "https://abc.rdtun.example"
	fwds, err := OpenForwards(st.Path("forwards.json"), &origin)
	if err != nil {
		t.Fatalf("OpenForwards: %v", err)
	}
	res, ferr := fwds.Handle("forwardSet", map[string]any{"port": localPort, "public": true})
	if ferr != nil {
		t.Fatalf("forwardSet: %v", ferr)
	}
	fwdID := res["forward"].(map[string]any)["id"].(string)

	// Fake Radius relay server speaking pi-server.host.v5.
	upgrader := websocket.Upgrader{Subprotocols: []string{hostSubprotocol}}
	done := make(chan error, 1)
	relaySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			done <- err
			return
		}
		defer func() { _ = conn.Close() }()

		// 1. Owner HTTP request with no forward -> 404 "This machine runs pi-env without Pi."
		id1 := "0123abcd-4567-4890-abcd-ef0123456789"
		_ = conn.WriteJSON(map[string]any{
			"version":       2,
			"type":          "connection_open",
			"connection_id": id1,
			"kind":          "http",
			"principal":     map[string]any{"kind": "user", "id": "usr-1", "organization_id": "org-1"},
		})
		_, msg, err := conn.ReadMessage()
		if err != nil {
			done <- err
			return
		}
		var resp1 map[string]any
		_ = json.Unmarshal(msg, &resp1)
		if resp1["status"] != float64(404) {
			done <- err
			return
		}
		// Drain body + end frames.
		_, _, _ = conn.ReadMessage()
		_, _, _ = conn.ReadMessage()

		// 2. Anonymous HTTP request to the public forward -> 200 "hello-from-local:/ping"
		id2 := "1123abcd-4567-4890-abcd-ef0123456789"
		_ = conn.WriteJSON(map[string]any{
			"version":       2,
			"type":          "connection_open",
			"connection_id": id2,
			"kind":          "http",
			"forward":       fwdID,
			"public_origin": "https://pub--abc--" + fwdID + ".rdtun.example",
			"principal":     nil,
			"request": map[string]any{
				"method":  "GET",
				"path":    "/ping",
				"headers": [][2]string{},
			},
		})
		_, msg, err = conn.ReadMessage()
		if err != nil {
			done <- err
			return
		}
		var resp2 map[string]any
		_ = json.Unmarshal(msg, &resp2)
		if resp2["status"] != float64(200) {
			done <- err
			return
		}
		_, dataFrame, err := conn.ReadMessage()
		if err != nil {
			done <- err
			return
		}
		if string(dataFrame[DataHeaderBytes:]) != "hello-from-local:/ping" {
			done <- err
			return
		}
		_, _, _ = conn.ReadMessage() // FrameEnd
		done <- nil
	}))
	defer relaySrv.Close()

	creds := Credentials{AccessToken: "tok", RefreshToken: "ref", ExpiresAt: NowMS() + 3600_000}
	_ = st.WriteCredentials(&creds)
	cfg := &AgentConfig{
		Gateway:        relaySrv.URL,
		ServerID:       "srv-1",
		OrganizationID: "org-1",
		PrincipalID:    "usr-1",
		PublicOrigin:   &origin,
	}
	ra := &RelayAgent{
		State:    st,
		Config:   cfg,
		Tokens:   NewTokens(st, relaySrv.URL, creds, relaySrv.Client(), nil),
		Forwards: fwds,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	relayDone := make(chan struct{})
	go func() {
		defer close(relayDone)
		_ = ra.RunRelay(ctx)
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("relay test failed: %v", err)
		}
		cancel()
		<-relayDone
	case <-ctx.Done():
		t.Fatal("timed out waiting for relay test")
	}
}
