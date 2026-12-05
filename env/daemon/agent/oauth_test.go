package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestPercentEncodeAndValidateGateway(t *testing.T) {
	if got := PercentEncode("a b&c=d/é"); got != "a%20b%26c%3Dd%2F%C3%A9" {
		t.Fatalf("PercentEncode = %q", got)
	}
	for _, ok := range []string{"https://radius.pi.dev/", "http://localhost:8787", "http://127.0.0.1:9000", "http://[::1]:9000"} {
		if _, err := ValidateGateway(ok); err != nil {
			t.Fatalf("ValidateGateway(%q) unexpected err: %v", ok, err)
		}
	}
	for _, bad := range []string{"http://radius.pi.dev", "http://10.0.0.1:8080", "ftp://localhost"} {
		if _, err := ValidateGateway(bad); err == nil {
			t.Fatalf("ValidateGateway(%q) expected error", bad)
		}
	}
}

func TestRedeemCodeAndRefresh(t *testing.T) {
	var mode atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		switch mode.Load() {
		case 0:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":    "acc",
				"refresh_token":   "ref",
				"expires_in":      60,
				"server_id":       "srv-1",
				"organization_id": "org-1",
				"principal_id":    "usr-1",
				"public_origin":   "https://x.example",
			})
		case 1:
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "server_id_claimed"})
		case 2:
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "server_id_mismatch", "server_id": "bound-id"})
		case 3:
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_grant"})
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	grant, terr := RedeemCode(ctx, srv.Client(), srv.URL, "code-1", "srv-1", "my-box")
	if terr != nil || grant.AccessToken != "acc" || grant.PrincipalID != "usr-1" || grant.ExpiresIn != 60 {
		t.Fatalf("RedeemCode = (%+v, %v)", grant, terr)
	}

	mode.Store(1)
	if _, terr := RedeemCode(ctx, srv.Client(), srv.URL, "code-1", "srv-1", ""); terr == nil || terr.Kind != TokenClaimed {
		t.Fatalf("claimed terr = %+v", terr)
	}

	mode.Store(2)
	if _, terr := RedeemCode(ctx, srv.Client(), srv.URL, "code-1", "srv-1", ""); terr == nil || terr.Kind != TokenMismatch || terr.BoundServerID != "bound-id" {
		t.Fatalf("mismatch terr = %+v", terr)
	}

	mode.Store(3)
	if _, terr := Refresh(ctx, srv.Client(), srv.URL, "ref"); terr == nil || terr.Kind != TokenRejected {
		t.Fatalf("revoked terr = %+v", terr)
	}
}
