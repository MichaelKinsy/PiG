package mcpext_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMcpAddOAuthMetadataURLAndScopeFlags(t *testing.T) {
	cases := []struct {
		name     string
		server   string
		url      string
		clientID string
		metaURL  string
		scope    string
	}{
		{
			name:     "microsoft entra tenant metadata URL and offline_access scope",
			server:   "workiq",
			url:      "https://workiq.microsoft.com/mcp",
			clientID: "app-id",
			metaURL:  "https://login.microsoftonline.com/11111111-2222-3333-4444-555555555555/v2.0/.well-known/openid-configuration",
			scope:    "https://graph.microsoft.com/.default offline_access",
		},
		{
			name:     "independent OIDC authorization server metadata URL and custom scope",
			server:   "acme-api",
			url:      "https://mcp.acme.example/v1",
			clientID: "acme-cli",
			metaURL:  "https://auth.acme.example/oauth2/default/.well-known/oauth-authorization-server",
			scope:    "mcp:read mcp:write offline_access",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := runMcp(t, []string{
				"add", tc.server,
				"--url", tc.url,
				"--oauth-client-id", tc.clientID,
				"--oauth-auth-server-metadata-url", tc.metaURL,
				"--oauth-scope", tc.scope,
			}, nil, "")
			if res.exitCode != 0 {
				t.Fatalf("mcp add exited %d: %s", res.exitCode, res.output)
			}
			raw, err := os.ReadFile(filepath.Join(res.agentDir, "mcp.json"))
			if err != nil {
				t.Fatal(err)
			}
			var doc struct {
				Servers map[string]struct {
					URL   string `json:"url"`
					OAuth struct {
						ClientID              string `json:"clientId"`
						AuthServerMetadataURL string `json:"authServerMetadataUrl"`
						Scope                 string `json:"scope"`
					} `json:"oauth"`
				} `json:"mcpServers"`
			}
			if err := json.Unmarshal(raw, &doc); err != nil {
				t.Fatal(err)
			}
			srv := doc.Servers[tc.server]
			if srv.OAuth.ClientID != tc.clientID || srv.OAuth.AuthServerMetadataURL != tc.metaURL || srv.OAuth.Scope != tc.scope {
				t.Fatalf("saved oauth = %+v", srv.OAuth)
			}
		})
	}

	t.Run("rejects invalid metadata URL and stdio misuse", func(t *testing.T) {
		res := runMcp(t, []string{
			"add", "bad",
			"--url", "https://mcp.acme.example/v1",
			"--oauth-auth-server-metadata-url", "http://idp.example/meta",
		}, nil, "")
		if res.exitCode != 1 || !strings.Contains(res.output, "oauth.authServerMetadataUrl must be an https URL") {
			t.Fatalf("plain http metadata url: code=%d output=%q", res.exitCode, res.output)
		}
		for _, flag := range []string{"--oauth-auth-server-metadata-url", "--oauth-scope"} {
			res := runMcp(t, []string{"add", "stdio", flag, "val", "--", "node", "s.js"}, nil, "")
			if res.exitCode != 1 || !strings.Contains(res.output, flag+" only applies to HTTP servers (--url).") {
				t.Fatalf("stdio %s: code=%d output=%q", flag, res.exitCode, res.output)
			}
		}
	})
}
