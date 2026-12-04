package agent

// Ports packages/env/daemon/src/agent/proxy.rs (RequestHead validation/framing,
// header/Location rewriting, response_control size & status guards, and local dialing).

import (
	"encoding/json"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultWindow is the relay flow-control window when connection_open omits one.
	DefaultWindow = uint64(256 * 1024)
	// MaxControlBytes keeps serialized response control messages under Radius' 16 KiB cap.
	MaxControlBytes = 15 * 1024

	localDialTimeout = 10 * time.Second
)

// HeaderPair is one HTTP header name/value pair.
type HeaderPair struct {
	Name  string
	Value string
}

// Target is where a forward channel goes: local port reached from PublicOrigin.
type Target struct {
	Port         uint16
	PublicOrigin string
}

// BodyFraming describes how a forwarded HTTP request body is sent to localhost.
type BodyFramingKind int

const (
	BodyNone BodyFramingKind = iota
	BodyLength
	BodyChunked
)

// BodyFraming holds the framing mode and optional Content-Length.
type BodyFraming struct {
	Kind   BodyFramingKind
	Length uint64
}

// RequestHead is a forward's request head as connection_open describes it.
type RequestHead struct {
	Method  string
	Path    string
	Headers []HeaderPair
}

var droppedRequestHeaders = map[string]bool{
	"host":                  true,
	"connection":            true,
	"upgrade":               true,
	"content-length":        true,
	"transfer-encoding":     true,
	"keep-alive":            true,
	"proxy-connection":      true,
	"te":                    true,
	"trailer":               true,
	"x-radius-shell-origin": true,
	"forwarded":             true,
	"x-forwarded-for":       true,
	"x-real-ip":             true,
}

// ParseRequestHead decodes the request object from a connection_open control message.
func ParseRequestHead(raw any) (*RequestHead, bool) {
	m, ok := raw.(map[string]any)
	if !ok {
		return nil, false
	}
	method, okM := m["method"].(string)
	path, okP := m["path"].(string)
	if !okM || !okP || !strings.HasPrefix(path, "/") {
		return nil, false
	}
	rawHeaders, okH := m["headers"].([]any)
	if !okH {
		return nil, false
	}
	headers := make([]HeaderPair, 0, len(rawHeaders))
	for _, item := range rawHeaders {
		pair, ok := item.([]any)
		if !ok || len(pair) != 2 {
			return nil, false
		}
		k, okK := pair[0].(string)
		v, okV := pair[1].(string)
		if !okK || !okV {
			return nil, false
		}
		headers = append(headers, HeaderPair{Name: k, Value: v})
	}
	return &RequestHead{Method: method, Path: path, Headers: headers}, true
}

// Valid reports whether the request head can be written verbatim on HTTP/1.1 without header/request-line injection.
func (h *RequestHead) Valid() bool {
	if len(h.Method) < 1 || len(h.Method) > 16 { //portlint:allow utf16units HTTP method is ASCII token
		return false
	}
	for i := range len(h.Method) {
		if h.Method[i] < 'A' || h.Method[i] > 'Z' {
			return false
		}
	}
	for i := range len(h.Path) {
		if h.Path[i] < 0x21 || h.Path[i] >= 0x7f {
			return false
		}
	}
	for _, hdr := range h.Headers {
		if !isHTTPToken(hdr.Name) {
			return false
		}
		for i := range len(hdr.Value) {
			if hdr.Value[i] == '\r' || hdr.Value[i] == '\n' || hdr.Value[i] == 0 {
				return false
			}
		}
	}
	return true
}

// Framing returns the request body framing, or (_, false) for conflicting or malformed Content-Length headers.
func (h *RequestHead) Framing() (BodyFraming, bool) {
	var (
		hasLength bool
		firstRaw  string
		parsed    uint64
	)
	for _, hdr := range h.Headers {
		if !strings.EqualFold(hdr.Name, "content-length") {
			continue
		}
		trimmed := strings.TrimSpace(hdr.Value)
		if !hasLength {
			if len(trimmed) == 0 || !isAllASCIIDigits(trimmed) {
				return BodyFraming{}, false
			}
			v, err := strconv.ParseUint(trimmed, 10, 64) //portlint:allow numbers HTTP Content-Length decimal parsing
			if err != nil {
				return BodyFraming{}, false
			}
			hasLength = true
			firstRaw = trimmed
			parsed = v
		} else if trimmed != firstRaw {
			return BodyFraming{}, false
		}
	}
	if hasLength {
		return BodyFraming{Kind: BodyLength, Length: parsed}, true
	}
	if h.Method == "GET" || h.Method == "HEAD" {
		return BodyFraming{Kind: BodyNone}, true
	}
	return BodyFraming{Kind: BodyChunked}, true
}

// Values returns all header values matching name case-insensitively.
func (h *RequestHead) Values(name string) []string {
	var out []string
	for _, hdr := range h.Headers {
		if strings.EqualFold(hdr.Name, name) {
			out = append(out, hdr.Value)
		}
	}
	return out
}

// LocalHeaders rewrites request headers for localhost:<port>: drops hop-by-hop and client-address headers,
// rewrites Origin matching PublicOrigin to http://localhost:<port>, and sets X-Forwarded-Host/Proto.
func LocalHeaders(headers []HeaderPair, target Target) []HeaderPair {
	localOrigin := fmt.Sprintf("http://localhost:%d", target.Port)
	scheme, publicHost, ok := strings.Cut(target.PublicOrigin, "://")
	if !ok {
		scheme = "https"
		publicHost = target.PublicOrigin
	}
	out := make([]HeaderPair, 0, len(headers)+2)
	for _, hdr := range headers {
		lower := strings.ToLower(hdr.Name)
		if droppedRequestHeaders[lower] || lower == "x-forwarded-host" || lower == "x-forwarded-proto" {
			continue
		}
		val := hdr.Value
		if lower == "origin" && val == target.PublicOrigin {
			val = localOrigin
		}
		out = append(out, HeaderPair{Name: hdr.Name, Value: val})
	}
	out = append(out,
		HeaderPair{Name: "X-Forwarded-Host", Value: publicHost},
		HeaderPair{Name: "X-Forwarded-Proto", Value: scheme},
	)
	return out
}

// RewriteLocation rewrites a Location header pointing to http://localhost:<port> or http://127.0.0.1:<port>
// to target.PublicOrigin.
func RewriteLocation(value string, target Target) string {
	for _, prefix := range []string{
		fmt.Sprintf("http://localhost:%d", target.Port),
		fmt.Sprintf("http://127.0.0.1:%d", target.Port),
	} {
		if rest, ok := strings.CutPrefix(value, prefix); ok {
			if rest == "" || strings.HasPrefix(rest, "/") || strings.HasPrefix(rest, "?") {
				return target.PublicOrigin + rest
			}
		}
	}
	return value
}

// ResponseControl builds the serialized JSON `response` control message for a local HTTP response head.
// Returns ("", false) when Radius would reject the head (status outside 200..599 or serialized length > MaxControlBytes).
func ResponseControl(id string, status int, headers []HeaderPair, target Target) (string, bool) {
	if status < 200 || status > 599 {
		return "", false
	}
	encodedHeaders := make([][2]string, len(headers))
	for i, hdr := range headers {
		val := hdr.Value
		if strings.EqualFold(hdr.Name, "location") {
			val = RewriteLocation(val, target)
		}
		encodedHeaders[i] = [2]string{hdr.Name, val}
	}
	//portlint:allow mapkeyorder relay/local JSON object key order is not observable
	raw, err := json.Marshal(map[string]any{ //portlint:allow jsonescape relay proxy control payload
		"version":       int(ProtocolVersion),
		"type":          "response",
		"connection_id": id,
		"status":        status,
		"headers":       encodedHeaders,
	})
	if err != nil || len(raw) > MaxControlBytes {
		return "", false
	}
	return string(raw), true
}

// DialLocal connects to localhost:<port> trying 127.0.0.1 first, then [::1], with a 10s timeout.
func DialLocal(port uint16) (net.Conn, error) {
	dialer := net.Dialer{Timeout: localDialTimeout}
	conn, err := dialer.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err == nil {
		return conn, nil
	}
	return dialer.Dial("tcp", fmt.Sprintf("[::1]:%d", port))
}

func isHTTPToken(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := range len(s) {
		b := s[i]
		if (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') {
			continue
		}
		if strings.IndexByte("!#$%&'*+-.^_`|~", b) >= 0 {
			continue
		}
		return false
	}
	return true
}

func isAllASCIIDigits(s string) bool {
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
