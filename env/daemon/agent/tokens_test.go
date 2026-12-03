package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
)

func TestUUIDAndDataFrameRoundTrip(t *testing.T) {
	id := "0123abcd-4567-4890-abcd-ef0123456789"
	if !ValidConnectionID(id) {
		t.Fatalf("ValidConnectionID(%q) = false", id)
	}
	if ValidConnectionID("0123ABCD-4567-4890-abcd-ef0123456789") {
		t.Fatal("uppercase UUID should be rejected")
	}
	u := ParseUUID(id)
	if got := FormatUUID(u[:]); got != id {
		t.Fatalf("FormatUUID = %q, want %q", got, id)
	}
	frame := EncodeDataFrame(id, FrameBinary, []byte("abc"))
	if len(frame) != DataHeaderBytes+3 || frame[0] != ProtocolVersion || frame[1] != FrameBinary ||
		FormatUUID(frame[2:DataHeaderBytes]) != id || string(frame[DataHeaderBytes:]) != "abc" {
		t.Fatalf("frame = %x", frame)
	}
}

func TestTokensRefreshRevokedAndReplaced(t *testing.T) {
	var mode atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch mode.Load() {
		case 0:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "fresh-acc",
				"refresh_token": "fresh-ref",
				"expires_in":    3600,
			})
		case 1:
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_grant"})
		case 2:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	st := NewState(filepath.Join(t.TempDir(), "state"))
	initial := Credentials{AccessToken: "old-acc", RefreshToken: "old-ref", ExpiresAt: NowMS() + 60_000}
	if err := st.WriteCredentials(&initial); err != nil {
		t.Fatalf("WriteCredentials: %v", err)
	}
	tokens := NewTokens(st, srv.URL, initial, srv.Client(), nil)
	ctx := context.Background()

	// Within 5-minute margin -> refreshes and persists new credentials.
	tok, fail := tokens.Access(ctx, "")
	if fail != nil || tok != "fresh-acc" {
		t.Fatalf("Access refresh = (%q, %+v)", tok, fail)
	}
	onDisk, err := st.Credentials()
	if err != nil || onDisk.RefreshToken != "fresh-ref" {
		t.Fatalf("onDisk = (%+v, %v)", onDisk, err)
	}

	// Transient 500 on non-expired token (not refused) falls back to current token.
	mode.Store(2)
	tokens2 := NewTokens(st, srv.URL, Credentials{AccessToken: "still-ok", RefreshToken: "fresh-ref", ExpiresAt: NowMS() + 60_000}, srv.Client(), nil)
	tok, fail = tokens2.Access(ctx, "")
	if fail != nil || tok != "still-ok" {
		t.Fatalf("fallback on 500 = (%q, %+v)", tok, fail)
	}

	// Revoked refresh token -> TokenFailureRevoked.
	mode.Store(1)
	if _, fail := tokens2.Access(ctx, "still-ok"); fail == nil || fail.Kind != TokenFailureRevoked {
		t.Fatalf("revoked fail = %+v", fail)
	}

	// Replaced credentials on disk -> TokenFailureReplaced without overwriting disk.
	if err := st.WriteCredentials(&Credentials{AccessToken: "new-owner", RefreshToken: "new-ref", ExpiresAt: NowMS() + 3600_000}); err != nil {
		t.Fatalf("WriteCredentials replaced: %v", err)
	}
	mode.Store(0)
	if _, fail := tokens2.Access(ctx, "still-ok"); fail == nil || fail.Kind != TokenFailureReplaced {
		t.Fatalf("replaced fail = %+v", fail)
	}
	onDisk, _ = st.Credentials()
	if onDisk.RefreshToken != "new-ref" {
		t.Fatalf("disk overwritten: %+v", onDisk)
	}
}
