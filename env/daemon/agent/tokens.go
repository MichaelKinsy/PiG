package agent

// Ports Tokens and UUID framing helpers from packages/env/daemon/src/agent/relay.rs

import (
	"context"
	"encoding/hex"
	"fmt"
	"net/http"
	"sync"
)

const (
	// RefreshMarginMS is how far ahead of expiry access tokens are refreshed (5 minutes).
	RefreshMarginMS = 5 * 60 * 1000
	// ProtocolVersion is the Radius host-v5 envelope version.
	ProtocolVersion = byte(2)
	// DataHeaderBytes is the fixed header size of a host-socket binary data frame (version + kind + 16-byte UUID).
	DataHeaderBytes = 18
	// FrameBinary carries HTTP body bytes on the host socket.
	FrameBinary = byte(1)
	// FrameEnd signals end-of-body on the host socket.
	FrameEnd = byte(3)
)

// TokenFailureKind classifies why Tokens.Access could not return a valid access token.
type TokenFailureKind int

const (
	// TokenFailureRevoked: the gateway refused the refresh token (machine removed).
	TokenFailureRevoked TokenFailureKind = iota
	// TokenFailureReplaced: credentials.json on disk changed (re-enrolled or uninstalled).
	TokenFailureReplaced
	// TokenFailureFailed: transient network/disk/5xx error worth retrying.
	TokenFailureFailed
)

// TokenFailure is returned by Tokens.Access.
type TokenFailure struct {
	Kind    TokenFailureKind
	Message string
}

func (f *TokenFailure) Error() string {
	switch f.Kind {
	case TokenFailureRevoked:
		return "revoked: " + f.Message
	case TokenFailureReplaced:
		return "credentials.json changed: enrolled again"
	default:
		return f.Message
	}
}

// Tokens manages the agent's access token with single-flight refresh and disk re-enrollment detection.
type Tokens struct {
	state       State
	gateway     string
	client      *http.Client
	logger      *Logger
	mu          sync.Mutex
	credentials Credentials
	refreshMu   sync.Mutex
}

// NewTokens returns a Tokens manager initialized with credentials.
func NewTokens(state State, gateway string, credentials Credentials, client *http.Client, logger *Logger) *Tokens {
	return &Tokens{
		state:       state,
		gateway:     gateway,
		client:      client,
		logger:      logger,
		credentials: credentials,
	}
}

// Access returns a current access token, refreshing when it expires within 5 minutes or when refused matches
// the current access token (e.g. after a 401). A failed refresh of an unexpired token falls back to that token,
// and concurrent callers while a refresh is in flight also reuse an unexpired token.
func (t *Tokens) Access(ctx context.Context, refused string) (string, *TokenFailure) {
	now := NowMS()
	t.mu.Lock()
	seen := t.credentials
	t.mu.Unlock()

	isRefused := refused != "" && refused == seen.AccessToken
	if !isRefused && seen.ExpiresAt > now+RefreshMarginMS {
		return seen.AccessToken, nil
	}

	if !t.refreshMu.TryLock() {
		if !isRefused && seen.ExpiresAt > now {
			return seen.AccessToken, nil
		}
		t.refreshMu.Lock()
	}
	defer t.refreshMu.Unlock()

	t.mu.Lock()
	current := t.credentials
	t.mu.Unlock()
	if current.AccessToken != seen.AccessToken && current.ExpiresAt > now+RefreshMarginMS {
		return current.AccessToken, nil
	}

	onDisk, err := t.state.Credentials()
	if err != nil {
		return "", &TokenFailure{Kind: TokenFailureFailed, Message: err.Error()}
	}
	if onDisk == nil || onDisk.RefreshToken != current.RefreshToken {
		return "", &TokenFailure{Kind: TokenFailureReplaced}
	}

	grant, terr := Refresh(ctx, t.client, t.gateway, current.RefreshToken)
	if terr == nil {
		refreshToken := grant.RefreshToken
		if refreshToken == "" {
			refreshToken = current.RefreshToken
		}
		refreshed := Credentials{
			AccessToken:  grant.AccessToken,
			RefreshToken: refreshToken,
			ExpiresAt:    now + grant.ExpiresIn*1000,
		}
		if err := t.state.WriteCredentials(&refreshed); err != nil && t.logger != nil {
			t.logger.Line("writing credentials.json: " + err.Error())
		}
		t.mu.Lock()
		t.credentials = refreshed
		t.mu.Unlock()
		return refreshed.AccessToken, nil
	}

	switch terr.Kind {
	case TokenRejected:
		return "", &TokenFailure{Kind: TokenFailureRevoked, Message: terr.Message}
	case TokenClaimed, TokenMismatch:
		return "", &TokenFailure{Kind: TokenFailureRevoked, Message: terr.Error()}
	default:
		if isRefused || current.ExpiresAt <= now {
			return "", &TokenFailure{Kind: TokenFailureFailed, Message: "refreshing the access token: " + terr.Error()}
		}
		if t.logger != nil {
			t.logger.Line("refreshing the access token: " + terr.Error())
		}
		return current.AccessToken, nil
	}
}

// ValidConnectionID reports whether id is a lowercase hyphenated 36-character UUID.
func ValidConnectionID(id string) bool {
	if len(id) != 36 {
		return false
	}
	for i := range len(id) {
		b := id[i]
		switch i {
		case 8, 13, 18, 23:
			if b != '-' {
				return false
			}
		default:
			if (b < '0' || b > '9') && (b < 'a' || b > 'f') {
				return false
			}
		}
	}
	return true
}

// ParseUUID decodes a hyphenated UUID string into 16 bytes (zeroed on malformed input).
func ParseUUID(id string) [16]byte {
	var raw [32]byte
	n := 0
	for i := range len(id) {
		if id[i] == '-' {
			continue
		}
		if n < 32 {
			raw[n] = id[i]
			n++
		}
	}
	var out [16]byte
	_, _ = hex.Decode(out[:], raw[:n])
	return out
}

// FormatUUID formats 16 bytes as a lowercase hyphenated UUID string.
func FormatUUID(b []byte) string {
	if len(b) < 16 {
		return ""
	}
	h := hex.EncodeToString(b[:16])
	return fmt.Sprintf("%s-%s-%s-%s-%s", h[0:8], h[8:12], h[12:16], h[16:20], h[20:32])
}

// EncodeDataFrame builds a host-socket binary data frame (version + kind + 16-byte UUID + payload).
func EncodeDataFrame(id string, kind byte, payload []byte) []byte {
	frame := make([]byte, DataHeaderBytes+len(payload))
	frame[0] = ProtocolVersion
	frame[1] = kind
	u := ParseUUID(id)
	copy(frame[2:DataHeaderBytes], u[:])
	copy(frame[DataHeaderBytes:], payload)
	return frame
}
