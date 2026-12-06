package agent

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestRequestHeadValidAndFraming(t *testing.T) {
	mk := func(method, path string, hdrs ...HeaderPair) *RequestHead {
		return &RequestHead{Method: method, Path: path, Headers: hdrs}
	}
	if !mk("GET", "/a?b=%20", HeaderPair{"X-A", "b c"}).Valid() {
		t.Fatal("expected valid GET")
	}
	for _, bad := range []*RequestHead{
		mk("GET", "/a b"),
		mk("get", "/"),
		mk("GET", "/", HeaderPair{"X-A", "b\r\nC: d"}),
		mk("GET", "/", HeaderPair{"X A", "b"}),
		mk("GET", "/", HeaderPair{"X-A", "b\x00"}),
	} {
		if bad.Valid() {
			t.Fatalf("expected invalid: %+v", bad)
		}
	}

	if f, ok := mk("GET", "/").Framing(); !ok || f.Kind != BodyNone {
		t.Fatalf("GET framing = (%+v, %v)", f, ok)
	}
	if f, ok := mk("HEAD", "/").Framing(); !ok || f.Kind != BodyNone {
		t.Fatalf("HEAD framing = (%+v, %v)", f, ok)
	}
	if f, ok := mk("DELETE", "/").Framing(); !ok || f.Kind != BodyChunked {
		t.Fatalf("DELETE framing = (%+v, %v)", f, ok)
	}
	if f, ok := mk("GET", "/", HeaderPair{"content-length", "3"}, HeaderPair{"Content-Length", "3"}).Framing(); !ok || f.Kind != BodyLength || f.Length != 3 {
		t.Fatalf("matching CL framing = (%+v, %v)", f, ok)
	}
	if _, ok := mk("POST", "/", HeaderPair{"content-length", "3"}, HeaderPair{"content-length", "4"}).Framing(); ok {
		t.Fatal("conflicting Content-Length should fail")
	}
	if _, ok := mk("POST", "/", HeaderPair{"content-length", "+3"}).Framing(); ok {
		t.Fatal("signed Content-Length should fail")
	}
}

func TestResponseControlAndRewrites(t *testing.T) {
	target := Target{Port: 5173, PublicOrigin: "https://fwd--abc--x1.rdtun.example"}
	id := "0123abcd-4567-4890-abcd-ef0123456789"

	ctrl, ok := ResponseControl(id, 302, []HeaderPair{{"Location", "http://localhost:5173/a"}}, target)
	if !ok {
		t.Fatal("expected ordinary 302 head accepted")
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(ctrl), &parsed); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if parsed["status"] != float64(302) {
		t.Fatalf("status = %v", parsed["status"])
	}
	hdrs := parsed["headers"].([]any)[0].([]any)
	if hdrs[0] != "Location" || hdrs[1] != "https://fwd--abc--x1.rdtun.example/a" {
		t.Fatalf("rewritten Location = %v", hdrs)
	}
	for _, status := range []int{101, 199, 600, 999} {
		if _, ok := ResponseControl(id, status, nil, target); ok {
			t.Fatalf("status %d should be rejected", status)
		}
	}
	// JSON escaping counts toward MaxControlBytes.
	if _, ok := ResponseControl(id, 200, []HeaderPair{{"X-Echo", strings.Repeat(`"`, MaxControlBytes/2)}}, target); ok {
		t.Fatal("escaped header exceeding MaxControlBytes should be rejected")
	}
	if _, ok := ResponseControl(id, 200, []HeaderPair{{"X-Echo", strings.Repeat("a", MaxControlBytes-200)}}, target); !ok {
		t.Fatal("header fitting MaxControlBytes should be accepted")
	}

	if got := RewriteLocation("http://localhost:5173/a?b", target); got != "https://fwd--abc--x1.rdtun.example/a?b" {
		t.Fatalf("RewriteLocation localhost = %q", got)
	}
	if got := RewriteLocation("http://127.0.0.1:5173", target); got != "https://fwd--abc--x1.rdtun.example" {
		t.Fatalf("RewriteLocation 127.0.0.1 = %q", got)
	}
	if got := RewriteLocation("http://localhost:51730/", target); got != "http://localhost:51730/" {
		t.Fatalf("RewriteLocation other port = %q", got)
	}

	gotHeaders := LocalHeaders([]HeaderPair{
		{"Origin", "https://fwd--abc--x1.rdtun.example"},
		{"Host", "fwd--abc--x1.rdtun.example"},
		{"X-Forwarded-Host", "elsewhere"},
		{"Cookie", "a=b"},
	}, target)
	wantHeaders := []HeaderPair{
		{"Origin", "http://localhost:5173"},
		{"Cookie", "a=b"},
		{"X-Forwarded-Host", "fwd--abc--x1.rdtun.example"},
		{"X-Forwarded-Proto", "https"},
	}
	if !reflect.DeepEqual(gotHeaders, wantHeaders) {
		t.Fatalf("LocalHeaders = %+v, want %+v", gotHeaders, wantHeaders)
	}
}
