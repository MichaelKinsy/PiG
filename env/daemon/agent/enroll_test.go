package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestEnrollFollowsClaimedAndMismatchAndReusesState(t *testing.T) {
	var attempts atomic.Int32
	var mode atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		n := attempts.Add(1)
		switch mode.Load() {
		case 0:
			// First call returns server_id_claimed, second succeeds with new server_id.
			if n == 1 {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "server_id_claimed"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":    "acc-1",
				"refresh_token":   "ref-1",
				"expires_in":      3600,
				"server_id":       r.FormValue("server_id"),
				"organization_id": "org-1",
				"principal_id":    "usr-1",
				"public_origin":   "https://abc.rdtun.example",
			})
		case 1:
			// First call returns server_id_mismatch with bound ID, second succeeds.
			if r.FormValue("server_id") != "bound-uuid" {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "server_id_mismatch", "server_id": "bound-uuid"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":    "acc-2",
				"refresh_token":   "ref-2",
				"expires_in":      3600,
				"server_id":       "bound-uuid",
				"organization_id": "org-1",
				"principal_id":    "usr-1",
			})
		}
	}))
	defer srv.Close()

	st := NewState(filepath.Join(t.TempDir(), "state"))
	ctx := context.Background()
	var stderr bytes.Buffer

	// 1. server_id_claimed retry produces a fresh server_id and writes state.
	cfg, res, err := Enroll(ctx, EnrollOptions{
		State:   st,
		Gateway: srv.URL,
		Code:    "code-a",
		Name:    "box-1",
		Client:  srv.Client(),
		Stderr:  &stderr,
	})
	if err != nil {
		t.Fatalf("Enroll claimed: %v", err)
	}
	if cfg.OrganizationID != "org-1" || res.ServerID == "" || !strings.Contains(stderr.String(), "already enrolled") {
		t.Fatalf("claimed result = (%+v, %+v, stderr=%q)", cfg, res, stderr.String())
	}

	// 2. Re-calling Enroll without --code reuses existing state and updates name without hitting gateway.
	before := attempts.Load()
	cfg2, _, err := Enroll(ctx, EnrollOptions{
		State:  st,
		Name:   "box-renamed",
		Client: srv.Client(),
	})
	if err != nil || attempts.Load() != before || cfg2.Name == nil || *cfg2.Name != "box-renamed" {
		t.Fatalf("reuse = (%+v, err=%v, attempts=%d vs %d)", cfg2, err, attempts.Load(), before)
	}

	// 3. Re-enroll code with server_id_mismatch follows the bound server_id.
	mode.Store(1)
	cfg3, res3, err := Enroll(ctx, EnrollOptions{
		State:   st,
		Gateway: srv.URL,
		Code:    "code-reenroll",
		Client:  srv.Client(),
	})
	if err != nil || cfg3.ServerID != "bound-uuid" || res3.ServerID != "bound-uuid" {
		t.Fatalf("mismatch = (%+v, %+v, %v)", cfg3, res3, err)
	}

	// 4. StatusReport reflects enrolled state.
	report := StatusReport(st, "not_installed")
	if report["enrolled"] != true || report["serverId"] != "bound-uuid" {
		t.Fatalf("StatusReport = %+v", report)
	}
}

func TestParseCLIOptions(t *testing.T) {
	opts, err := ParseCLIOptions("enroll", []string{"--gateway", "https://radius.pi.dev", "--code-stdin", "--name", "dev"}, strings.NewReader("  secret-code \n"))
	if err != nil || opts.Code != "secret-code" || opts.Name != "dev" {
		t.Fatalf("ParseCLIOptions = (%+v, %v)", opts, err)
	}
	if _, err := ParseCLIOptions("enroll", []string{"--code", "a", "--code-stdin"}, strings.NewReader("b")); err == nil {
		t.Fatal("expected mutual exclusion error for --code and --code-stdin")
	}
	if _, err := ParseCLIOptions("status", []string{"--gateway", "https://x"}, nil); err == nil {
		t.Fatal("expected unknown option error for --gateway on status")
	}
}
