// SPDX-License-Identifier: MIT

package mcpext_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/mcpext"
	"github.com/MichaelKinsy/PiG/mcp"
)

const appsExtensionID = "io.modelcontextprotocol/ui"
const appsMIME = "text/html;profile=mcp-app"

type extensionsRequest struct {
	method       string
	version      string
	capabilities map[string]json.RawMessage
}

func extensionsServer(t *testing.T) (string, func(string) []extensionsRequest) {
	t.Helper()
	var mu sync.Mutex
	requests := make(map[string][]extensionsRequest)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var request struct {
			ID     json.RawMessage
			Method string
			Params struct {
				Version      string `json:"protocolVersion"`
				Capabilities map[string]json.RawMessage
				Meta         map[string]json.RawMessage `json:"_meta"`
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if len(request.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		p := request.Params
		if len(p.Meta["io.modelcontextprotocol/clientCapabilities"]) != 0 {
			if err := json.Unmarshal(p.Meta["io.modelcontextprotocol/clientCapabilities"], &p.Capabilities); err != nil {
				t.Errorf("%s: decode client capabilities: %v", request.Method, err)
			}
			if err := json.Unmarshal(p.Meta["io.modelcontextprotocol/protocolVersion"], &p.Version); err != nil {
				t.Errorf("%s: decode protocol version: %v", request.Method, err)
			}
		}
		mu.Lock()
		requests[r.URL.Path] = append(requests[r.URL.Path], extensionsRequest{request.Method, p.Version, p.Capabilities})
		mu.Unlock()

		info := map[string]string{"name": "extensions-fixture", "version": "1"}
		tools := map[string]any{"tools": map[string]any{}}
		response := map[string]any{"jsonrpc": "2.0", "id": request.ID}
		w.Header().Set("Content-Type", "application/json")
		switch request.Method {
		case "initialize":
			if r.URL.Path == "/fallback" {
				response["error"] = map[string]any{"code": -32022, "message": "stateless only"}
				w.WriteHeader(http.StatusBadRequest)
				break
			}
			response["result"] = map[string]any{"protocolVersion": mcp.LatestProtocolVersion, "serverInfo": info, "capabilities": tools}
		case "server/discover":
			response["result"] = map[string]any{
				"supportedVersions": []string{mcp.StatelessProtocolVersion}, "capabilities": tools,
				"_meta": map[string]any{"io.modelcontextprotocol/serverInfo": info},
			}
		case "tools/list":
			response["result"] = map[string]any{"tools": []any{}}
		default:
			t.Errorf("unexpected RPC %q", request.Method)
			response["error"] = map[string]any{"code": -32601, "message": "unknown fixture method"}
		}
		if err := json.NewEncoder(w).Encode(response); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)
	return server.URL, func(path string) []extensionsRequest {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(requests[path])
	}
}

func newExtensionsConnection(t *testing.T, url, protocol string, settings map[string]map[string]any) *mcpext.Connection {
	t.Helper()
	conn, err := mcpext.NewConnection(mcpext.ConnectionOptions{
		Entry: mcpext.McpServerEntry{Name: "fixture", Config: extension.McpServerConfig{
			Type: "http", URL: url, Protocol: protocol,
			Headers: extension.NewOrderedStrings("Authorization", "Bearer fixture"),
		}},
		Cwd:              t.TempDir(),
		CreateTransport:  mcpext.CreateDefaultTransport,
		ClientExtensions: settings,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.Close)
	return conn
}

func connectExtensionsTwice(ctx context.Context, conn *mcpext.Connection) error {
	if _, err := conn.GetClient(ctx); err != nil {
		return err
	}
	return conn.Reconnect(ctx)
}

func checkExtensionsRequests(t *testing.T, requests []extensionsRequest, wantMethods []string, wantExtensions string) {
	t.Helper()
	var gotMethods []string
	for _, req := range requests {
		gotMethods = append(gotMethods, req.method)
		switch req.version {
		case "", mcp.LatestProtocolVersion, mcp.StatelessProtocolVersion:
		default:
			t.Errorf("%s: unexpected revision %s", req.method, req.version)
		}
		if req.method == "initialize" && req.version != mcp.LatestProtocolVersion {
			t.Errorf("initialize revision = %q", req.version)
		}
		if req.method == "server/discover" && req.version != mcp.StatelessProtocolVersion {
			t.Errorf("server/discover revision = %q", req.version)
		}
		if req.method == "tools/list" && req.version == "" {
			continue // Stateful tools/list does not send capability metadata.
		}
		if string(req.capabilities["roots"]) != "{}" {
			t.Errorf("%s: roots = %s, want {}", req.method, req.capabilities["roots"])
		}
		if got := req.capabilities["extensions"]; !bytes.Equal(got, []byte(wantExtensions)) {
			t.Errorf("%s: extensions = %s, want %s", req.method, got, wantExtensions)
		}
	}
	if !slices.Equal(gotMethods, wantMethods) {
		t.Errorf("RPCs = %v, want %v", gotMethods, wantMethods)
	}
	// For the stateless paths, the metadata must be present on every tools/list.
	if slices.Contains(wantMethods, "server/discover") {
		for _, req := range requests {
			if req.method == "tools/list" && req.version != mcp.StatelessProtocolVersion {
				t.Errorf("stateless tools/list revision = %q", req.version)
			}
		}
	}
}

func TestConnectionClientExtensions(t *testing.T) {
	classic := []string{"initialize", "tools/list"}
	stateless := []string{"server/discover", "tools/list"}
	fallback := []string{"initialize", "server/discover", "tools/list"}
	set := map[string]map[string]any{
		appsExtensionID:           {"mimeTypes": []string{appsMIME}},
		"example.org/no-settings": nil,
	}
	const want = `{"example.org/no-settings":{},"io.modelcontextprotocol/ui":{"mimeTypes":["text/html;profile=mcp-app"]}}`
	for _, tc := range []struct {
		name, protocol string
		settings       map[string]map[string]any
		methods        []string
		wire           string
	}{
		{"classic", "", set, classic, want},
		{"stateless", mcp.StatelessProtocolVersion, set, stateless, want},
		{"fallback", "", set, fallback, want},
		{"default", "", nil, classic, ""},
		{"empty", "", map[string]map[string]any{}, classic, ""},
		{"stateless-default", mcp.StatelessProtocolVersion, nil, stateless, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			url, requests := extensionsServer(t)
			path := "/" + tc.name
			conn := newExtensionsConnection(t, url+path, tc.protocol, tc.settings)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if err := connectExtensionsTwice(ctx, conn); err != nil {
				t.Fatal(err)
			}
			checkExtensionsRequests(t, requests(path), slices.Concat(tc.methods, tc.methods), tc.wire)
		})
	}
}

func TestConnectionClientExtensionsIsolation(t *testing.T) {
	url, requests := extensionsServer(t)
	mimeTypes := []string{appsMIME}
	nested := map[string]any{"counter": int64(9007199254740993)}
	shared := map[string]map[string]any{appsExtensionID: {"mimeTypes": mimeTypes, "nested": nested}}
	a := newExtensionsConnection(t, url+"/a", "", shared)
	nested["counter"] = int64(9007199254740995)
	b := newExtensionsConnection(t, url+"/b", mcp.StatelessProtocolVersion, shared)
	def := newExtensionsConnection(t, url+"/default", "", nil)

	// Changes to every level of the caller-owned object must not affect either
	// snapshot. Make the concurrent operations overlap the caller's writes, too.
	mimeTypes[0] = "text/plain"
	delete(shared, appsExtensionID)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	start := make(chan struct{})
	errs := make(chan error, 3)
	for _, c := range []*mcpext.Connection{a, b, def} {
		go func() {
			<-start
			errs <- connectExtensionsTwice(ctx, c)
		}()
	}
	close(start)
	for i := range 100 {
		nested["counter"] = i
	}
	for range 3 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	classic := []string{"initialize", "tools/list", "initialize", "tools/list"}
	stateless := []string{"server/discover", "tools/list", "server/discover", "tools/list"}
	checkExtensionsRequests(t, requests("/a"), classic, `{"io.modelcontextprotocol/ui":{"mimeTypes":["text/html;profile=mcp-app"],"nested":{"counter":9007199254740993}}}`)
	checkExtensionsRequests(t, requests("/b"), stateless, `{"io.modelcontextprotocol/ui":{"mimeTypes":["text/html;profile=mcp-app"],"nested":{"counter":9007199254740995}}}`)
	checkExtensionsRequests(t, requests("/default"), classic, "")
}

func TestConnectionClientExtensionsRejectInvalidSettings(t *testing.T) {
	conn, err := mcpext.NewConnection(mcpext.ConnectionOptions{
		ClientExtensions: map[string]map[string]any{appsExtensionID: {"invalid": make(chan int)}},
	})
	if conn != nil {
		conn.Close()
	}
	if conn != nil || err == nil || !strings.Contains(err.Error(), "MCP client extensions:") {
		t.Fatalf("NewConnection = %v, %v; want invalid-settings error", conn, err)
	}
}
