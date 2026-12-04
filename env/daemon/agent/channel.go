package agent

// Ports packages/env/daemon/src/agent/channel.rs

import (
	"encoding/json"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	// ChannelHeadTimeout is how long a client may take to send its pi-env head message.
	ChannelHeadTimeout = 30 * time.Second
	// ChannelPolicyClose is the WebSocket close code for protocol violations on an env channel.
	ChannelPolicyClose = websocket.ClosePolicyViolation
)

// ParseHeadToken parses `{"type":"pi-env","token":"<1 to 64 lowercase hex digits>"}` and returns the token.
func ParseHeadToken(text string) (string, bool) {
	var head struct {
		Type  string `json:"type"`
		Token string `json:"token"`
	}
	if err := json.Unmarshal([]byte(text), &head); err != nil {
		return "", false
	}
	if head.Type != "pi-env" {
		return "", false
	}
	token := head.Token
	if len(token) < 1 || len(token) > 64 { //portlint:allow utf16units head token is ASCII base64url/hex
		return "", false
	}
	for i := range len(token) {
		b := token[i]
		if (b < '0' || b > '9') && (b < 'a' || b > 'f') {
			return "", false
		}
	}
	return token, true
}

// ChannelSessionFunc serves one pi-env frame session over r and w until r returns EOF.
type ChannelSessionFunc func(r io.Reader, w io.Writer, token string, onSilence func()) error

// ServeEnvChannel runs the pi-env env-channel handshake on conn (reading the text head within
// ChannelHeadTimeout, answering with binary `PI-ENV <token>\n`), then bridges binary messages
// to runSession until the socket closes or a protocol violation occurs.
func ServeEnvChannel(conn *websocket.Conn, runSession ChannelSessionFunc) {
	var writeMu sync.Mutex
	writeMsg := func(msgType int, data []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return conn.WriteMessage(msgType, data)
	}
	closePolicy := func(reason string) {
		_ = writeMsg(websocket.CloseMessage, websocket.FormatCloseMessage(ChannelPolicyClose, reason))
		_ = conn.Close()
	}

	_ = conn.SetReadDeadline(time.Now().Add(ChannelHeadTimeout))
	msgType, payload, err := conn.ReadMessage()
	_ = conn.SetReadDeadline(time.Time{})
	if err != nil || msgType != websocket.TextMessage {
		closePolicy("pi-env channels start with a pi-env head")
		return
	}
	token, ok := ParseHeadToken(string(payload))
	if !ok {
		closePolicy("pi-env channels start with a pi-env head")
		return
	}
	if err := writeMsg(websocket.BinaryMessage, []byte("PI-ENV "+token+"\n")); err != nil {
		_ = conn.Close()
		return
	}

	reader := &wsBinaryReader{conn: conn, closePolicy: closePolicy}
	writer := &wsBinaryWriter{writeMsg: writeMsg}
	_ = runSession(reader, writer, token, func() { _ = conn.Close() })
	_ = writeMsg(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
	_ = conn.Close()
}

type wsBinaryReader struct {
	conn        *websocket.Conn
	closePolicy func(reason string)
	pending     []byte
	pos         int
}

func (r *wsBinaryReader) Read(p []byte) (int, error) {
	for r.pos >= len(r.pending) {
		msgType, data, err := r.conn.ReadMessage()
		if err != nil {
			return 0, io.EOF
		}
		switch msgType {
		case websocket.BinaryMessage:
			r.pending = data
			r.pos = 0
		case websocket.TextMessage:
			r.closePolicy("text after the head")
			return 0, io.EOF
		}
	}
	n := copy(p, r.pending[r.pos:])
	r.pos += n
	return n, nil
}

type wsBinaryWriter struct {
	writeMsg func(msgType int, data []byte) error
}

func (w *wsBinaryWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if err := w.writeMsg(websocket.BinaryMessage, p); err != nil {
		return 0, errors.Join(io.ErrClosedPipe, err)
	}
	return len(p), nil
}
