package oauth_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"testing"

	"github.com/MichaelKinsy/PiG/mcp"
	"github.com/MichaelKinsy/PiG/mcp/oauth"
)

type stubFetch func(context.Context, *http.Request) (*http.Response, error)

func (f stubFetch) Do(req *http.Request) (*http.Response, error) { return f(req.Context(), req) }

func staticMetadataFetch(t *testing.T, issuer string) mcp.McpFetch {
	t.Helper()
	return stubFetch(func(_ context.Context, _ *http.Request) (*http.Response, error) {
		body, err := json.Marshal(map[string]any{
			"issuer":                   issuer,
			"authorization_endpoint":   "https://login.microsoftonline.com/organizations/oauth2/v2.0/authorize",
			"token_endpoint":           "https://login.microsoftonline.com/organizations/oauth2/v2.0/token",
			"response_types_supported": []string{"code"},
		})
		if err != nil {
			t.Fatal(err)
		}
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(bytes.NewReader(body)),
		}, nil
	})
}

func TestDiscoverAuthorizationServerMetadataEntraMultiTenant(t *testing.T) {
	allowed := []struct {
		name      string
		authURL   string
		retIssuer string
	}{
		{"organizations -> {tenantid}", "https://login.microsoftonline.com/organizations/v2.0", "https://login.microsoftonline.com/{tenantid}/v2.0"},
		{"organizations -> percent-encoded {tenantid}", "https://login.microsoftonline.com/organizations/v2.0", "https://login.microsoftonline.com/%7Btenantid%7D/v2.0"},
		{"common -> {tenantid}", "https://login.microsoftonline.com/common/v2.0", "https://login.microsoftonline.com/{tenantid}/v2.0"},
		{"consumers -> {tenantid}", "https://login.microsoftonline.com/consumers/v2.0", "https://login.microsoftonline.com/{tenantid}/v2.0"},
		{"consumers -> Microsoft consumer GUID", "https://login.microsoftonline.com/consumers/v2.0", "https://login.microsoftonline.com/9188040d-6c67-4c5b-b112-36a304b66dad/v2.0"},
		{"trailing slash tolerance", "https://login.microsoftonline.com/organizations/v2.0/", "https://login.microsoftonline.com/{tenantid}/v2.0/"},
	}
	for _, tc := range allowed {
		t.Run("allow/"+tc.name, func(t *testing.T) {
			md, err := oauth.DiscoverAuthorizationServerMetadata(t.Context(), tc.authURL, oauth.DiscoveryOptions{
				Fetch: staticMetadataFetch(t, tc.retIssuer),
			})
			if err != nil {
				t.Fatalf("DiscoverAuthorizationServerMetadata(%q) with issuer %q failed: %v", tc.authURL, tc.retIssuer, err)
			}
			if md == nil || md.Issuer != tc.retIssuer {
				t.Fatalf("metadata = %+v, want issuer %q", md, tc.retIssuer)
			}
		})
	}

	rejected := []struct {
		name      string
		authURL   string
		retIssuer string
	}{
		{"different host", "https://evil.microsoftonline.com/organizations/v2.0", "https://evil.microsoftonline.com/{tenantid}/v2.0"},
		{"attacker issuer host", "https://login.microsoftonline.com/organizations/v2.0", "https://attacker.example/{tenantid}/v2.0"},
		{"wrong version segment", "https://login.microsoftonline.com/organizations/v2.0", "https://login.microsoftonline.com/{tenantid}/v1.0"},
		{"organizations returning consumers GUID", "https://login.microsoftonline.com/organizations/v2.0", "https://login.microsoftonline.com/9188040d-6c67-4c5b-b112-36a304b66dad/v2.0"},
		{"organizations returning arbitrary GUID", "https://login.microsoftonline.com/organizations/v2.0", "https://login.microsoftonline.com/11111111-2222-3333-4444-555555555555/v2.0"},
		{"concrete single-tenant returning template", "https://login.microsoftonline.com/11111111-2222-3333-4444-555555555555/v2.0", "https://login.microsoftonline.com/{tenantid}/v2.0"},
		{"template on expected side", "https://login.microsoftonline.com/{tenantid}/v2.0", "https://login.microsoftonline.com/organizations/v2.0"},
		{"query on issuer", "https://login.microsoftonline.com/organizations/v2.0", "https://login.microsoftonline.com/{tenantid}/v2.0?x=1"},
		{"fragment on issuer", "https://login.microsoftonline.com/organizations/v2.0", "https://login.microsoftonline.com/{tenantid}/v2.0#frag"},
		{"userinfo on issuer", "https://login.microsoftonline.com/organizations/v2.0", "https://user@login.microsoftonline.com/{tenantid}/v2.0"},
		{"non-https scheme", "http://login.microsoftonline.com/organizations/v2.0", "http://login.microsoftonline.com/{tenantid}/v2.0"},
		{"port on host", "https://login.microsoftonline.com:443/organizations/v2.0", "https://login.microsoftonline.com:443/{tenantid}/v2.0"},
	}
	for _, tc := range rejected {
		t.Run("reject/"+tc.name, func(t *testing.T) {
			_, err := oauth.DiscoverAuthorizationServerMetadata(t.Context(), tc.authURL, oauth.DiscoveryOptions{
				Fetch: staticMetadataFetch(t, tc.retIssuer),
			})
			if _, ok := errors.AsType[*oauth.OAuthIssuerMismatchError](err); !ok {
				t.Fatalf("DiscoverAuthorizationServerMetadata(%q) with issuer %q: err = %v, want OAuthIssuerMismatchError", tc.authURL, tc.retIssuer, err)
			}
		})
	}
}

type entraTestProvider struct {
	client   *oauth.OAuthClientInformation
	tokens   *oauth.OAuthTokens
	verifier string
}

func (p *entraTestProvider) RedirectURL() string { return "http://127.0.0.1:4321/callback" }
func (p *entraTestProvider) ClientMetadata() oauth.OAuthClientMetadata {
	return oauth.OAuthClientMetadata{RedirectURIs: []string{p.RedirectURL()}}
}
func (p *entraTestProvider) ClientInformation(context.Context) (*oauth.OAuthClientInformation, error) {
	return p.client, nil
}
func (p *entraTestProvider) Tokens(context.Context) (*oauth.OAuthTokens, error) { return p.tokens, nil }
func (p *entraTestProvider) SaveTokens(_ context.Context, t oauth.OAuthTokens) error {
	p.tokens = &t
	return nil
}
func (p *entraTestProvider) RedirectToAuthorization(context.Context, oauth.URL) error { return nil }
func (p *entraTestProvider) SaveCodeVerifier(_ context.Context, v string) error {
	p.verifier = v
	return nil
}
func (p *entraTestProvider) CodeVerifier(context.Context) (string, error) { return p.verifier, nil }

func TestRFC9207CallbackIssuerMatchesEntraTemplate(t *testing.T) {
	fetch := stubFetch(func(_ context.Context, req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/.well-known/oauth-protected-resource/mcp":
			body, _ := json.Marshal(map[string]any{
				"resource":              "https://mcp.example/mcp",
				"authorization_servers": []string{"https://login.microsoftonline.com/organizations/v2.0"},
			})
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(bytes.NewReader(body))}, nil
		case "/organizations/v2.0/.well-known/openid-configuration", "/.well-known/oauth-authorization-server/organizations/v2.0":
			body, _ := json.Marshal(map[string]any{
				"issuer":                   "https://login.microsoftonline.com/{tenantid}/v2.0",
				"authorization_endpoint":   "https://login.microsoftonline.com/organizations/oauth2/v2.0/authorize",
				"token_endpoint":           "https://login.microsoftonline.com/organizations/oauth2/v2.0/token",
				"response_types_supported": []string{"code"},
				"authorization_response_iss_parameter_supported": true,
			})
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(bytes.NewReader(body))}, nil
		case "/organizations/oauth2/v2.0/token":
			body, _ := json.Marshal(map[string]any{
				"access_token": "tok-entra",
				"token_type":   "Bearer",
				"expires_in":   3600,
			})
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(bytes.NewReader(body))}, nil
		default:
			return &http.Response{StatusCode: 404, Body: io.NopCloser(bytes.NewReader(nil))}, nil
		}
	})

	t.Run("accepts concrete tenant UUID callback iss", func(t *testing.T) {
		prov := &entraTestProvider{
			client:   &oauth.OAuthClientInformation{ClientID: "cid"},
			verifier: "ver",
		}
		iss := "https://login.microsoftonline.com/11111111-2222-3333-4444-555555555555/v2.0"
		result, err := oauth.AuthorizeMcp(t.Context(), prov, oauth.OAuthFlowOptions{
			ServerURL:         "https://mcp.example/mcp",
			AuthorizationCode: "code-123",
			Iss:               &iss,
			Fetch:             fetch,
		})
		if err != nil {
			t.Fatalf("AuthorizeMcp with Entra tenant GUID iss failed: %v", err)
		}
		if result != oauth.OAuthAuthorized || prov.tokens == nil || prov.tokens.AccessToken != "tok-entra" {
			t.Fatalf("result=%q tokens=%+v", result, prov.tokens)
		}
	})

	t.Run("rejects non-UUID or wrong-origin callback iss", func(t *testing.T) {
		for _, badIss := range []string{
			"https://attacker.example/11111111-2222-3333-4444-555555555555/v2.0",
			"https://login.microsoftonline.com/not-a-uuid/v2.0",
			"https://login.microsoftonline.com/11111111-2222-3333-4444-555555555555/v1.0",
		} {
			prov := &entraTestProvider{
				client:   &oauth.OAuthClientInformation{ClientID: "cid"},
				verifier: "ver",
			}
			iss := badIss
			_, err := oauth.AuthorizeMcp(t.Context(), prov, oauth.OAuthFlowOptions{
				ServerURL:         "https://mcp.example/mcp",
				AuthorizationCode: "code-123",
				Iss:               &iss,
				Fetch:             fetch,
			})
			if _, ok := errors.AsType[*oauth.OAuthIssuerMismatchError](err); !ok {
				t.Errorf("bad iss %q: err = %v, want OAuthIssuerMismatchError", badIss, err)
			}
		}
	})
}
