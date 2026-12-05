package agent

// Ports packages/env/daemon/src/agent/origin.rs

import "strings"

type originSource int

const (
	sourceForward originSource = iota
	sourceMachine
	sourceRadius
	sourceElsewhere
)

// Admits reports whether the owner's channel of kind ("http" or "ws") with method and Origin headers
// may reach the forward at publicOrigin.
func Admits(kind, method string, origins []string, publicOrigin string) bool {
	for _, origin := range origins {
		switch classifyOrigin(origin, publicOrigin) {
		case sourceForward, sourceMachine:
			continue
		case sourceRadius:
			if kind == "ws" {
				return false
			}
			if method != "GET" && method != "HEAD" {
				return false
			}
		case sourceElsewhere:
			if kind == "ws" {
				return false
			}
		}
	}
	return true
}

func classifyOrigin(origin, publicOrigin string) originSource {
	if origin == publicOrigin {
		return sourceForward
	}
	scheme, host, ok := strings.Cut(publicOrigin, "://")
	if !ok {
		return sourceElsewhere
	}
	first, domain, ok := strings.Cut(host, ".")
	if !ok {
		return sourceElsewhere
	}
	otherScheme, otherHost, ok := strings.Cut(origin, "://")
	if !ok {
		return sourceElsewhere
	}
	parts := strings.Split(first, "--")
	var label string
	hasLabel := len(parts) >= 2
	if hasLabel {
		label = parts[1]
	}
	if otherFirst, otherDomain, ok := strings.Cut(otherHost, "."); ok && otherDomain == domain && otherScheme == scheme {
		if rest, ok := strings.CutPrefix(otherFirst, "fwd--"); ok {
			if otherLabel, id, ok := strings.Cut(rest, "--"); ok && hasLabel && otherLabel == label && len(id) > 0 && isASCIIAlnum(id) {
				return sourceMachine
			}
		}
	}
	if otherHost == domain || strings.HasSuffix(otherHost, "."+domain) {
		return sourceRadius
	}
	return sourceElsewhere
}

func isASCIIAlnum(s string) bool {
	for i := range len(s) {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}
