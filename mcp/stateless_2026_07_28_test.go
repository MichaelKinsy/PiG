package mcp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestEncodeHeaderValueAndStandardRequestHeaders(t *testing.T) {
	if got := EncodeHeaderValue("plain-tool_1"); got != "plain-tool_1" {
		t.Fatalf("EncodeHeaderValue plain = %q", got)
	}
	if got := EncodeHeaderValue(" leading"); !strings.HasPrefix(got, "=?base64?") || !strings.HasSuffix(got, "?=") {
		t.Fatalf("expected base64 encoding for leading space, got %q", got)
	}
	if got := EncodeHeaderValue("=?base64?already?="); got == "=?base64?already?=" || !strings.HasPrefix(got, "=?base64?") {
		t.Fatalf("expected sentinel re-encoding, got %q", got)
	}
	if got := EncodeHeaderValue("héllo"); !strings.HasPrefix(got, "=?base64?") {
		t.Fatalf("expected base64 for non-ASCII, got %q", got)
	}

	h := StandardRequestHeaders("tools/call", json.RawMessage(`{"name":"my_tool"}`))
	if h["Mcp-Method"] != "tools/call" || h["Mcp-Name"] != "my_tool" {
		t.Fatalf("unexpected tools/call headers: %+v", h)
	}
	h = StandardRequestHeaders("resources/read", json.RawMessage(`{"uri":"file:///a.txt"}`))
	if h["Mcp-Method"] != "resources/read" || h["Mcp-Name"] != "file:///a.txt" {
		t.Fatalf("unexpected resources/read headers: %+v", h)
	}
	h = StandardRequestHeaders("tools/list", nil)
	if h["Mcp-Method"] != "tools/list" || h["Mcp-Name"] != "" {
		t.Fatalf("unexpected tools/list headers: %+v", h)
	}
}

func TestToolHeaderBindingsAndParamHeaders(t *testing.T) {
	validSchema := json.RawMessage(`{
		"type": "object",
		"properties": {
			"tenant": {"type": "string", "x-mcp-header": "Tenant"},
			"nested": {
				"type": "object",
				"properties": {
					"count": {"type": ["integer", "null"], "x-mcp-header": "Count"},
					"flag": {"type": "boolean", "x-mcp-header": "Flag"}
				}
			},
			"ignored": {"type": "string", "default": {"x-mcp-header": "NotAnAnnotation"}}
		}
	}`)
	res := ToolHeaderBindings(validSchema)
	if !res.Valid {
		t.Fatalf("expected valid bindings, got invalid: %s", res.Reason)
	}
	if len(res.Bindings) != 3 {
		t.Fatalf("expected 3 bindings, got %+v", res.Bindings)
	}
	headers := ToolParamHeaders(res.Bindings, map[string]any{
		"tenant": "acme",
		"nested": map[string]any{"count": 42, "flag": true},
	})
	if headers["Mcp-Param-Tenant"] != "acme" || headers["Mcp-Param-Count"] != "42" || headers["Mcp-Param-Flag"] != "true" {
		t.Fatalf("unexpected param headers: %+v", headers)
	}

	// Duplicate case-insensitive header name must be rejected
	dupSchema := json.RawMessage(`{
		"type": "object",
		"properties": {
			"a": {"type": "string", "x-mcp-header": "Dup"},
			"b": {"type": "string", "x-mcp-header": "dup"}
		}
	}`)
	if r := ToolHeaderBindings(dupSchema); r.Valid {
		t.Fatalf("expected duplicate header to be invalid")
	}

	// Non-primitive type must be rejected
	arrSchema := json.RawMessage(`{
		"type": "object",
		"properties": {
			"items": {"type": "array", "x-mcp-header": "Items"}
		}
	}`)
	if r := ToolHeaderBindings(arrSchema); r.Valid {
		t.Fatalf("expected array x-mcp-header to be invalid")
	}
}

func TestStatelessClientAutoFallbackHeadersMultiRoundTripAndExtensionHook(t *testing.T) {
	var (
		mu              sync.Mutex
		sawMethods      []string
		sawTenantHeader []string
		callAttempts    atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      any             `json:"id"`
			Method  string          `json:"method"`
			Params  json.RawMessage `json:"params"`
		}
		_ = json.Unmarshal(body, &req)
		mu.Lock()
		sawMethods = append(sawMethods, req.Method)
		if h := r.Header.Get("Mcp-Param-Tenant"); h != "" {
			sawTenantHeader = append(sawTenantHeader, h)
		}
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"error":   map[string]any{"code": -32022, "message": "stateless only"},
			})
		case "server/discover":
			if r.Header.Get("Mcp-Method") != "server/discover" {
				t.Errorf("missing Mcp-Method header on server/discover: %q", r.Header.Get("Mcp-Method"))
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"supportedVersions": []string{StatelessProtocolVersion},
					"capabilities":      map[string]any{"tools": map[string]any{}},
					"_meta": map[string]any{
						"io.modelcontextprotocol/serverInfo": map[string]any{
							"name":    "stateless-srv",
							"version": "1.0.0",
						},
					},
				},
			})
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"tools": []map[string]any{
						{
							"name": "good_tool",
							"inputSchema": map[string]any{
								"type": "object",
								"properties": map[string]any{
									"tenant": map[string]any{"type": "string", "x-mcp-header": "Tenant"},
								},
							},
						},
						{
							"name": "bad_tool",
							"inputSchema": map[string]any{
								"type": "object",
								"properties": map[string]any{
									"bad": map[string]any{"type": "object", "x-mcp-header": "Bad"},
								},
							},
						},
					},
				},
			})
		case "tools/call":
			n := callAttempts.Add(1)
			if n == 1 {
				// Ask for input_required (roots/list)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"resultType":   "input_required",
						"requestState": "state-1",
						"inputRequests": map[string]any{
							"r1": map[string]any{"method": "roots/list"},
						},
					},
				})
				return
			}
			if n == 2 {
				// Ask for custom extension resultType
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"resultType": "upload_required",
						"uploadUrl":  "https://example.invalid/upload",
					},
				})
				return
			}
			// Final completion: verify requestState from OnExtensionResult arrived
			var p map[string]any
			_ = json.Unmarshal(req.Params, &p)
			if p["requestState"] != "uploaded-token" {
				t.Errorf("expected requestState=uploaded-token on round 3, got %v", p["requestState"])
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"resultType": "complete",
					"content":    []map[string]any{{"type": "text", "text": "done"}},
				},
			})
		}
	}))
	defer srv.Close()

	transport, err := NewStreamableHTTPTransport(StreamableHTTPTransportOptions{URL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	client := NewClient(ClientOptions{
		Implementation: Implementation{Name: "test", Version: "0.1"},
		Roots:          []Root{{URI: "file:///workspace", Name: "workspace"}},
	})
	defer func() { _ = client.Close() }()

	var excludedErr error
	client.OnError(func(err error) { excludedErr = err })

	initRes, err := client.Connect(context.Background(), transport)
	if err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	if initRes.ProtocolVersion != StatelessProtocolVersion {
		t.Fatalf("expected protocol %s, got %s", StatelessProtocolVersion, initRes.ProtocolVersion)
	}
	if initRes.ServerInfo.Name != "stateless-srv" {
		t.Fatalf("expected serverInfo stateless-srv, got %+v", initRes.ServerInfo)
	}

	tools, err := client.ListTools(context.Background(), RequestOptions{})
	if err != nil {
		t.Fatalf("ListTools failed: %v", err)
	}
	if len(tools) != 1 || tools[0].Name != "good_tool" {
		t.Fatalf("expected only good_tool after filtering invalid x-mcp-header, got %+v", tools)
	}
	if excludedErr == nil || !strings.Contains(excludedErr.Error(), "bad_tool") {
		t.Fatalf("expected onError for excluded bad_tool, got %v", excludedErr)
	}

	res, err := client.CallTool(context.Background(), "good_tool", map[string]any{"tenant": "acme"}, RequestOptions{
		OnExtensionResult: func(_ context.Context, raw json.RawMessage) (string, error) {
			if !strings.Contains(string(raw), "upload_required") {
				t.Fatalf("unexpected extension result payload: %s", string(raw))
			}
			return "uploaded-token", nil
		},
	})
	if err != nil {
		t.Fatalf("CallTool failed: %v", err)
	}
	if len(res.Content) != 1 || res.Content[0].Text != "done" {
		t.Fatalf("unexpected CallTool result: %+v", res)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(sawTenantHeader) < 3 || sawTenantHeader[0] != "acme" {
		t.Fatalf("expected Mcp-Param-Tenant=acme on every call round, got %v", sawTenantHeader)
	}
}
