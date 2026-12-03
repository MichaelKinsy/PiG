package daemon

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/MichaelKinsy/PiG/env/daemon/agent"
)

func TestServeForwardsFeatureAndOps(t *testing.T) {
	origin := "https://0123abcd.rdtun.example"
	fwds, err := agent.OpenForwards(filepath.Join(t.TempDir(), "forwards.json"), &origin)
	if err != nil {
		t.Fatalf("OpenForwards: %v", err)
	}
	p := startServe(t, Options{Forwards: fwds})
	p.request(1, Object{"op": "hello", "protocol": float64(1)}, nil)
	features, _ := object(t, p.reply(1))["features"].([]any)
	if !slices.Equal(features, []any{"listFiles", "process", "fsyncdir", "forwards"}) {
		t.Fatalf("hello features = %v, want [listFiles process fsyncdir forwards]", features)
	}

	p.request(2, Object{"op": "forwardSet", "port": float64(3000), "name": "dev", "public": true}, nil)
	reply := p.reply(2)
	if reply.Kind != FrameResult {
		t.Fatalf("forwardSet reply = %+v", reply)
	}
	fwd := object(t, reply)["forward"].(map[string]any)
	id := fwd["id"].(string)
	if fwd["url"] != "https://fwd--0123abcd--"+id+".rdtun.example" || fwd["publicUrl"] != "https://pub--0123abcd--"+id+".rdtun.example" {
		t.Fatalf("forwardSet urls = %+v", fwd)
	}

	p.request(3, Object{"op": "forwards"}, nil)
	list := object(t, p.reply(3))["forwards"].([]any)
	if len(list) != 1 {
		t.Fatalf("forwards len = %d, want 1", len(list))
	}

	p.request(4, Object{"op": "forwardRemove", "id": id}, nil)
	if removed := object(t, p.reply(4))["removed"]; removed != float64(1) {
		t.Fatalf("removed = %v, want 1", removed)
	}
}
