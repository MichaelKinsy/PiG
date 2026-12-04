package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/MichaelKinsy/PiG/internal/jsonparse"
	"github.com/MichaelKinsy/PiG/internal/jsstring"
	"github.com/MichaelKinsy/PiG/internal/lazyregexp"
	"github.com/MichaelKinsy/PiG/internal/nodeurl"
	_ "github.com/MichaelKinsy/PiG/internal/tlsdistrust" // hardens http.DefaultClient, the default fetch (pig additive (D191))
)

// Ports packages/mcp/src/transports/streamable-http.ts.

const (
	maxErrorBodyBytes          = 8 * 1024
	errorMessageBodyChars      = 500
	defaultReconnectInitialMs  = 1_000
	defaultReconnectMaxDelayMs = 30_000
	defaultReconnectMaxRetries = 5
	sessionDeleteTimeout       = time.Second
)

// StreamableHTTPReconnectOptions control reconnection of dropped SSE streams
// (the GET stream, and response streams that carry event IDs). Zero fields
// select the defaults.
type StreamableHTTPReconnectOptions struct {
	// InitialDelayMs is the delay before the first reconnection attempt,
	// unless the server sent a `retry` field. Default: 1000.
	InitialDelayMs int
	// MaxDelayMs bounds the exponential backoff. Default: 30000.
	MaxDelayMs int
	// MaxRetries is the number of consecutive failed attempts before giving up
	// on a stream. Default: 5.
	MaxRetries int
}

// StreamableHTTPTransportOptions configure a [StreamableHTTPTransport].
type StreamableHTTPTransportOptions struct {
	URL     string
	Headers map[string]string
	Fetch   McpFetch
	// OpenGetStream opens the server-to-client GET stream after
	// initialization. Default: true.
	OpenGetStream   *bool
	MaxMessageBytes int
	AuthProvider    AuthProvider
	Reconnect       StreamableHTTPReconnectOptions
}

// McpHttpError is a failed HTTP exchange.
type McpHttpError struct {
	Status  int
	Message string
	Body    string
}

// NewMcpHttpError is `new McpHttpError(status, message, body)`.
func NewMcpHttpError(status int, message string, body string) *McpHttpError {
	e := &McpHttpError{Status: status, Message: message, Body: body}
	return e
}

func (e *McpHttpError) Error() string { return e.Message }

// Name is the `name` property, "McpHttpError".
func (e *McpHttpError) Name() string { return "McpHttpError" }

// Cause is the `cause` property. No upstream constructor sets one, so it is always nil.
func (e *McpHttpError) Cause() error { return nil }

// McpAuthRequiredError is a 401 response.
type McpAuthRequiredError struct {
	McpHttpError
	// WWWAuthenticate is the challenge header; HasWWWAuthenticate is false
	// when the response had none.
	WWWAuthenticate    string
	HasWWWAuthenticate bool
}

// NewMcpAuthRequiredError is `new McpAuthRequiredError(response, body)`.
func NewMcpAuthRequiredError(response *http.Response, body string) *McpAuthRequiredError {
	e := &McpAuthRequiredError{McpHttpError: *NewMcpHttpError(401, "MCP server requires authentication", body)}
	if values := response.Header.Values("Www-Authenticate"); len(values) > 0 {
		e.WWWAuthenticate, e.HasWWWAuthenticate = jsstring.FromLatin1(strings.Join(values, ", ")), true
	}
	return e
}

// Name is the `name` property, "McpAuthRequiredError".
func (e *McpAuthRequiredError) Name() string { return "McpAuthRequiredError" }

// Unwrap lets errors.As find the *McpHttpError.
func (e *McpAuthRequiredError) Unwrap() error { return &e.McpHttpError }

// McpSessionExpiredError is a 404 response for an established session.
type McpSessionExpiredError struct{ McpHttpError }

// NewMcpSessionExpiredError is `new McpSessionExpiredError(body)`.
func NewMcpSessionExpiredError(body string) *McpSessionExpiredError {
	e := &McpSessionExpiredError{*NewMcpHttpError(404, "MCP session expired", body)}
	return e
}

// Name is the `name` property, "McpSessionExpiredError".
func (e *McpSessionExpiredError) Name() string { return "McpSessionExpiredError" }

// Unwrap lets errors.As find the *McpHttpError.
func (e *McpSessionExpiredError) Unwrap() error { return &e.McpHttpError }

func responseContentType(response *http.Response) string {
	value := jsstring.FromLatin1(response.Header.Get("Content-Type"))
	before, _, _ := strings.Cut(value, ";")
	return strings.ToLower(jsstring.Trim(before))
}

// insufficientScope is /(?:^|[\s,])error="?insufficient_scope"?/i. A non-unicode JavaScript RegExp's i flag folds ASCII letters only, so the letters
// are spelled as classes: RE2's (?i) would also fold U+017F into s.
var insufficientScope = lazyregexp.New(`(?:^|[` + jsstring.SpaceClass + `,])[eE][rR][rR][oO][rR]="?[iI][nN][sS][uU][fF][fF][iI][cC][iI][eE][nN][tT]_[sS][cC][oO][pP][eE]"?`)

// needsAuthorization is true for a 401, or a 403 with an `insufficient_scope`
// bearer challenge (step-up authorization).
func needsAuthorization(response *http.Response) bool {
	if response.StatusCode == http.StatusUnauthorized {
		return true
	}
	if response.StatusCode != http.StatusForbidden {
		return false
	}
	return insufficientScope.MatchString(jsstring.FromLatin1(strings.Join(response.Header.Values("Www-Authenticate"), ", ")))
}

// isTransientStatus marks statuses worth retrying when a stream fails to (re)open.
func isTransientStatus(status int) bool {
	return status == 408 || status == 429 || status >= 500
}

func discardResponse(response *http.Response) {
	if response != nil && response.Body != nil {
		_ = response.Body.Close()
	}
}

// readBodyBytes is Pi's readBodyText (streamable-http.ts, 4a8b60bc3): it reads body to its end, or until it holds more than
// maxBytes, and closes it. A body over maxBytes is cancelled unread and reported as truncated, with only its first maxBytes
// bytes kept, less a trailing incomplete UTF-8 sequence (decoder.decode(subarray, {stream: true}) withholds it).
func readBodyBytes(body io.ReadCloser, maxBytes int) (data []byte, truncated bool, err error) {
	defer func() { _ = body.Close() }()
	data, err = io.ReadAll(io.LimitReader(body, int64(maxBytes)+1))
	if err != nil {
		return nil, false, err
	}
	if len(data) <= maxBytes {
		return data, false, nil
	}
	data = data[:maxBytes]
	for i := len(data) - 1; i >= 0 && i >= len(data)-3; i-- {
		if utf8.RuneStart(data[i]) {
			if !utf8.FullRune(data[i:]) {
				data = data[:i]
			}
			break
		}
	}
	return data, true, nil
}

func describeHTTPFailure(status int, body string) string {
	text := jsstring.Trim(body)
	snippet := text
	if jsstring.Length(text) > errorMessageBodyChars {
		snippet = jsstring.Slice(text, 0, errorMessageBodyChars-3) + "..."
	}
	if snippet != "" {
		snippet = ": " + snippet
	}
	return fmt.Sprintf("MCP HTTP request failed with status %d%s", status, snippet)
}

type streamCursor struct {
	lastEventID string
	hasEventID  bool
	retryMs     int
	hasRetry    bool
	// received is whether the stream delivered any event since it was (re)opened.
	received bool
}

// JSONRPCErrorIn extracts the JSON-RPC error from an HTTP error body, which servers on the stateless revision
// send with 4xx statuses (Pi streamable-http.ts:252-263).
func JSONRPCErrorIn(body string) *JSONRPCErrorObject {
	raw := []byte(body)
	fields, ok := objectFields(raw)
	if !ok {
		return nil
	}
	var version string
	if err := json.Unmarshal(fields["jsonrpc"], &version); err != nil || version != "2.0" {
		return nil
	}
	errFields, ok := objectFields(fields["error"])
	if !ok {
		return nil
	}
	var code float64
	if err := json.Unmarshal(errFields["code"], &code); err != nil || code != float64(int(code)) { //portlint:allow numbers JSON-RPC integer error code check
		return nil
	}
	var message string
	if !isJSONString(errFields["message"]) {
		return nil
	}
	if err := json.Unmarshal(errFields["message"], &message); err != nil {
		return nil
	}
	out := &JSONRPCErrorObject{
		Code:    int(code), //portlint:allow numbers JSON-RPC integer error code verified above
		Message: message,
	}
	if data, hasData := errFields["data"]; hasData {
		out.Data = data
	}
	return out
}

// StreamableHTTPTransport implements the MCP Streamable HTTP transport:
// JSON and SSE responses to POSTed messages, sessions, the server-to-client
// GET stream with reconnection, and resumption of dropped response streams
// with Last-Event-ID.
type StreamableHTTPTransport struct {
	TransportEvents
	URL *url.URL
	// requestURL is URL without its fragment; requests use it as fetch(url) does.
	requestURL *url.URL
	options    StreamableHTTPTransportOptions
	fetch      McpFetch

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	// requests counts the fetch calls in flight (see do): Close waits for them before it sends the session DELETE.
	requests sync.WaitGroup

	mu              sync.Mutex
	started         bool
	closed          bool
	sessionID       string
	protocolVersion string
	// MCP 2026-07-28: no session, Mcp-Method/Mcp-Name/Mcp-Param-* headers, non-resumable response streams,
	// and aborting a request cancels its HTTP request/response stream.
	stateless bool
	// lastToken is the access token of the latest request, which Close reuses instead of asking the auth provider.
	lastToken      string
	getStreamStart bool
	// getStreamWritten reports that the GET stream's first request was written (issued, for a fetch that cannot report
	// its writes) or failed; nil until the stream starts.
	getStreamWritten func()
}

// signalGetStreamWritten calls getStreamWritten once the GET stream has started.
func (t *StreamableHTTPTransport) signalGetStreamWritten() {
	t.mu.Lock()
	signal := t.getStreamWritten
	t.mu.Unlock()
	if signal != nil {
		signal()
	}
}

// NewStreamableHTTPTransport returns a transport for options.URL. It returns
// an error when the URL does not parse.
func NewStreamableHTTPTransport(options StreamableHTTPTransportOptions) (*StreamableHTTPTransport, error) {
	parsed, err := nodeurl.ParseURL(options.URL)
	if err != nil {
		return nil, fmt.Errorf("Invalid URL: %s", options.URL)
	}
	u, err := transportURL(parsed.Href())
	if err != nil {
		return nil, fmt.Errorf("Invalid URL: %s", options.URL)
	}
	requestURL, err := transportURL(parsed.WithoutHash().Href())
	if err != nil {
		return nil, fmt.Errorf("Invalid URL: %s", options.URL)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t := &StreamableHTTPTransport{URL: u, requestURL: requestURL, options: options, fetch: options.Fetch, ctx: ctx, cancel: cancel}
	if t.fetch == nil {
		t.fetch = http.DefaultClient
	}
	return t, nil
}

// Options returns the transport's options.
func (t *StreamableHTTPTransport) Options() StreamableHTTPTransportOptions { return t.options }

// SessionID is the session the server assigned, or "".
func (t *StreamableHTTPTransport) SessionID() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.sessionID
}

// Start marks the transport started. It opens no connection.
func (t *StreamableHTTPTransport) Start() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.started {
		return errors.New("MCP Streamable HTTP transport already started")
	}
	if t.closed {
		return NewMcpConnectionClosedError("")
	}
	t.started = true
	return nil
}

// SendsHeaders reports that StreamableHTTPTransport sends per-request HTTP headers (`Mcp-Param-*`).
func (t *StreamableHTTPTransport) SendsHeaders() bool { return true }

// SetProtocolVersion sets the MCP-Protocol-Version header for later requests.
func (t *StreamableHTTPTransport) SetProtocolVersion(version string) {
	t.mu.Lock()
	t.protocolVersion = version
	t.stateless = version == StatelessProtocolVersion
	if t.stateless {
		t.sessionID = ""
	}
	t.mu.Unlock()
}

func (t *StreamableHTTPTransport) isStateless() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.stateless
}

func (t *StreamableHTTPTransport) isOpen() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.started && !t.closed
}

func (t *StreamableHTTPTransport) isClosed() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.closed
}

// Send POSTs one message. A response to a request arrives as JSON, which is
// delivered before Send returns, or as an SSE stream, which a goroutine
// delivers. Once ctx ends the message is not dispatched (Pi
// streamable-http.ts:231-240, the send signal).
func (t *StreamableHTTPTransport) Send(ctx context.Context, message JSONRPCMessage) error {
	return t.SendWithHeaders(ctx, message, nil)
}

// SendWithHeaders POSTs one message with optional per-request HTTP headers (MCP 2026-07-28 `Mcp-Param-*`).
func (t *StreamableHTTPTransport) SendWithHeaders(ctx context.Context, message JSONRPCMessage, headers map[string]string) error {
	if !t.isOpen() {
		return NewMcpConnectionClosedError("")
	}
	stateless := t.isStateless()
	// On the stateless revision, aborting the request's response stream already cancelled it.
	if stateless && message.IsNotification() && message.Method == "notifications/cancelled" {
		return nil
	}
	statelessRequest := stateless && message.IsRequest()
	body, err := json.Marshal(message)
	if err != nil {
		return err
	}
	extra := map[string]string{
		"accept":       "application/json, text/event-stream",
		"content-type": "application/json",
	}
	if statelessRequest {
		maps.Copy(extra, headers)
		maps.Copy(extra, StandardRequestHeaders(message.Method, message.Params))
	}
	var abortCtx context.Context
	if statelessRequest && ctx != nil {
		abortCtx = ctx
	}
	response, err := t.authorizedFetchWithAbort(http.MethodPost, extra, body, ctx, abortCtx)
	if err != nil {
		return err
	}
	if statelessRequest && response.StatusCode >= 400 && response.StatusCode < 500 && response.StatusCode != http.StatusUnauthorized {
		data, _, _ := readBodyBytes(response.Body, maxErrorBodyBytes)
		errBody := jsstring.FromUTF8(bytes.TrimPrefix(data, []byte("\uFEFF")))
		if rpcErr := JSONRPCErrorIn(errBody); rpcErr != nil {
			t.EmitMessage(JSONRPCMessage{
				JSONRPC: "2.0",
				ID:      message.ID,
				Error:   rpcErr,
			})
			return nil
		}
		return NewMcpHttpError(response.StatusCode, describeHTTPFailure(response.StatusCode, errBody), errBody)
	}
	if err := t.checkResponse(response); err != nil {
		return err
	}
	t.captureSession(response)

	if !message.IsRequest() {
		// Notifications and responses are acknowledged with 202 and carry no reply; ignore any body.
		discardResponse(response)
		// The server-to-client stream may only open once the session is initialized.
		if message.IsNotification() && message.Method == "notifications/initialized" {
			t.startGetStream()
		}
		return nil
	}
	if response.StatusCode == http.StatusAccepted || response.StatusCode == http.StatusNoContent {
		discardResponse(response)
		return NewMcpHttpError(response.StatusCode, fmt.Sprintf("MCP server accepted request %s without a response", message.Method), "")
	}
	switch kind := responseContentType(response); kind {
	case "application/json":
		maxBytes := t.maxMessageBytes()
		data, truncated, err := readBodyBytes(response.Body, maxBytes)
		if err != nil {
			return err
		}
		if truncated {
			return fmt.Errorf("MCP JSON response exceeds %d bytes", maxBytes)
		}
		// Response.json() decodes the body as UTF-8 without its BOM, then
		// rejects invalid JSON with JSON.parse's SyntaxError.
		data = bytes.TrimPrefix(data, []byte("\uFEFF"))
		if err := jsonparse.Validate(data); err != nil {
			return err
		}
		var items []json.RawMessage
		if isJSONArray(data) {
			if err := deepFallback(json.Unmarshal(data, &items), data, &items, func(shallow []byte) error { return json.Unmarshal(shallow, &items) }); err != nil {
				return err
			}
		} else {
			items = []json.RawMessage{data}
		}
		for _, item := range items {
			parsed, err := ParseJSONRPCMessage(item)
			if err != nil {
				return err
			}
			t.EmitMessage(parsed)
		}
		return nil
	case "text/event-stream":
		t.wg.Go(func() {
			t.consumeResponseStream(response.Body, *message.ID, ctx)
		})
		return nil
	default:
		discardResponse(response)
		if kind == "" {
			kind = "missing"
		}
		return NewMcpHttpError(response.StatusCode, "Unsupported MCP response content type: "+kind, "")
	}
}

// Close aborts every in-flight request and stream, waits for the aborted requests to leave fetch, ends the session
// with a DELETE when the server assigned one, and waits for the transport's goroutines.
//
// The DELETE waits for the aborted requests because net/http can fail a request with the context error of an
// aborted one: a response without a body (a GET stream answered 405, a 202) is handed over after its connection went
// back to the idle pool, and a round trip that sees its context end in between closes that connection, which the
// DELETE may already have taken from the pool. Pi's close() (streamable-http.ts) sends the DELETE right after
// aborting, which is safe there: Node's fetch has no such cross-request failure.
func (t *StreamableHTTPTransport) Close() error {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil
	}
	t.closed = true
	started, sessionID := t.started, t.sessionID
	// Under the lock, so that a request that do finds the transport closed is one whose context has ended.
	t.cancel()
	t.mu.Unlock()
	t.requests.Wait()
	if started && sessionID != "" {
		// Best effort: the session expires on the server anyway. The auth provider may refresh tokens over the
		// network, so it is not asked here and closing never waits for a refresh (streamable-http.ts close, #10565).
		ctx, cancel := context.WithTimeout(context.Background(), sessionDeleteTimeout)
		t.mu.Lock()
		token := t.lastToken
		t.mu.Unlock()
		if request, err := t.newRequest(ctx, http.MethodDelete, nil); err == nil {
			request.Header = t.buildHeaders(nil, token)
			if response, err := t.fetch.Do(request); err == nil {
				discardResponse(response)
			}
		}
		cancel()
	}
	t.wg.Wait()
	t.EmitClose()
	return nil
}

// transportURL keeps the WHATWG serialization, including a "|" or a malformed percent escape that url.Parse rejects or re-escapes.
func transportURL(href string) (*url.URL, error) {
	if u, err := nodeurl.RequestURL(href); err == nil {
		return u, nil
	}
	return url.Parse(href)
}

// newRequest targets requestURL directly, because http.NewRequest would re-parse and re-escape its spelling.
func (t *StreamableHTTPTransport) newRequest(ctx context.Context, method string, body io.Reader) (*http.Request, error) {
	request, err := http.NewRequestWithContext(ctx, method, "", body)
	if err != nil {
		return nil, err
	}
	target := *t.requestURL
	request.URL, request.Host = &target, target.Host
	return request, nil
}

// authorizedFetch sends a request with auth headers. A 401 (or a 403 asking
// for more scope) is handed to the auth provider once, and the request is
// retried with whatever credentials it left behind.
//
// signal only stops dispatch: getting a token or the authorization recovery
// can take a while, and a request its sender gave up on in the meantime must
// not reach the server. It does not abort the shared recovery, which other
// requests may wait for (Pi streamable-http.ts:287-317).
func (t *StreamableHTTPTransport) authorizedFetch(method string, extra map[string]string, body []byte, signal context.Context) (*http.Response, error) {
	return t.authorizedFetchWithAbort(method, extra, body, signal, nil)
}

func (t *StreamableHTTPTransport) authorizedFetchWithAbort(method string, extra map[string]string, body []byte, signal context.Context, abortCtx context.Context) (*http.Response, error) {
	var handler UnauthorizedHandler
	if t.options.AuthProvider != nil {
		handler, _ = t.options.AuthProvider.(UnauthorizedHandler)
	}
	reqCtx := t.ctx
	var cancelReq context.CancelFunc
	if abortCtx != nil {
		reqCtx, cancelReq = context.WithCancel(t.ctx)
		stop := context.AfterFunc(abortCtx, cancelReq)
		defer stop()
		// Note: we do NOT defer cancelReq() here because an SSE response body stays open after authorizedFetch returns.
		// If the transport closes (t.ctx cancels) or abortCtx cancels, reqCtx cancels; on error paths we cancel explicitly.
	}
	cancelOnErr := func() {
		if cancelReq != nil {
			cancelReq()
		}
	}
	for attempt := 0; ; attempt++ {
		headers, token, err := t.headers(t.ctx, extra)
		if err != nil {
			cancelOnErr()
			return nil, err
		}
		if signal != nil && signal.Err() != nil {
			cancelOnErr()
			return nil, NewMcpAbortError("")
		}
		var reader io.Reader
		if body != nil {
			reader = bytes.NewReader(body)
		}
		request, err := t.newRequest(reqCtx, method, reader)
		if err != nil {
			return nil, err
		}
		if method == http.MethodGet {
			request = request.WithContext(httptrace.WithClientTrace(request.Context(), &httptrace.ClientTrace{
				WroteRequest: func(httptrace.WroteRequestInfo) { t.signalGetStreamWritten() },
			}))
		}
		request.Header = headers
		if _, reportsWrites := t.fetch.(*http.Client); method == http.MethodGet && !reportsWrites {
			// Another McpFetch may not report its writes: the stream's first request counts as sent once it is issued to
			// the fetch, with its token read.
			t.signalGetStreamWritten()
		}
		response, err := t.do(request)
		if err != nil {
			return nil, err
		}
		if attempt > 0 || handler == nil || !needsAuthorization(response) {
			return response, nil
		}
		err = handler.OnUnauthorized(t.ctx, UnauthorizedContext{Response: response, ServerURL: t.URL, Fetch: t.fetch, Token: token})
		discardResponse(response)
		if err != nil {
			return nil, err
		}
	}
}

// do sends a request through the fetch. Close waits for the calls started before it, so that a request Close aborted
// has left the fetch before the session DELETE enters it. A request that finds the transport closed carries an ended
// context (see Close) and fails before it reaches a connection, so it needs no wait.
func (t *StreamableHTTPTransport) do(request *http.Request) (*http.Response, error) {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return t.fetch.Do(request)
	}
	t.requests.Add(1)
	t.mu.Unlock()
	defer t.requests.Done()
	return t.fetch.Do(request)
}

func (t *StreamableHTTPTransport) headers(ctx context.Context, extra map[string]string) (http.Header, string, error) {
	var token string
	if t.options.AuthProvider != nil {
		var err error
		if token, err = t.options.AuthProvider.Token(ctx); err != nil {
			return nil, "", err
		}
	}
	t.mu.Lock()
	t.lastToken = token
	t.mu.Unlock()
	return t.buildHeaders(extra, token), token, nil
}

func (t *StreamableHTTPTransport) buildHeaders(extra map[string]string, token string) http.Header {
	headers := http.Header{}
	for name, value := range t.options.Headers {
		headers.Set(name, value)
	}
	for name, value := range extra {
		headers.Set(name, value)
	}
	t.mu.Lock()
	sessionID, version := t.sessionID, t.protocolVersion
	t.mu.Unlock()
	if sessionID != "" {
		headers.Set("Mcp-Session-Id", sessionID)
	}
	if version != "" {
		headers.Set("MCP-Protocol-Version", version)
	}
	if token != "" {
		headers.Set("Authorization", "Bearer "+token)
	}
	return headers
}

func (t *StreamableHTTPTransport) captureSession(response *http.Response) {
	if id := response.Header.Get("Mcp-Session-Id"); id != "" {
		t.mu.Lock()
		if !t.stateless {
			t.sessionID = id
		}
		t.mu.Unlock()
	}
}

func (t *StreamableHTTPTransport) checkResponse(response *http.Response) error {
	if response.StatusCode >= 200 && response.StatusCode < 300 {
		return nil
	}
	// TextDecoder decodes the kept bytes without a leading BOM; a failed read leaves an empty body.
	data, _, _ := readBodyBytes(response.Body, maxErrorBodyBytes)
	body := jsstring.FromUTF8(bytes.TrimPrefix(data, []byte("\uFEFF")))
	if response.StatusCode == http.StatusUnauthorized {
		return NewMcpAuthRequiredError(response, body)
	}
	t.mu.Lock()
	hasSession := t.sessionID != ""
	t.mu.Unlock()
	if response.StatusCode == http.StatusNotFound && hasSession {
		return NewMcpSessionExpiredError(body)
	}
	return NewMcpHttpError(response.StatusCode, describeHTTPFailure(response.StatusCode, body), body)
}

func (t *StreamableHTTPTransport) maxMessageBytes() int {
	if t.options.MaxMessageBytes > 0 {
		return t.options.MaxMessageBytes
	}
	return DefaultMaxMessageBytes
}

func (t *StreamableHTTPTransport) consumeSSE(stream io.Reader, cursor *streamCursor, onMessage func(JSONRPCMessage)) error {
	return ConsumeSSEStream(stream, ConsumeSSEOptions{
		MaxEventBytes: t.maxMessageBytes(),
		OnID: func(id string) {
			cursor.lastEventID, cursor.hasEventID = id, true
		},
		OnRetry: func(delayMs int) {
			cursor.retryMs, cursor.hasRetry = delayMs, true
		},
		OnEvent: func(event SSEEvent) {
			cursor.received = true
			// Events without data prime resumption; other event types are not JSON-RPC.
			if jsstring.Trim(event.Data) == "" || (event.Event != "" && event.Event != "message") {
				return
			}
			message, err := parseWireMessage([]byte(event.Data))
			if err != nil {
				t.EmitError(err)
				return
			}
			if onMessage != nil {
				onMessage(message)
			}
			t.EmitMessage(message)
		},
	})
}

// consumeResponseStream reads the SSE stream answering one request. When the
// stream ends or breaks before the response arrives and the server assigned
// event IDs, it resumes the stream with GET and Last-Event-ID, as the server
// may close response streams at will. Otherwise only this request fails.
func (t *StreamableHTTPTransport) consumeResponseStream(body io.ReadCloser, requestID JSONRPCID, signal context.Context) {
	cursor := &streamCursor{}
	answered := false
	onMessage := func(message JSONRPCMessage) {
		if message.IsResponse() && normalizeOwnRequestID(*message.ID) == requestID {
			answered = true
		}
	}
	stream := io.ReadCloser(body)
	var failure error
	for attempt := 0; ; {
		if stream != nil {
			failure = t.consumeSSE(stream, cursor, onMessage)
			_ = stream.Close()
			stream = nil
		}
		if answered || t.isClosed() || (signal != nil && signal.Err() != nil) {
			return
		}
		if failure != nil && !t.isRetryable(failure) {
			break
		}
		if t.isStateless() || !cursor.hasEventID || attempt >= t.maxRetries() {
			break
		}
		if cursor.received {
			attempt = 0
		}
		cursor.received = false
		delay := t.reconnectDelay(attempt, cursor)
		attempt++
		if !t.sleep(delay) {
			return
		}
		var err error
		stream, err = t.openSSEStream(cursor.lastEventID, cursor.hasEventID)
		if err != nil {
			failure = err
			if !t.isRetryable(err) {
				break
			}
			stream = nil
		}
	}
	if t.isClosed() {
		return
	}
	reason := "stream ended without a response"
	if failure != nil {
		reason = failure.Error()
	}
	t.EmitMessage(NewErrorResponse(requestID, JSONRPCErrorCodes.InternalError, "MCP response stream failed: "+reason, nil))
}

func (t *StreamableHTTPTransport) startGetStream() {
	if (t.options.OpenGetStream != nil && !*t.options.OpenGetStream) || t.isClosed() {
		return
	}
	t.mu.Lock()
	if t.getStreamStart || t.closed {
		t.mu.Unlock()
		return
	}
	t.getStreamStart = true
	t.wg.Add(1)
	written := make(chan struct{})
	var once sync.Once
	t.getStreamWritten = func() { once.Do(func() { close(written) }) }
	t.mu.Unlock()
	go func() {
		defer t.wg.Done()
		defer t.signalGetStreamWritten()
		t.runGetStream()
	}()
	// The upstream transport issues the GET request before send returns, so it reaches the server before the client's
	// next request and has read its token by then. A goroutine can start late: wait until the first attempt has written
	// its request, or failed. A fetch that cannot report its writes is waited for until the request is issued to it
	// (see authorizedFetch).
	select {
	case <-written:
	case <-t.ctx.Done():
	}
}

// runGetStream keeps the server-to-client stream open, reconnecting with
// backoff when it drops.
func (t *StreamableHTTPTransport) runGetStream() {
	cursor := &streamCursor{}
	for attempt := 0; !t.isClosed(); {
		stream, err := t.openSSEStream(cursor.lastEventID, cursor.hasEventID)
		t.signalGetStreamWritten()
		if err == nil {
			// The server does not offer a GET stream.
			if stream == nil {
				return
			}
			openedAt := time.Now()
			err = t.consumeSSE(stream, cursor, nil)
			_ = stream.Close()
			// A stream that stayed up for a while counts as healthy, even if it was idle.
			if err == nil && (cursor.received || time.Since(openedAt) > time.Duration(t.maxDelay())*time.Millisecond) {
				attempt = 0
			}
		}
		if err != nil {
			if t.isClosed() {
				return
			}
			if !t.isRetryable(err) {
				t.EmitError(err)
				return
			}
		}
		cursor.received = false
		if attempt >= t.maxRetries() {
			t.EmitError(errors.New("MCP server-to-client stream dropped and could not be reopened"))
			return
		}
		delay := t.reconnectDelay(attempt, cursor)
		attempt++
		if !t.sleep(delay) {
			return
		}
	}
}

// openSSEStream opens a GET SSE stream. It returns a nil stream when the
// server answers 405 (no GET stream).
func (t *StreamableHTTPTransport) openSSEStream(lastEventID string, hasLastEventID bool) (io.ReadCloser, error) {
	extra := map[string]string{"accept": "text/event-stream"}
	if hasLastEventID {
		extra["last-event-id"] = lastEventID
	}
	response, err := t.authorizedFetch(http.MethodGet, extra, nil, nil)
	if err != nil {
		return nil, err
	}
	if response.StatusCode == http.StatusMethodNotAllowed {
		discardResponse(response)
		return nil, nil
	}
	if err := t.checkResponse(response); err != nil {
		return nil, err
	}
	t.captureSession(response)
	kind := responseContentType(response)
	if kind != "text/event-stream" || response.Body == nil {
		discardResponse(response)
		if kind == "" {
			kind = "missing"
		}
		return nil, NewMcpHttpError(response.StatusCode, "Unsupported MCP GET response content type: "+kind, "")
	}
	return response.Body, nil
}

// isRetryable: network failures and transient statuses are retried; auth,
// session, and protocol errors are not.
func (t *StreamableHTTPTransport) isRetryable(err error) bool {
	if httpErr, ok := errors.AsType[*McpHttpError](err); ok {
		return isTransientStatus(httpErr.Status)
	}
	var tooLarge *sseTooLargeError
	var mcpErr *McpError
	if errors.As(err, &tooLarge) || errors.As(err, &mcpErr) || errors.Is(err, context.Canceled) {
		return false
	}
	var netErr net.Error
	var urlErr *url.Error
	return errors.As(err, &netErr) || errors.As(err, &urlErr) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF)
}

func (t *StreamableHTTPTransport) reconnectDelay(attempt int, cursor *streamCursor) time.Duration {
	if cursor.hasRetry {
		return time.Duration(cursor.retryMs) * time.Millisecond
	}
	initial := t.options.Reconnect.InitialDelayMs
	if initial == 0 {
		initial = defaultReconnectInitialMs
	}
	delay := float64(initial)
	for range attempt {
		delay *= 2
		if delay > float64(t.maxDelay()) {
			break
		}
	}
	return time.Duration(min(delay, float64(t.maxDelay()))) * time.Millisecond
}

func (t *StreamableHTTPTransport) maxDelay() int {
	if t.options.Reconnect.MaxDelayMs != 0 {
		return t.options.Reconnect.MaxDelayMs
	}
	return defaultReconnectMaxDelayMs
}

func (t *StreamableHTTPTransport) maxRetries() int {
	if t.options.Reconnect.MaxRetries != 0 {
		return t.options.Reconnect.MaxRetries
	}
	return defaultReconnectMaxRetries
}

// sleep reports false when the transport closed while waiting.
func (t *StreamableHTTPTransport) sleep(d time.Duration) bool {
	if t.ctx.Err() != nil {
		return false
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-t.ctx.Done():
		return false
	}
}
