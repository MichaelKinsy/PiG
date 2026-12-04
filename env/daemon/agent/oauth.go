package agent

// Ports packages/env/daemon/src/agent/oauth.rs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// DefaultGateway is the default Radius gateway origin.
	DefaultGateway = "https://radius.pi.dev"

	oauthClientID    = "pi-env"
	oauthScope       = "host offline_access"
	oauthCodeGrant   = "urn:radius:params:oauth:grant-type:enrollment_code"
	oauthDeviceGrant = "urn:ietf:params:oauth:grant-type:device_code"
	oauthTimeout     = 30 * time.Second
)

// Grant is an OAuth token response from the Radius gateway.
type Grant struct {
	AccessToken    string
	RefreshToken   string
	ExpiresIn      uint64
	ServerID       string
	OrganizationID string
	PrincipalID    string
	PublicOrigin   string
}

// TokenErrorKind classifies why an OAuth token request failed.
type TokenErrorKind int

const (
	// TokenRejected: gateway refused the grant (400 or 401, e.g. invalid_grant).
	TokenRejected TokenErrorKind = iota
	// TokenPending: device flow awaiting owner decision; SlowDown asks for +5s interval.
	TokenPending
	// TokenClaimed: enrollment server_id already belongs to an enrolled machine (server_id_claimed).
	TokenClaimed
	// TokenMismatch: re-enroll code is bound to BoundServerID (server_id_mismatch).
	TokenMismatch
	// TokenFailed: network or 5xx error worth retrying.
	TokenFailed
)

// TokenError is returned by RedeemCode and Refresh.
type TokenError struct {
	Kind          TokenErrorKind
	Message       string
	SlowDown      bool
	BoundServerID string
}

func (e *TokenError) Error() string {
	switch e.Kind {
	case TokenPending:
		return "authorization pending"
	case TokenClaimed:
		return "the server ID is already enrolled"
	case TokenMismatch:
		return "the code is for the machine " + e.BoundServerID
	default:
		return e.Message
	}
}

// ValidateGateway checks that raw is an https:// URL, or http:// only for loopback hosts
// (localhost, 127.0.0.0/8, ::1), returning the normalized scheme://host[:port] origin.
func ValidateGateway(raw string) (string, error) {
	u, err := url.Parse(strings.TrimRight(raw, "/"))
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("invalid gateway URL %q", raw)
	}
	switch u.Scheme {
	case "https":
		return u.Scheme + "://" + u.Host, nil
	case "http":
		host := u.Hostname()
		if host == "localhost" {
			return u.Scheme + "://" + u.Host, nil
		}
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			return u.Scheme + "://" + u.Host, nil
		}
		return "", fmt.Errorf("plain http:// gateway %q is only allowed for loopback hosts", raw)
	default:
		return "", fmt.Errorf("unsupported gateway scheme %q", u.Scheme)
	}
}

// RedeemCode redeems an enrollment code for serverID.
func RedeemCode(ctx context.Context, client *http.Client, gateway, code, serverID, name string) (Grant, *TokenError) {
	fields := [][2]string{
		{"grant_type", oauthCodeGrant},
		{"client_id", oauthClientID},
		{"code", code},
		{"server_id", serverID},
	}
	if name != "" {
		fields = append(fields, [2]string{"name", name})
	}
	return postToken(ctx, client, gateway, fields)
}

// Refresh exchanges a refresh token for a fresh access token.
func Refresh(ctx context.Context, client *http.Client, gateway, refreshToken string) (Grant, *TokenError) {
	return postToken(ctx, client, gateway, [][2]string{
		{"grant_type", "refresh_token"},
		{"refresh_token", refreshToken},
		{"client_id", oauthClientID},
	})
}

// DeviceFlow runs RFC 8628 device authorization against gateway, invoking show(url, userCode)
// once the device code is issued, then polling until approved, rejected, or expired.
func DeviceFlow(ctx context.Context, client *http.Client, gateway, serverID string, show func(verificationURL, userCode string)) (Grant, error) {
	status, body, err := postForm(ctx, client, gateway, "/v1/oauth/device", [][2]string{
		{"client_id", oauthClientID},
		{"scope", oauthScope},
		{"server_id", serverID},
	})
	if err != nil {
		return Grant{}, fmt.Errorf("device authorization: %w", err)
	}
	var m map[string]any
	if decoded, ok := decodeStatusScalar(body).(map[string]any); ok {
		m = decoded
	}
	if status != http.StatusOK {
		return Grant{}, fmt.Errorf("device authorization: %d %s", status, oauthErrorText(m, body))
	}
	deviceCode, _ := m["device_code"].(string)
	userCode, _ := m["user_code"].(string)
	if deviceCode == "" || userCode == "" {
		return Grant{}, errors.New("device authorization: invalid response")
	}
	verifyURL, _ := m["verification_uri_complete"].(string)
	if verifyURL == "" {
		verifyURL, _ = m["verification_uri"].(string)
	}
	if show != nil {
		show(verifyURL, userCode)
	}
	intervalSec := 5.0
	if v, ok := m["interval"].(float64); ok && v >= 1.0 {
		intervalSec = v
	}
	expiresSec := 900.0
	if v, ok := m["expires_in"].(float64); ok && v > 0 {
		expiresSec = v
	}
	interval := time.Duration(intervalSec * float64(time.Second))       //portlint:allow numbers OAuth polling interval seconds to duration
	deadline := time.Now().Add(time.Duration(expiresSec) * time.Second) //portlint:allow numbers OAuth device code expiry seconds to duration

	for time.Now().Before(deadline) {
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return Grant{}, ctx.Err()
		case <-timer.C:
		}
		grant, terr := postToken(ctx, client, gateway, [][2]string{
			{"grant_type", oauthDeviceGrant},
			{"device_code", deviceCode},
			{"client_id", oauthClientID},
		})
		if terr == nil {
			return grant, nil
		}
		switch terr.Kind {
		case TokenPending:
			if terr.SlowDown {
				interval += 5 * time.Second
			}
		case TokenFailed:
			// Network/5xx error while waiting is retried on the next poll.
		default:
			return Grant{}, terr
		}
	}
	return Grant{}, errors.New("the device code expired before it was approved")
}

func postToken(ctx context.Context, client *http.Client, gateway string, fields [][2]string) (Grant, *TokenError) {
	status, body, err := postForm(ctx, client, gateway, "/v1/oauth/token", fields)
	if err != nil {
		return Grant{}, &TokenError{Kind: TokenFailed, Message: "token request: " + err.Error()}
	}
	var m map[string]any
	if decoded, ok := decodeStatusScalar(body).(map[string]any); ok {
		m = decoded
	}
	if status == http.StatusOK {
		grant, ok := parseGrant(m)
		if !ok {
			return Grant{}, &TokenError{Kind: TokenFailed, Message: "token response without access_token"}
		}
		return grant, nil
	}
	errCode, _ := m["error"].(string)
	msg := fmt.Sprintf("%d %s", status, oauthErrorText(m, body))
	if status == http.StatusBadRequest {
		switch errCode {
		case "authorization_pending":
			return Grant{}, &TokenError{Kind: TokenPending}
		case "slow_down":
			return Grant{}, &TokenError{Kind: TokenPending, SlowDown: true}
		case "server_id_claimed":
			return Grant{}, &TokenError{Kind: TokenClaimed}
		case "server_id_mismatch":
			if bound, ok := m["server_id"].(string); ok && bound != "" {
				return Grant{}, &TokenError{Kind: TokenMismatch, BoundServerID: bound}
			}
			return Grant{}, &TokenError{Kind: TokenRejected, Message: msg}
		}
	}
	if status == http.StatusBadRequest || status == http.StatusUnauthorized {
		return Grant{}, &TokenError{Kind: TokenRejected, Message: msg}
	}
	return Grant{}, &TokenError{Kind: TokenFailed, Message: msg}
}

func parseGrant(m map[string]any) (Grant, bool) {
	access, _ := m["access_token"].(string)
	if access == "" {
		return Grant{}, false
	}
	expiresIn := uint64(3600)
	if v, ok := m["expires_in"].(float64); ok && v >= 0 {
		expiresIn = uint64(v) //portlint:allow numbers validated non-negative OAuth expires_in
	}
	refresh, _ := m["refresh_token"].(string)
	serverID, _ := m["server_id"].(string)
	orgID, _ := m["organization_id"].(string)
	principalID, _ := m["principal_id"].(string)
	publicOrigin, _ := m["public_origin"].(string)
	return Grant{
		AccessToken:    access,
		RefreshToken:   refresh,
		ExpiresIn:      expiresIn,
		ServerID:       serverID,
		OrganizationID: orgID,
		PrincipalID:    principalID,
		PublicOrigin:   publicOrigin,
	}, true
}

func oauthErrorText(m map[string]any, body []byte) string {
	errCode, _ := m["error"].(string)
	desc, _ := m["error_description"].(string)
	if errCode != "" && desc != "" {
		return errCode + ": " + desc
	}
	if errCode != "" {
		return errCode
	}
	if len(body) > 200 {
		body = body[:200]
	}
	return string(body)
}

func postForm(ctx context.Context, client *http.Client, gateway, path string, fields [][2]string) (int, []byte, error) {
	if client == nil {
		client = &http.Client{Timeout: oauthTimeout}
	}
	parts := make([]string, len(fields))
	for i, f := range fields {
		parts[i] = PercentEncode(f[0]) + "=" + PercentEncode(f[1])
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(gateway, "/")+path, strings.NewReader(strings.Join(parts, "&")))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, nil, err
	}
	return resp.StatusCode, body, nil
}

// PercentEncode encodes a query or form value per RFC 3986 (everything except unreserved characters).
func PercentEncode(text string) string {
	var sb strings.Builder
	sb.Grow(len(text))
	for i := range len(text) {
		b := text[i]
		if (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') ||
			b == '-' || b == '.' || b == '_' || b == '~' {
			sb.WriteByte(b)
		} else {
			fmt.Fprintf(&sb, "%%%02X", b)
		}
	}
	return sb.String()
}
