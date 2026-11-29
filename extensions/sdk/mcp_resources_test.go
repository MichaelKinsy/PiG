package sdk

import (
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/MichaelKinsy/PiG/extensions/sdk/json"
)

func TestMcpResourcesAndChildSessionDepth(t *testing.T) {
	dir, err := os.MkdirTemp("", "pigmcp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sockPath := filepath.Join(dir, "h.sock")
	listener, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	host := &mockHost{listener: listener, sockPath: sockPath}
	defer host.close()

	ext := New("mcp-res-probe")

	var (
		gotDepth     int
		gotMaxDepth  int
		gotListed    McpResourcesListResult
		gotTemplates McpResourceTemplatesListResult
		gotRead      McpResourceReadResult
		gotErr       error
	)
	ext.OnEvent(EventSessionStart, func(ctx Context, _ map[string]any) (any, error) {
		gotDepth, gotMaxDepth = ctx.ChildSessionDepth()
		gotListed, gotErr = ctx.ListMcpResources("docs", "")
		if gotErr != nil {
			return nil, nil
		}
		gotTemplates, gotErr = ctx.ListMcpResourceTemplates("", "")
		if gotErr != nil {
			return nil, nil
		}
		gotRead, gotErr = ctx.ReadMcpResource("docs", "docs://intro")
		return nil, nil
	})

	t.Setenv("PIG_EXT_SOCKET", host.sockPath)
	done := make(chan error, 1)
	go func() { done <- ext.Run() }()

	host.accept(t)
	host.readEnvelope(t) // register
	host.writeEnvelope(t, envelope{
		Type: msgReady,
		Ready: &readyMsg{
			Cwd:                  dir,
			Width:                80,
			ChildSessionDepth:    2,
			MaxChildSessionDepth: 8,
		},
	})

	reqID := "req-1"
	host.writeEnvelope(t, envelope{
		Type: msgRequest,
		ID:   reqID,
		Request: &requestMsg{
			Method:    "event",
			Event:     string(EventSessionStart),
			HandlerID: 1,
			Args:      json.RawMessage(`{"type":"session_start"}`),
		},
	})

	for {
		env := host.readEnvelope(t)
		if env.Type == msgResponse && env.ID == reqID {
			break
		}
		if env.Type != msgCall || env.Call == nil {
			t.Fatalf("unexpected envelope: %+v", env)
		}
		switch env.Call.Method {
		case "mcp.listResources":
			host.writeEnvelope(t, envelope{
				Type: msgCallResult,
				ID:   env.ID,
				CallResult: &callResultMsg{
					Result: json.RawMessage(`{"server":"docs","resources":[{"server":"docs","uri":"docs://intro","name":"Intro","mimeType":"text/markdown"}]}`),
				},
			})
		case "mcp.listResourceTemplates":
			host.writeEnvelope(t, envelope{
				Type: msgCallResult,
				ID:   env.ID,
				CallResult: &callResultMsg{
					Result: json.RawMessage(`{"resourceTemplates":[{"server":"docs","uriTemplate":"docs://{slug}","name":"Doc"}]}`),
				},
			})
		case "mcp.readResource":
			host.writeEnvelope(t, envelope{
				Type: msgCallResult,
				ID:   env.ID,
				CallResult: &callResultMsg{
					Result: json.RawMessage(`{"server":"docs","uri":"docs://intro","contents":[{"uri":"docs://intro","mimeType":"text/markdown","text":"hello"}]}`),
				},
			})
		default:
			t.Fatalf("unexpected call method: %s", env.Call.Method)
		}
	}

	host.writeEnvelope(t, envelope{Type: msgShutdown})
	if err := <-done; err != nil {
		t.Fatalf("ext.Run: %v", err)
	}
	if gotErr != nil {
		t.Fatalf("handler err: %v", gotErr)
	}
	if gotDepth != 2 || gotMaxDepth != 8 {
		t.Fatalf("ChildSessionDepth = (%d, %d), want (2, 8)", gotDepth, gotMaxDepth)
	}
	if len(gotListed.Resources) != 1 || gotListed.Resources[0].URI != "docs://intro" {
		t.Fatalf("listed = %+v", gotListed)
	}
	if len(gotTemplates.ResourceTemplates) != 1 || gotTemplates.ResourceTemplates[0].URITemplate != "docs://{slug}" {
		t.Fatalf("templates = %+v", gotTemplates)
	}
	if len(gotRead.Contents) != 1 || gotRead.Contents[0].Text == nil || *gotRead.Contents[0].Text != "hello" {
		t.Fatalf("read = %+v", gotRead)
	}
}
