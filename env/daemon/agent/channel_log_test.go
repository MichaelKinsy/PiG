package agent

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
)

func TestFormatTimestampAndLoggerRotation(t *testing.T) {
	cases := []struct {
		ms   uint64
		want string
	}{
		{0, "1970-01-01T00:00:00.000Z"},
		{951_782_400_123, "2000-02-29T00:00:00.123Z"},
		{1_780_000_000_000, "2026-05-28T20:26:40.000Z"},
	}
	for _, tc := range cases {
		if got := FormatTimestamp(tc.ms); got != tc.want {
			t.Fatalf("FormatTimestamp(%d) = %q, want %q", tc.ms, got, tc.want)
		}
	}

	var stderr bytes.Buffer
	logPath := filepath.Join(t.TempDir(), "agent.log")
	l := NewLogger(&stderr)
	l.Open(logPath)
	l.Line("hello")
	l.Close()
	if !strings.Contains(stderr.String(), "hello\n") {
		t.Fatalf("stderr = %q", stderr.String())
	}
	data, err := os.ReadFile(logPath)
	if err != nil || !strings.Contains(string(data), "hello\n") {
		t.Fatalf("log file = (%q, %v)", string(data), err)
	}
}

func TestParseHeadToken(t *testing.T) {
	if tok, ok := ParseHeadToken(`{"type":"pi-env","token":"00ff"}`); !ok || tok != "00ff" {
		t.Fatalf("got (%q, %v), want (00ff, true)", tok, ok)
	}
	for _, bad := range []string{
		`{"type":"pi-env","token":"00FF"}`,
		`{"type":"pi-env","token":""}`,
		`{"type":"pi-env","token":"` + strings.Repeat("a", 65) + `"}`,
		`{"type":"http","token":"00"}`,
		`PI-ENV`,
	} {
		if tok, ok := ParseHeadToken(bad); ok {
			t.Fatalf("ParseHeadToken(%q) = (%q, true), want false", bad, tok)
		}
	}
}

func TestServeEnvChannelHandshakeAndEcho(t *testing.T) {
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		ServeEnvChannel(conn, func(r io.Reader, w io.Writer, _ string, _ func()) error {
			buf := make([]byte, 64)
			n, err := r.Read(buf)
			if err != nil {
				return err
			}
			_, err = w.Write(append([]byte("echo:"), buf[:n]...))
			return err
		})
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	conn, resp, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer func() { _ = conn.Close() }()

	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"pi-env","token":"deadbeef"}`)); err != nil {
		t.Fatalf("write head: %v", err)
	}
	mt, msg, err := conn.ReadMessage()
	if err != nil || mt != websocket.BinaryMessage || string(msg) != "PI-ENV deadbeef\n" {
		t.Fatalf("sync = (%d, %q, %v)", mt, msg, err)
	}
	if err := conn.WriteMessage(websocket.BinaryMessage, []byte("ping")); err != nil {
		t.Fatalf("write binary: %v", err)
	}
	mt, msg, err = conn.ReadMessage()
	if err != nil || mt != websocket.BinaryMessage || string(msg) != "echo:ping" {
		t.Fatalf("echo = (%d, %q, %v)", mt, msg, err)
	}
}
