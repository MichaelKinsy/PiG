package oauth

import (
	"net/url"
	"strings"
)

const (
	entraOrigin              = "https://login.microsoftonline.com"
	entraConsumersTenantGUID = "9188040d-6c67-4c5b-b112-36a304b66dad"
)

// matchesAuthorizationServerIssuer checks RFC 8414 §3.3 issuer matching for discovered
// authorization server metadata.
//
// Strict equality holds everywhere except Microsoft Entra ID's documented multi-tenant
// v2.0 endpoints on origin https://login.microsoftonline.com (pig divergence (D662)):
//   - /common/v2.0, /organizations/v2.0, or /consumers/v2.0 may return
//     /{tenantid}/v2.0 (or /%7Btenantid%7D/v2.0);
//   - /consumers/v2.0 may return /9188040d-6c67-4c5b-b112-36a304b66dad/v2.0.
func matchesAuthorizationServerIssuer(expectedURL, receivedIssuer string) bool {
	if strings.TrimSuffix(receivedIssuer, "/") == strings.TrimSuffix(expectedURL, "/") {
		return true
	}
	expectedPath, ok := entraCleanV2Path(expectedURL)
	if !ok {
		return false
	}
	receivedPath, ok := entraCleanV2Path(receivedIssuer)
	if !ok {
		return false
	}
	switch expectedPath {
	case "/common/v2.0", "/organizations/v2.0":
		return receivedPath == "/{tenantid}/v2.0" || receivedPath == "/%7Btenantid%7D/v2.0"
	case "/consumers/v2.0":
		return receivedPath == "/{tenantid}/v2.0" ||
			receivedPath == "/%7Btenantid%7D/v2.0" ||
			receivedPath == "/"+entraConsumersTenantGUID+"/v2.0"
	default:
		return false
	}
}

// matchesCallbackIssuer checks RFC 9207 callback `iss` matching against discovered metadata.Issuer.
//
// Strict equality holds everywhere except when metadata.Issuer is Entra's documented multi-tenant
// v2.0 template (https://login.microsoftonline.com/{tenantid}/v2.0 or /%7Btenantid%7D/v2.0) and
// the callback `iss` carries a concrete tenant UUID on the same origin and /v2.0 path (pig divergence (D662)).
func matchesCallbackIssuer(expectedIssuer, receivedIss string) bool {
	if receivedIss == expectedIssuer {
		return true
	}
	expectedPath, ok := entraCleanV2Path(expectedIssuer)
	if !ok || (expectedPath != "/{tenantid}/v2.0" && expectedPath != "/%7Btenantid%7D/v2.0") {
		return false
	}
	receivedPath, ok := entraCleanV2Path(receivedIss)
	if !ok {
		return false
	}
	tenant, ok := strings.CutPrefix(receivedPath, "/")
	if !ok {
		return false
	}
	tenant, ok = strings.CutSuffix(tenant, "/v2.0")
	if !ok || strings.Contains(tenant, "/") {
		return false
	}
	return isCanonicalUUID(tenant)
}

// entraCleanV2Path verifies raw is strictly on origin https://login.microsoftonline.com
// with no userinfo, port, query, or fragment, and returns its path without any trailing slash.
func entraCleanV2Path(raw string) (string, bool) {
	if !strings.HasPrefix(raw, entraOrigin+"/") {
		return "", false
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", false
	}
	if parsed.Scheme != "https" || parsed.Host != "login.microsoftonline.com" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", false
	}
	// Reject percent-encoded slashes or dots or backslashes in RawPath/Path.
	path := parsed.EscapedPath()
	if strings.Contains(raw, "?") || strings.Contains(raw, "#") || strings.Contains(raw, `\`) {
		return "", false
	}
	path = strings.TrimSuffix(path, "/")
	// Allow literal "{tenantid}" as well as "%7Btenantid%7D".
	if strings.HasPrefix(raw, entraOrigin+"/{tenantid}/v2.0") && (raw == entraOrigin+"/{tenantid}/v2.0" || raw == entraOrigin+"/{tenantid}/v2.0/") {
		return "/{tenantid}/v2.0", true
	}
	if strings.HasPrefix(raw, entraOrigin+"/%7Btenantid%7D/v2.0") && (raw == entraOrigin+"/%7Btenantid%7D/v2.0" || raw == entraOrigin+"/%7Btenantid%7D/v2.0/") {
		return "/%7Btenantid%7D/v2.0", true
	}
	return path, true
}

// isCanonicalUUID reports whether s is a standard lowercase/hex 8-4-4-4-12 UUID.
func isCanonicalUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if c != '-' {
				return false
			}
			continue
		}
		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !isHex {
			return false
		}
	}
	return true
}
