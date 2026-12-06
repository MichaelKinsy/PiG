package agent

// Ports the Radius relay host loop (connect, heartbeat, control/data dispatch,
// env channels, owner HTTP 404, and forward HTTP/WS proxy) from
// packages/env/daemon/src/agent/relay.rs and proxy.rs.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"github.com/MichaelKinsy/PiG/internal/tlsdistrust"
)

const (
	hostSubprotocol    = "pi-server.host.v5"
	channelSubprotocol = "pi-server.channel.v1"

	heartbeatIdleMS    = 20_000
	heartbeatTimeoutMS = 60_000
	heartbeatTick      = 5 * time.Second
	handshakeTimeout   = 30 * time.Second
	retryInitial       = 1 * time.Second
	retryMax           = 30 * time.Second
	revokedRetry       = 300 * time.Second
	replacedCode       = 1012
	replacedReason     = "Server host replaced"
	bodyChunkSize      = 256 * 1024

	ownerHTTPText     = "This machine runs pi-env without Pi.\n"
	foreignOriginText = "This page may not send requests to this port forward.\n"
	busyText          = "This port forward has too many visitors right now; try again later.\n"
	unknownForwardTxt = "This port forward does not exist (any more).\n"
	invalidRequestTxt = "This request cannot be passed on to the forwarded port.\n"
)

// RelayAgent holds the shared state for running the Radius relay host.
type RelayAgent struct {
	State      State
	Config     *AgentConfig
	Tokens     *Tokens
	Forwards   *Forwards
	Logger     *Logger
	HTTPClient *http.Client
	Dialer     *websocket.Dialer
	// RunEnvSession serves one pi-env frame session over a channel socket's binary stream.
	RunEnvSession ChannelSessionFunc
	// StatusWriter overrides status.json persistence (optional, defaults to State.WriteStatus).
	StatusWriter func(status map[string]any)
}

// RunRelay connects to the Radius relay and serves channels until ctx is cancelled or credentials are replaced.
func (a *RelayAgent) RunRelay(ctx context.Context) error {
	retry := retryInitial
	replace := true
	refused := ""

	for {
		if ctx.Err() != nil {
			a.report(map[string]any{"relay": "stopped", "error": ctx.Err().Error()})
			return ctx.Err()
		}
		a.report(map[string]any{"relay": "connecting"})
		token, fail := a.Tokens.Access(ctx, refused)
		refused = ""
		if fail != nil {
			switch fail.Kind {
			case TokenFailureRevoked:
				a.logLine("the gateway refused this machine's grant: " + fail.Message)
				a.report(map[string]any{"relay": "revoked", "error": fail.Message})
				if !sleepContext(ctx, revokedRetry) {
					return ctx.Err()
				}
				continue
			case TokenFailureReplaced:
				a.logLine("stopping: credentials.json changed: enrolled again")
				a.report(map[string]any{"relay": "stopped", "error": "credentials.json changed: enrolled again"})
				return nil
			default:
				retry = a.waitRetry(ctx, fail.Message, retry)
				continue
			}
		}

		conn, status, body, err := a.dialHost(ctx, token, replace)
		if err != nil {
			if status == http.StatusUnauthorized {
				refused = token
				retry = a.waitRetry(ctx, fmt.Sprintf("401: %s", body), retry)
				continue
			}
			retry = a.waitRetry(ctx, err.Error(), retry)
			continue
		}

		retry = retryInitial
		replace = true
		a.logLine("connected to the relay")
		a.report(map[string]any{"relay": "connected"})

		code, reason := a.serveHost(ctx, conn)
		if ctx.Err() != nil {
			a.report(map[string]any{"relay": "stopped", "error": ctx.Err().Error()})
			return ctx.Err()
		}
		var msg string
		switch {
		case code == replacedCode && reason == replacedReason:
			replace = false
			msg = "another agent with this server ID took over; waiting for it to disconnect"
		case reason != "":
			msg = fmt.Sprintf("relay closed (%d %s)", code, reason)
		default:
			msg = fmt.Sprintf("relay closed (%d)", code)
		}
		retry = a.waitRetry(ctx, msg, retry)
	}
}

func (a *RelayAgent) logLine(text string) {
	if a.Logger != nil {
		a.Logger.Line(text)
	}
}

func (a *RelayAgent) report(status map[string]any) {
	status["pid"] = os.Getpid()
	status["serverId"] = a.Config.ServerID
	status["updatedAt"] = FormatTimestamp(NowMS())
	if a.StatusWriter != nil {
		a.StatusWriter(status)
		return
	}
	if err := a.State.WriteStatus(status); err != nil {
		a.logLine("writing status.json: " + err.Error())
	}
}

func (a *RelayAgent) waitRetry(ctx context.Context, msg string, retry time.Duration) time.Duration {
	a.logLine(fmt.Sprintf("relay: %s; retrying in %d s", msg, int(retry/time.Second)))
	a.report(map[string]any{"relay": "retrying", "error": msg})
	sleepContext(ctx, retry)
	next := min(retry*2, retryMax)
	return next
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (a *RelayAgent) wsURL(path string) string {
	base := strings.TrimRight(a.Config.Gateway, "/")
	if rest, ok := strings.CutPrefix(base, "https://"); ok {
		return "wss://" + rest + path
	}
	if rest, ok := strings.CutPrefix(base, "http://"); ok {
		return "ws://" + rest + path
	}
	return base + path
}

func (a *RelayAgent) dialWS(ctx context.Context, path, subprotocol, token string) (*websocket.Conn, int, string, error) {
	dialer := a.Dialer
	if dialer == nil {
		dialer = &websocket.Dialer{HandshakeTimeout: handshakeTimeout}
	}
	d := *dialer
	d.TLSClientConfig = tlsdistrust.Harden(d.TLSClientConfig)
	d.Subprotocols = []string{subprotocol}
	hdr := http.Header{"Authorization": []string{"Bearer " + token}}
	conn, resp, err := d.DialContext(ctx, a.wsURL(path), hdr)
	status := 0
	var body string
	if resp != nil {
		status = resp.StatusCode
		if resp.Body != nil {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			body = strings.TrimSpace(string(b))
			_ = resp.Body.Close()
		}
	}
	if err != nil {
		return nil, status, body, err
	}
	return conn, status, body, nil
}

func (a *RelayAgent) dialHost(ctx context.Context, token string, replace bool) (*websocket.Conn, int, string, error) {
	name := ""
	if a.Config.Name != nil && *a.Config.Name != "" {
		name = *a.Config.Name
	} else {
		name, _ = os.Hostname()
	}
	q := ""
	if replace {
		q = "replace=1&"
	}
	path := fmt.Sprintf("/v1/servers/%s/connect?%sname=%s", a.Config.ServerID, q, PercentEncode(name))
	conn, status, body, err := a.dialWS(ctx, path, hostSubprotocol, token)
	if err != nil {
		return nil, status, body, err
	}
	if conn.Subprotocol() != hostSubprotocol {
		_ = conn.Close()
		return nil, status, body, fmt.Errorf("the relay does not speak %s", hostSubprotocol)
	}
	return conn, status, body, nil
}

type activeChannel interface {
	end()
}

type relayHost struct {
	agent        *RelayAgent
	conn         *websocket.Conn
	writeMu      sync.Mutex
	mu           sync.Mutex
	channels     map[string]activeChannel
	closed       atomic.Bool
	lastReceived atomic.Uint64
}

func (a *RelayAgent) serveHost(ctx context.Context, conn *websocket.Conn) (int, string) {
	h := &relayHost{
		agent:    a,
		conn:     conn,
		channels: map[string]activeChannel{},
	}
	h.lastReceived.Store(NowMS())

	stopCtx := context.AfterFunc(ctx, func() {
		h.closed.Store(true)
		_ = conn.Close()
	})
	defer stopCtx()

	go h.heartbeat() //portlint:allow golifetime relay heartbeat exits when h.closed is set

	closeCode := websocket.CloseAbnormalClosure
	closeReason := ""
	for {
		msgType, payload, err := conn.ReadMessage()
		if err != nil {
			if ce, ok := errors.AsType[*websocket.CloseError](err); ok {
				closeCode = ce.Code
				closeReason = ce.Text
			} else {
				closeReason = err.Error()
			}
			break
		}
		h.lastReceived.Store(NowMS())
		switch msgType {
		case websocket.TextMessage:
			var rawCtrl map[string]json.RawMessage
			if err := json.Unmarshal(payload, &rawCtrl); err != nil {
				closeReason = "invalid relay message"
				_ = conn.Close()
				goto done
			}
			ctrl, _ := decodeStatusScalar(payload).(map[string]any)
			h.handleControl(ctx, ctrl)
		case websocket.BinaryMessage:
			h.handleData(payload)
		}
	}

done:
	h.closed.Store(true)
	_ = conn.Close()
	h.mu.Lock()
	toEnd := make([]activeChannel, 0, len(h.channels))
	for _, ch := range h.channels {
		toEnd = append(toEnd, ch)
	}
	h.channels = map[string]activeChannel{}
	h.mu.Unlock()
	for _, ch := range toEnd {
		ch.end()
	}
	return closeCode, closeReason
}

func (h *relayHost) heartbeat() {
	var lastPing uint64
	ticker := time.NewTicker(heartbeatTick)
	defer ticker.Stop()
	for range ticker.C {
		if h.closed.Load() {
			return
		}
		now := NowMS()
		received := h.lastReceived.Load()
		ref := max(received, lastPing)
		if now < ref {
			h.lastReceived.Store(now)
			lastPing = now
			continue
		}
		if now-received >= heartbeatTimeoutMS {
			h.agent.logLine(fmt.Sprintf("no message from the relay for %d s", (now-received)/1000))
			_ = h.conn.Close()
			return
		}
		if now-ref >= heartbeatIdleMS {
			lastPing = now
			h.sendControl(map[string]any{"version": int(ProtocolVersion), "type": "ping"})
		}
	}
}

func (h *relayHost) sendText(text string) {
	if h.closed.Load() {
		return
	}
	h.writeMu.Lock()
	err := h.conn.WriteMessage(websocket.TextMessage, []byte(text))
	h.writeMu.Unlock()
	if err != nil {
		_ = h.conn.Close()
	}
}

func (h *relayHost) sendControl(ctrl map[string]any) {
	//portlint:allow mapkeyorder relay/local JSON object key order is not observable
	b, err := json.Marshal(ctrl) //portlint:allow jsonescape relay websocket control message
	if err != nil {
		return
	}
	h.sendText(string(b))
}

func (h *relayHost) sendData(id string, kind byte, payload []byte) {
	if h.closed.Load() {
		return
	}
	frame := EncodeDataFrame(id, kind, payload)
	h.writeMu.Lock()
	err := h.conn.WriteMessage(websocket.BinaryMessage, frame)
	h.writeMu.Unlock()
	if err != nil {
		_ = h.conn.Close()
	}
}

func (h *relayHost) refuse(id string, code int) {
	ctrl := map[string]any{
		"version":       int(ProtocolVersion),
		"type":          "connection_close",
		"connection_id": id,
	}
	if code > 0 {
		ctrl["code"] = code
	}
	h.sendControl(ctrl)
}

func (h *relayHost) respondText(id string, status int, text string) {
	h.sendControl(map[string]any{
		"version":       int(ProtocolVersion),
		"type":          "response",
		"connection_id": id,
		"status":        status,
		"headers":       [][2]string{{"content-type", "text/plain; charset=utf-8"}},
	})
	h.sendData(id, FrameBinary, []byte(text))
	h.sendData(id, FrameEnd, nil)
}

func (h *relayHost) register(id string, ch activeChannel) bool {
	h.mu.Lock()
	if h.closed.Load() {
		h.mu.Unlock()
		ch.end()
		return false
	}
	h.channels[id] = ch
	h.mu.Unlock()
	return true
}

func (h *relayHost) remove(id string) bool {
	h.mu.Lock()
	_, ok := h.channels[id]
	delete(h.channels, id)
	h.mu.Unlock()
	return ok
}

func (h *relayHost) endChannel(id string) {
	h.mu.Lock()
	ch, ok := h.channels[id]
	delete(h.channels, id)
	h.mu.Unlock()
	if ok {
		ch.end()
		h.refuse(id, ChannelPolicyClose)
	}
}

func (h *relayHost) handleControl(ctx context.Context, ctrl map[string]any) {
	id, _ := ctrl["connection_id"].(string)
	typ, _ := ctrl["type"].(string)
	switch typ {
	case "ping":
		h.sendControl(map[string]any{"version": int(ProtocolVersion), "type": "pong"})
	case "connection_close":
		h.mu.Lock()
		ch, ok := h.channels[id]
		delete(h.channels, id)
		h.mu.Unlock()
		if ok {
			ch.end()
		}
	case "credit":
		h.mu.Lock()
		ch, ok := h.channels[id]
		h.mu.Unlock()
		if ok {
			if hc, isHTTP := ch.(*httpProxyChannel); isHTTP {
				if bytesF, okB := ctrl["bytes"].(float64); okB && bytesF > 0 {
					hc.addCredit(uint64(bytesF))
				}
			}
		}
	case "connection_open":
		if ValidConnectionID(id) {
			h.handleOpen(ctx, id, ctrl)
		}
	}
}

func (h *relayHost) handleData(frame []byte) {
	if len(frame) < DataHeaderBytes || frame[0] != ProtocolVersion {
		return
	}
	id := FormatUUID(frame[2:DataHeaderBytes])
	h.mu.Lock()
	ch := h.channels[id]
	h.mu.Unlock()
	if hc, ok := ch.(*httpProxyChannel); ok {
		hc.pushBody(frame[DataHeaderBytes:], frame[1])
	}
}

func (h *relayHost) handleOpen(ctx context.Context, id string, open map[string]any) {
	cfg := h.agent.Config
	principal, isMap := open["principal"].(map[string]any)
	owner := isMap &&
		principal["kind"] == "user" &&
		principal["id"] == cfg.PrincipalID &&
		principal["organization_id"] == cfg.OrganizationID
	anonymous := open["principal"] == nil

	kind, _ := open["kind"].(string)
	fwdID, hasFwd := open["forward"].(string)

	switch {
	case kind == "ws" && !hasFwd && owner && open["request"] == nil && open["public_origin"] == nil:
		h.openEnvChannel(ctx, id)
	case (kind == "http" || kind == "ws") && hasFwd && (owner || anonymous):
		h.openForward(ctx, id, kind, fwdID, owner, open)
	case kind == "http" && !hasFwd && owner:
		h.respondText(id, http.StatusNotFound, ownerHTTPText)
	default:
		h.refuse(id, ChannelPolicyClose)
	}
}

type wsChannelGroup struct {
	mu    sync.Mutex
	conns []*websocket.Conn
	ended atomic.Bool
}

func (g *wsChannelGroup) add(c *websocket.Conn) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.ended.Load() {
		_ = c.Close()
		return false
	}
	g.conns = append(g.conns, c)
	return true
}

func (g *wsChannelGroup) end() {
	g.mu.Lock()
	g.ended.Store(true)
	conns := g.conns
	g.conns = nil
	g.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

func (h *relayHost) dialChannelSocket(ctx context.Context, id string) (*websocket.Conn, error) {
	path := fmt.Sprintf("/v1/servers/%s/channels/%s", h.agent.Config.ServerID, id)
	stale := ""
	for {
		token, fail := h.agent.Tokens.Access(ctx, stale)
		if fail != nil {
			return nil, fail
		}
		conn, status, _, err := h.agent.dialWS(ctx, path, channelSubprotocol, token)
		if err == nil {
			return conn, nil
		}
		if status == http.StatusUnauthorized && stale == "" {
			stale = token
			continue
		}
		return nil, err
	}
}

func (h *relayHost) openEnvChannel(ctx context.Context, id string) {
	group := &wsChannelGroup{}
	if !h.register(id, group) {
		return
	}
	go func() {
		defer h.remove(id)
		defer group.end()
		conn, err := h.dialChannelSocket(ctx, id)
		if err != nil {
			h.agent.logLine(fmt.Sprintf("env channel %s: %v", id, err))
			h.refuse(id, websocket.CloseInternalServerErr)
			return
		}
		if !group.add(conn) {
			return
		}
		if h.agent.RunEnvSession != nil {
			ServeEnvChannel(conn, h.agent.RunEnvSession)
		}
	}()
}

func (h *relayHost) openForward(ctx context.Context, id, kind, fwdID string, owner bool, open map[string]any) {
	req, okR := ParseRequestHead(open["request"])
	pubOrigin, okO := open["public_origin"].(string)
	if !okR || !okO {
		h.refuse(id, ChannelPolicyClose)
		return
	}
	if !req.Valid() {
		h.refuseForward(id, kind, http.StatusBadRequest, invalidRequestTxt)
		return
	}
	if owner && !Admits(kind, req.Method, req.Values("origin"), pubOrigin) {
		h.refuseForward(id, kind, http.StatusForbidden, foreignOriginText)
		return
	}

	var (
		fwd   Forward
		found bool
		visit *Visit
	)
	if owner {
		fwd, found = h.agent.Forwards.Get(fwdID)
	} else {
		vk := VisitSocket
		if kind == "http" {
			vk = VisitRequest
		}
		adm, f, v := h.agent.Forwards.Admit(fwdID, vk, func() { h.endChannel(id) })
		switch adm {
		case AdmissionAdmitted:
			fwd, found, visit = f, true, v
		case AdmissionFull:
			h.refuseForward(id, kind, http.StatusServiceUnavailable, busyText)
			return
		default:
			found = false
		}
	}

	if !found {
		if visit != nil {
			visit.Release()
		}
		if kind == "http" {
			h.respondText(id, http.StatusNotFound, unknownForwardTxt)
		} else {
			h.refuse(id, ChannelPolicyClose)
		}
		return
	}

	target := Target{Port: fwd.Port, PublicOrigin: pubOrigin}
	if kind == "http" {
		win := DefaultWindow
		if wF, ok := open["window"].(float64); ok && wF > 0 {
			win = uint64(wF)
		}
		h.openHTTPForward(id, req, target, win, visit)
	} else {
		h.openWSForward(ctx, id, req, target, visit)
	}
}

func (h *relayHost) refuseForward(id, kind string, status int, text string) {
	if kind == "http" {
		h.respondText(id, status, text)
	} else {
		h.refuse(id, ChannelPolicyClose)
	}
}

type bodyChunk struct {
	data []byte
	eof  bool
}

type httpProxyChannel struct {
	bodyCh   chan bodyChunk
	creditMu sync.Mutex
	cond     *sync.Cond
	credit   uint64
	ended    atomic.Bool
	localMu  sync.Mutex
	local    net.Conn
}

func newHTTPProxyChannel(window uint64) *httpProxyChannel {
	c := &httpProxyChannel{
		bodyCh: make(chan bodyChunk, 64),
		credit: window,
	}
	c.cond = sync.NewCond(&c.creditMu)
	return c
}

func (c *httpProxyChannel) pushBody(payload []byte, kind byte) {
	if c.ended.Load() {
		return
	}
	if kind == FrameEnd {
		select {
		case c.bodyCh <- bodyChunk{eof: true}:
		default:
		}
		return
	}
	cp := append([]byte(nil), payload...)
	select {
	case c.bodyCh <- bodyChunk{data: cp}:
	default:
	}
}

func (c *httpProxyChannel) addCredit(n uint64) {
	c.creditMu.Lock()
	c.credit += n
	c.cond.Broadcast()
	c.creditMu.Unlock()
}

func (c *httpProxyChannel) takeCredit(wanted uint64) (uint64, bool) {
	c.creditMu.Lock()
	defer c.creditMu.Unlock()
	for c.credit == 0 && !c.ended.Load() {
		c.cond.Wait()
	}
	if c.ended.Load() {
		return 0, false
	}
	taken := min(wanted, c.credit)
	c.credit -= taken
	return taken, true
}

func (c *httpProxyChannel) end() {
	if c.ended.Swap(true) {
		return
	}
	c.localMu.Lock()
	local := c.local
	c.localMu.Unlock()
	if local != nil {
		_ = local.Close()
	}
	c.creditMu.Lock()
	c.cond.Broadcast()
	c.creditMu.Unlock()
}

func (h *relayHost) openHTTPForward(id string, req *RequestHead, target Target, window uint64, visit *Visit) {
	ch := newHTTPProxyChannel(window)
	if !h.register(id, ch) {
		if visit != nil {
			visit.Release()
		}
		return
	}
	if visit != nil && visit.Ended() {
		visit.Release()
		h.endChannel(id)
		return
	}

	go func() {
		defer func() {
			if visit != nil {
				visit.Release()
			}
			h.remove(id)
			ch.end()
		}()
		framing, ok := req.Framing()
		if !ok {
			h.respondText(id, http.StatusBadRequest, invalidRequestTxt)
			return
		}
		local, err := DialLocal(target.Port)
		if err != nil {
			if !ch.ended.Load() {
				h.respondText(id, http.StatusBadGateway, fmt.Sprintf("Nothing is listening on port %d of this machine.\n", target.Port))
			}
			return
		}
		ch.localMu.Lock()
		ch.local = local
		ch.localMu.Unlock()
		if ch.ended.Load() {
			_ = local.Close()
			return
		}

		var head strings.Builder
		fmt.Fprintf(&head, "%s %s HTTP/1.1\r\n", req.Method, req.Path)
		for _, hdr := range LocalHeaders(req.Headers, target) {
			fmt.Fprintf(&head, "%s: %s\r\n", hdr.Name, hdr.Value)
		}
		fmt.Fprintf(&head, "Host: localhost:%d\r\nConnection: close\r\n", target.Port)
		switch framing.Kind {
		case BodyLength:
			fmt.Fprintf(&head, "Content-Length: %d\r\n", framing.Length)
		case BodyChunked:
			head.WriteString("Transfer-Encoding: chunked\r\n")
		}
		head.WriteString("\r\n")
		if _, err := io.WriteString(local, head.String()); err != nil {
			if !ch.ended.Load() {
				h.respondText(id, http.StatusBadGateway, fmt.Sprintf("Nothing is listening on port %d of this machine.\n", target.Port))
			}
			return
		}

		go func() {
			remaining := framing.Length
			for !ch.ended.Load() {
				chunk := <-ch.bodyCh
				if chunk.eof {
					if framing.Kind == BodyChunked {
						_, _ = io.WriteString(local, "0\r\n\r\n")
					} else if framing.Kind == BodyLength && remaining != 0 {
						ch.end()
						h.refuse(id, 0)
					}
					return
				}
				if len(chunk.data) == 0 {
					continue
				}
				switch framing.Kind {
				case BodyChunked:
					_, err := fmt.Fprintf(local, "%x\r\n", len(chunk.data))
					if err == nil {
						_, err = local.Write(chunk.data)
					}
					if err == nil {
						_, err = io.WriteString(local, "\r\n")
					}
					if err != nil {
						return
					}
					h.sendControl(map[string]any{"version": int(ProtocolVersion), "type": "credit", "connection_id": id, "bytes": len(chunk.data)})
				case BodyLength:
					if uint64(len(chunk.data)) > remaining {
						ch.end()
						h.refuse(id, 0)
						return
					}
					remaining -= uint64(len(chunk.data))
					if _, err := local.Write(chunk.data); err != nil {
						return
					}
					h.sendControl(map[string]any{"version": int(ProtocolVersion), "type": "credit", "connection_id": id, "bytes": len(chunk.data)})
				default:
					ch.end()
					h.refuse(id, 0)
					return
				}
			}
		}()

		br := bufio.NewReader(local)
		resp, err := http.ReadResponse(br, &http.Request{Method: req.Method})
		if err != nil {
			if !ch.ended.Load() {
				h.respondText(id, http.StatusBadGateway, fmt.Sprintf("Nothing is listening on port %d of this machine.\n", target.Port))
			}
			return
		}
		defer func() { _ = resp.Body.Close() }()

		var respHeaders []HeaderPair
		for k, vals := range resp.Header {
			for _, v := range vals {
				respHeaders = append(respHeaders, HeaderPair{Name: textproto.CanonicalMIMEHeaderKey(k), Value: v})
			}
		}
		ctrl, ok := ResponseControl(id, resp.StatusCode, respHeaders, target)
		if !ok {
			if !ch.ended.Load() {
				h.respondText(id, http.StatusBadGateway, fmt.Sprintf("The server on port %d of this machine answered with a response that cannot be passed on.\n", target.Port))
			}
			return
		}
		h.sendText(ctrl)

		buf := make([]byte, bodyChunkSize)
		for {
			n, rerr := resp.Body.Read(buf)
			if n > 0 {
				sent := 0
				for sent < n {
					taken, ok := ch.takeCredit(uint64(n - sent))
					if !ok {
						return
					}
					h.sendData(id, FrameBinary, buf[sent:sent+int(taken)])
					sent += int(taken)
				}
			}
			if rerr == io.EOF {
				h.sendData(id, FrameEnd, nil)
				return
			}
			if rerr != nil {
				if !ch.ended.Load() {
					h.refuse(id, 0)
				}
				return
			}
		}
	}()
}

func (h *relayHost) openWSForward(ctx context.Context, id string, req *RequestHead, target Target, visit *Visit) {
	group := &wsChannelGroup{}
	if !h.register(id, group) {
		if visit != nil {
			visit.Release()
		}
		return
	}
	if visit != nil && visit.Ended() {
		visit.Release()
		h.endChannel(id)
		return
	}

	go func() {
		defer func() {
			if visit != nil {
				visit.Release()
			}
			h.remove(id)
			group.end()
		}()
		hdr := http.Header{}
		for _, p := range LocalHeaders(req.Headers, target) {
			if !strings.HasPrefix(strings.ToLower(p.Name), "sec-websocket-") {
				hdr.Add(p.Name, p.Value)
			}
		}
		var subprotos []string
		for _, offered := range req.Values("sec-websocket-protocol") {
			for part := range strings.SplitSeq(offered, ",") {
				if trimmed := strings.TrimSpace(part); trimmed != "" {
					subprotos = append(subprotos, trimmed)
					break
				}
			}
		}
		// Pin the underlying TCP connection to loopback 127.0.0.1:<target.Port> and build the
		// WebSocket URL via url.URL so request-derived path/query data cannot redirect the dial.
		localAddr := net.JoinHostPort("127.0.0.1", strconv.FormatUint(uint64(target.Port), 10))
		d := websocket.Dialer{
			HandshakeTimeout: localDialTimeout,
			Subprotocols:     subprotos,
			NetDialContext: func(dialCtx context.Context, _, _ string) (net.Conn, error) {
				var nd net.Dialer
				return nd.DialContext(dialCtx, "tcp", localAddr)
			},
		}
		rawPath, rawQuery, _ := strings.Cut(req.Path, "?")
		if !strings.HasPrefix(rawPath, "/") {
			rawPath = "/" + rawPath
		}
		localU := url.URL{
			Scheme:   "ws",
			Host:     net.JoinHostPort("localhost", strconv.FormatUint(uint64(target.Port), 10)),
			Path:     rawPath,
			RawQuery: rawQuery,
		}
		localConn, resp, err := d.DialContext(ctx, localU.String(), hdr)
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		if err != nil {
			if h.remove(id) {
				h.refuse(id, websocket.CloseInternalServerErr)
			}
			return
		}
		if !group.add(localConn) {
			return
		}
		chanConn, err := h.dialChannelSocket(ctx, id)
		if err != nil {
			if h.remove(id) {
				h.refuse(id, websocket.CloseInternalServerErr)
			}
			return
		}
		if !group.add(chanConn) {
			return
		}

		var wg sync.WaitGroup
		wg.Go(func() { pipeWS(localConn, chanConn) })
		pipeWS(chanConn, localConn)
		wg.Wait()
	}()
}

func pipeWS(from, to *websocket.Conn) {
	for {
		mt, data, err := from.ReadMessage()
		if err != nil {
			var ce *websocket.CloseError
			if errors.As(err, &ce) && ce.Code >= 1000 && ce.Code <= 4999 && ce.Code != 1005 && ce.Code != 1006 && ce.Code != 1015 {
				_ = to.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(ce.Code, ce.Text))
			} else {
				_ = to.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseInternalServerErr, ""))
			}
			_ = to.Close()
			return
		}
		if mt == websocket.TextMessage || mt == websocket.BinaryMessage {
			if err := to.WriteMessage(mt, data); err != nil {
				_ = from.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseInternalServerErr, ""))
				_ = from.Close()
				return
			}
		}
	}
}

var _ = strconv.Itoa
