package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/MichaelKinsy/PiG/internal/jsloop"
	"github.com/MichaelKinsy/PiG/internal/orderedjson"
)

// Ports packages/mcp/src/client.ts.

const (
	defaultRequestTimeoutMs          = 30_000
	maxListPages                     = 1_000
	discoverAfterInitializeTimeoutMs = 10_000 // upstream: packages/mcp/src/client.ts:DISCOVER_AFTER_INITIALIZE_TIMEOUT_MS
	maxInputRounds                   = 16     // upstream: packages/mcp/src/client.ts:MAX_INPUT_ROUNDS
)

// ClientState is the connection state of a [Client].
type ClientState string

// Connection states. A client moves idle, connecting, connected, closed and
// never back.
const (
	ClientStateIdle       ClientState = "idle"
	ClientStateConnecting ClientState = "connecting"
	ClientStateConnected  ClientState = "connected"
	ClientStateClosed     ClientState = "closed"
)

// NotificationListener receives the params of one notification method.
type NotificationListener func(params json.RawMessage)

// RequestHandler answers a request from the server. The context ends when the
// server cancels the request or the connection closes. A nil result is sent as
// an empty object.
type RequestHandler func(ctx context.Context, params json.RawMessage) (any, error)

// ClientOptions configure a [Client].
type ClientOptions struct {
	Implementation
	Capabilities    *ClientCapabilities
	ProtocolVersion string
	// Protocol selects protocol negotiation (`"auto"` default, or `"2026-07-28"` stateless only).
	Protocol McpProtocolMode
	// LogLevel requests server log notifications at this severity on the stateless revision.
	LogLevel LoggingLevel
	// RequestTimeoutMs is the default request timeout. Zero selects 30000;
	// a negative value disables the timeout. (Go mechanic: upstream tells
	// "unset" from an explicit 0 with undefined.)
	RequestTimeoutMs int
	// ConnectTimeoutMs overrides the timeout for `initialize` / `server/discover`. Zero uses RequestTimeoutMs.
	ConnectTimeoutMs int
	// Roots are the roots offered to servers. A non-nil slice, even an empty
	// one, answers roots/list and declares the roots capability.
	Roots []Root
	// RootsFunc computes the roots on each roots/list request. It takes
	// precedence over Roots.
	RootsFunc func(ctx context.Context) ([]Root, error)
}

// ExtensionResultHandler answers a stateless result whose `resultType` an MCP extension defines
// (for example `upload_required`) and returns the `requestState` to re-send with.
type ExtensionResultHandler func(ctx context.Context, result json.RawMessage) (requestState string, err error)

// RequestOptions are per-request options. Cancellation comes from the context
// passed to the request.
type RequestOptions struct {
	// TimeoutMs overrides the client's timeout. Zero uses the client's;
	// a negative value disables the timeout.
	TimeoutMs  int
	OnProgress func(ProgressNotification)
	// OnExtensionResult handles custom stateless `resultType` values (Pi 57310f8ce8).
	OnExtensionResult ExtensionResultHandler
	// OnIssued runs once the client gave the request its id, in id order, so a caller that orders its requests can hand
	// the next one on. It does not run when the request fails before it has an id.
	OnIssued func()
}

// Subscription is an open `subscriptions/listen` stream on the stateless revision (MCP 2026-07-28).
type Subscription struct {
	Notifications SubscriptionFilter
	closed        <-chan error
	closeFn       func()
}

// Wait blocks until the subscription ends. It returns nil when the server ended it or Close was called,
// and an error when the connection or stream failed.
func (s *Subscription) Wait() error {
	return <-s.closed
}

// Closed returns a channel that receives once (nil or error) and closes when the subscription ends.
func (s *Subscription) Closed() <-chan error {
	return s.closed
}

// Close aborts the subscription stream.
func (s *Subscription) Close() {
	if s.closeFn != nil {
		s.closeFn()
	}
}

// McpInitializeRejectedError reports that `initialize` was rejected by the server and a subsequent
// `server/discover` on the same connection failed too (Pi client.ts:McpInitializeRejectedError).
type McpInitializeRejectedError struct {
	Message       string
	Rejection     error
	DiscoverError error
}

func (e *McpInitializeRejectedError) Error() string { return e.Message }
func (e *McpInitializeRejectedError) Name() string  { return "McpInitializeRejectedError" }
func (e *McpInitializeRejectedError) Unwrap() error { return e.Rejection }

type statelessInitializeError struct{ msg string }

func (e statelessInitializeError) Error() string { return e.msg }

type subscriptionHandle struct {
	ackOnce sync.Once
	ackCh   chan SubscriptionFilter
	endFn   func()
}

type pendingResult struct {
	value json.RawMessage
	err   error
}

type pendingRequest struct {
	done      chan pendingResult
	timeoutMs int
	stopTimer func() bool
	timerGen  int
	stopAbort func() bool
	// cancelSend ends the context the request's Send was given, once the request settles, so the transport does not
	// dispatch (or retry) it afterwards (Pi client.ts:67-68 sendController, aborted in removePending at :582).
	cancelSend    context.CancelFunc
	cancellable   bool
	onProgress    func(ProgressNotification)
	progressToken string
	hasProgress   bool
}

type listenerEntry[F any] struct {
	id int
	fn F
}

// Client is an MCP client over a [Transport]. It is safe for concurrent use.
type Client struct {
	options ClientOptions

	afterFunc func(d time.Duration, f func()) (stop func() bool)

	mu               sync.Mutex
	state            ClientState
	transport        Transport
	nextRequestID    int
	placed           jsloop.Lane // the requests' places on the wire: a request is written after the one with the previous id
	serverInfo       *Implementation
	serverCaps       *ServerCapabilities
	instructions     *string
	protocolVersion  string
	stateless        bool
	meta             StatelessRequestMeta
	toolHeaders      map[string][]ToolHeaderBinding
	subscriptions    map[string]*subscriptionHandle
	pending          map[string]*pendingRequest
	progressRequests map[string]string
	incoming         map[string]context.CancelCauseFunc
	requestHandlers  map[string]listenerEntry[RequestHandler]
	notifications    map[string][]listenerEntry[NotificationListener]
	errorListeners   []listenerEntry[ErrorListener]
	closeListeners   []listenerEntry[CloseListener]
	nextListenerID   int
	disposers        []func()
	wg               sync.WaitGroup
}

// NewClient returns an idle client.
func NewClient(options ClientOptions) *Client {
	c := &Client{
		options:          options,
		state:            ClientStateIdle,
		nextRequestID:    1,
		toolHeaders:      map[string][]ToolHeaderBinding{},
		subscriptions:    map[string]*subscriptionHandle{},
		pending:          map[string]*pendingRequest{},
		progressRequests: map[string]string{},
		incoming:         map[string]context.CancelCauseFunc{},
		requestHandlers:  map[string]listenerEntry[RequestHandler]{},
		notifications:    map[string][]listenerEntry[NotificationListener]{},
		afterFunc: func(d time.Duration, f func()) func() bool {
			return time.AfterFunc(d, f).Stop
		},
	}
	caps := ClientCapabilities{}
	if options.Capabilities != nil {
		caps = *options.Capabilities
	}
	if (options.Roots != nil || options.RootsFunc != nil) && caps.Roots == nil {
		caps.Roots = &ListChangedCapability{}
	}
	c.meta = StatelessRequestMeta{
		ProtocolVersion:    StatelessProtocolVersion,
		ClientInfo:         options.Implementation,
		ClientCapabilities: caps,
		LogLevel:           options.LogLevel,
	}
	c.requestHandlers["ping"] = listenerEntry[RequestHandler]{fn: func(context.Context, json.RawMessage) (any, error) { return map[string]any{}, nil }}
	if options.RootsFunc != nil || options.Roots != nil {
		roots, rootsFunc := options.Roots, options.RootsFunc
		c.requestHandlers["roots/list"] = listenerEntry[RequestHandler]{fn: func(ctx context.Context, _ json.RawMessage) (any, error) {
			list := roots
			if rootsFunc != nil {
				var err error
				if list, err = rootsFunc(ctx); err != nil {
					return nil, err
				}
			}
			return map[string]any{"roots": append([]Root{}, list...)}, nil
		}}
	}
	return c
}

// Options returns the options the client was created with.
func (c *Client) Options() ClientOptions { return c.options }

// ConnectionState is the current state.
func (c *Client) ConnectionState() ClientState {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state
}

// ServerInfo is the server's implementation, after connect.
func (c *Client) ServerInfo() *Implementation {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.serverInfo
}

// ServerCapabilities are the server's capabilities, after connect.
func (c *Client) ServerCapabilities() *ServerCapabilities {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.serverCaps
}

// Instructions are the server's instructions, or nil.
func (c *Client) Instructions() *string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.instructions
}

// ProtocolVersion is the negotiated protocol version, or "".
func (c *Client) ProtocolVersion() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.protocolVersion
}

func invalidError(message string) *McpError {
	return NewMcpError(JSONRPCErrorCodes.InvalidRequest, message, nil)
}

func objectFields(raw json.RawMessage) (map[string]json.RawMessage, bool) {
	if !isJSONObject(raw) {
		return nil, false
	}
	var fields map[string]json.RawMessage
	if deepFallback(json.Unmarshal(raw, &fields), raw, &fields, func(shallow []byte) error { return json.Unmarshal(shallow, &fields) }) != nil {
		return nil, false
	}
	return fields, true
}

func isJSONString(raw json.RawMessage) bool {
	var s string
	return raw != nil && json.Unmarshal(raw, &s) == nil && len(raw) > 0 && raw[0] == '"'
}

func validateInitializeResult(raw json.RawMessage) (*InitializeResult, error) {
	fail := invalidError("Invalid MCP initialize result")
	fields, ok := objectFields(raw)
	if !ok || !isJSONString(fields["protocolVersion"]) || !isJSONObject(fields["capabilities"]) {
		return nil, fail
	}
	info, ok := objectFields(fields["serverInfo"])
	if !ok || !isJSONString(info["name"]) || !isJSONString(info["version"]) {
		return nil, fail
	}
	if instructions, present := fields["instructions"]; present && !isJSONString(instructions) {
		return nil, fail
	}
	var result InitializeResult
	if err := deepFallback(json.Unmarshal(raw, &result), raw, &result, func(shallow []byte) error { return json.Unmarshal(shallow, &result) }); err != nil {
		return nil, fail
	}
	return &result, nil
}

type listPage struct {
	items      []map[string]json.RawMessage
	raws       []json.RawMessage
	nextCursor string
	hasNext    bool
}

// validateListPage checks one page of a paginated list: the items under key,
// each checked by isItem.
func validateListPage(method, key string, value json.RawMessage, isItem func(map[string]json.RawMessage) bool) (*listPage, error) {
	fields, ok := objectFields(value)
	if !ok || !isJSONArray(fields[key]) {
		return nil, invalidError("Invalid MCP " + method + " result")
	}
	var raws []json.RawMessage
	if err := deepFallback(json.Unmarshal(fields[key], &raws), fields[key], &raws, func(shallow []byte) error { return json.Unmarshal(shallow, &raws) }); err != nil {
		return nil, invalidError("Invalid MCP " + method + " result")
	}
	page := &listPage{raws: raws}
	for _, raw := range raws {
		item, ok := objectFields(raw)
		if !ok || !isItem(item) {
			return nil, invalidError("Invalid entry in MCP " + method + " result")
		}
		page.items = append(page.items, item)
	}
	// Some servers end pagination with `null` or `""` instead of omitting the cursor.
	if cursor, present := fields["nextCursor"]; present && string(cursor) != "null" {
		if !isJSONString(cursor) {
			return nil, invalidError("Invalid MCP " + method + " cursor")
		}
		_ = json.Unmarshal(cursor, &page.nextCursor)
		page.hasNext = page.nextCursor != ""
	}
	return page, nil
}

func isTool(tool map[string]json.RawMessage) bool {
	return isJSONString(tool["name"]) && isJSONObject(tool["inputSchema"])
}

// isResource: `name` is required by the spec, but some servers omit it; the URI stands in.
func isResource(resource map[string]json.RawMessage) bool {
	name, present := resource["name"]
	return isJSONString(resource["uri"]) && (!present || isJSONString(name))
}

func isResourceTemplate(template map[string]json.RawMessage) bool {
	name, present := template["name"]
	return isJSONString(template["uriTemplate"]) && (!present || isJSONString(name))
}

func decodeItem[T any](raw json.RawMessage, method string) (T, error) {
	var out T
	decode := func(data []byte) error { return json.Unmarshal(data, &out) }
	if err := deepFallback(decode(raw), raw, &out, decode); err != nil {
		return out, invalidError("Invalid entry in MCP " + method + " result")
	}
	return out, nil
}

func validateReadResourceResult(raw json.RawMessage) (*ReadResourceResult, error) {
	fields, ok := objectFields(raw)
	if !ok || !isJSONArray(fields["contents"]) {
		return nil, invalidError("Invalid MCP resources/read result")
	}
	var contents []json.RawMessage
	if err := deepFallback(json.Unmarshal(fields["contents"], &contents), fields["contents"], &contents, func(shallow []byte) error { return json.Unmarshal(shallow, &contents) }); err != nil {
		return nil, invalidError("Invalid MCP resources/read result")
	}
	for _, item := range contents {
		object, ok := objectFields(item)
		if !ok || !isJSONString(object["uri"]) || (!isJSONString(object["text"]) && !isJSONString(object["blob"])) {
			return nil, invalidError("Invalid contents in MCP resources/read result")
		}
	}
	var result ReadResourceResult
	if err := deepFallback(json.Unmarshal(raw, &result), raw, &result, func(shallow []byte) error { return json.Unmarshal(shallow, &result) }); err != nil {
		return nil, invalidError("Invalid contents in MCP resources/read result")
	}
	for i := range result.Contents {
		result.Contents[i].Raw = contents[i]
	}
	return &result, nil
}

// validateCallToolResult: `content` is required by the spec, but servers that
// only return `structuredContent` omit it (the SDK defaults it too).
// `structuredContent` may be any JSON value, as MCP 2026-07-28 allows.
func validateCallToolResult(raw json.RawMessage) (*CallToolResult, error) {
	fail := NewMcpError(JSONRPCErrorCodes.InvalidRequest, "Invalid MCP tools/call result", nil)
	fields, ok := objectFields(raw)
	if !ok {
		return nil, fail
	}
	if content, present := fields["content"]; present && !isJSONArray(content) {
		return nil, fail
	}
	var result CallToolResult
	if err := deepFallback(json.Unmarshal(raw, &result), raw, &result, func(shallow []byte) error { return json.Unmarshal(shallow, &result) }); err != nil {
		return nil, fail
	}
	result.Raw = raw
	if result.Content == nil {
		result.Content = []ContentBlock{}
		if obj, err := orderedjson.Parse(raw); err == nil {
			obj.Set("content", json.RawMessage("[]"))
			if withContent, err := obj.MarshalJSON(); err == nil {
				result.Raw = withContent
			}
		}
	}
	return &result, nil
}

// Connect starts the transport, initializes the connection, and returns the
// server's initialize result. On failure the client is closed. The context
// bounds the wait for the server's answer; per the spec, initialize is not
// cancelled on the server.
func (c *Client) Connect(ctx context.Context, transport Transport) (*InitializeResult, error) {
	c.mu.Lock()
	if c.state != ClientStateIdle {
		state := c.state
		c.mu.Unlock()
		return nil, fmt.Errorf("Cannot connect MCP client in %s state", state)
	}
	c.state = ClientStateConnecting
	c.transport = transport
	c.disposers = []func(){
		transport.OnMessage(c.handleMessage),
		// Transport errors are reported only. Pending requests fail when the transport closes.
		transport.OnError(c.emitError),
		transport.OnClose(c.handleTransportClose),
	}
	c.mu.Unlock()

	if err := transport.Start(); err != nil {
		_ = c.Close()
		return nil, err
	}
	var (
		result *InitializeResult
		err    error
	)
	if c.options.Protocol == McpProtocolModeStateless {
		result, err = c.discover(ctx, transport, c.connectTimeoutMs())
	} else {
		result, err = c.initializeOrDiscover(ctx, transport)
	}
	if err != nil {
		_ = c.Close()
		return nil, err
	}
	c.mu.Lock()
	if c.state == ClientStateConnecting {
		c.state = ClientStateConnected
	}
	c.mu.Unlock()
	return result, nil
}

func (c *Client) requestTimeoutMs() int {
	if c.options.RequestTimeoutMs != 0 {
		return c.options.RequestTimeoutMs
	}
	return defaultRequestTimeoutMs
}

func (c *Client) connectTimeoutMs() int {
	if c.options.ConnectTimeoutMs != 0 {
		return c.options.ConnectTimeoutMs
	}
	return c.requestTimeoutMs()
}

func initializeRejection(err error) string {
	var code *int
	var mcpErr *McpError
	var httpErr *McpHttpError
	switch {
	case errors.As(err, &mcpErr):
		c := mcpErr.Code
		code = &c
	case errors.As(err, &httpErr) && httpErr.Status == http.StatusBadRequest:
		if rpcErr := JSONRPCErrorIn(httpErr.Body); rpcErr != nil {
			c := rpcErr.Code
			code = &c
		} else {
			return "unknown"
		}
	default:
		return ""
	}
	if code != nil && slices.Contains(StatelessErrorCodes, *code) {
		return "stateless"
	}
	return "unknown"
}

func isConnectionLost(err error) bool {
	if _, ok := errors.AsType[*McpConnectionClosedError](err); ok {
		return true
	}
	return errors.Is(err, syscall.EPIPE)
}

func (c *Client) initializeOrDiscover(ctx context.Context, transport Transport) (*InitializeResult, error) {
	result, err := c.initialize(ctx, transport)
	if err == nil {
		return result, nil
	}
	rejection := ""
	if _, ok := errors.AsType[statelessInitializeError](err); ok {
		rejection = "stateless"
	} else {
		rejection = initializeRejection(err)
	}
	if rejection == "" {
		return nil, err
	}
	timeoutMs := c.connectTimeoutMs()
	if rejection != "stateless" && (timeoutMs <= 0 || timeoutMs > discoverAfterInitializeTimeoutMs) {
		timeoutMs = discoverAfterInitializeTimeoutMs
	}
	discovered, discoverErr := c.discover(ctx, transport, timeoutMs)
	if discoverErr == nil {
		return discovered, nil
	}
	var discoverMcpErr *McpError
	answered := errors.As(discoverErr, &discoverMcpErr)
	if rejection == "stateless" && !answered && !isConnectionLost(discoverErr) {
		return nil, discoverErr
	}
	msg := err.Error()
	if rejection == "stateless" && answered {
		msg = discoverErr.Error()
	}
	return nil, &McpInitializeRejectedError{
		Message:       msg,
		Rejection:     err,
		DiscoverError: discoverErr,
	}
}

func (c *Client) initialize(ctx context.Context, transport Transport) (*InitializeResult, error) {
	version := c.options.ProtocolVersion
	if version == "" {
		version = LatestProtocolVersion
	}
	raw, err := c.requestInternalWithSend(ctx, "initialize", InitializeParams{
		ProtocolVersion: version,
		Capabilities:    c.meta.ClientCapabilities,
		ClientInfo:      c.meta.ClientInfo,
	}, RequestOptions{TimeoutMs: c.connectTimeoutMs()}, true, nil, nil)
	if err != nil {
		return nil, err
	}
	result, err := validateInitializeResult(raw)
	if err != nil {
		return nil, err
	}
	if result.ProtocolVersion == StatelessProtocolVersion {
		return nil, statelessInitializeError{msg: "MCP server answered initialize with the stateless protocol revision"}
	}
	if !slices.Contains(SupportedProtocolVersions, SupportedProtocolVersion(result.ProtocolVersion)) {
		return nil, fmt.Errorf("MCP server selected unsupported protocol version %s", result.ProtocolVersion)
	}
	c.mu.Lock()
	c.protocolVersion = result.ProtocolVersion
	c.serverInfo = &result.ServerInfo
	c.serverCaps = &result.Capabilities
	c.instructions = result.Instructions
	c.mu.Unlock()
	if setter, ok := transport.(ProtocolVersionSetter); ok {
		setter.SetProtocolVersion(result.ProtocolVersion)
	}
	if err := c.notifyInternal("notifications/initialized", nil, true); err != nil {
		return nil, err
	}
	return result, nil
}

func (c *Client) discover(ctx context.Context, transport Transport, timeoutMs int) (*InitializeResult, error) {
	c.mu.Lock()
	c.stateless = true
	c.mu.Unlock()
	if setter, ok := transport.(ProtocolVersionSetter); ok {
		setter.SetProtocolVersion(StatelessProtocolVersion)
	}
	raw, err := c.requestInternalWithSend(ctx, "server/discover", nil, RequestOptions{TimeoutMs: timeoutMs}, true, nil, nil)
	if err != nil {
		return nil, err
	}
	result, serverInfo, err := ValidateDiscoverResult(raw)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(result.SupportedVersions, StatelessProtocolVersion) {
		return nil, fmt.Errorf("MCP server supports none of this client's protocol versions: %s", strings.Join(result.SupportedVersions, ","))
	}
	c.mu.Lock()
	c.protocolVersion = StatelessProtocolVersion
	c.serverInfo = serverInfo
	c.serverCaps = &result.Capabilities
	c.instructions = result.Instructions
	c.mu.Unlock()
	info := Implementation{}
	if serverInfo != nil {
		info = *serverInfo
	}
	return &InitializeResult{
		ProtocolVersion: StatelessProtocolVersion,
		Capabilities:    result.Capabilities,
		ServerInfo:      info,
		Instructions:    result.Instructions,
	}, nil
}

// Request sends a request and waits for its result. It fails with
// [McpAbortError] when ctx ends first and with [McpTimeoutError] when the
// timeout passes without a response or progress notification.
func (c *Client) Request(ctx context.Context, method string, params any, options RequestOptions) (json.RawMessage, error) {
	return c.requestConnected(ctx, method, params, options, nil)
}

// Notify sends a notification.
func (c *Client) Notify(method string, params any) error {
	return c.notifyInternal(method, params, false)
}

// SetRequestHandler installs the handler for a server request method. The
// returned function removes it unless a later handler replaced it.
func (c *Client) SetRequestHandler(method string, handler RequestHandler) (dispose func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nextListenerID++
	id := c.nextListenerID
	c.requestHandlers[method] = listenerEntry[RequestHandler]{id, handler}
	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if current, ok := c.requestHandlers[method]; ok && current.id == id {
			delete(c.requestHandlers, method)
		}
	}
}

func addListener[F any](c *Client, list *[]listenerEntry[F], fn F) func() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nextListenerID++
	id := c.nextListenerID
	*list = append(*list, listenerEntry[F]{id, fn})
	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		*list = slices.DeleteFunc(*list, func(e listenerEntry[F]) bool { return e.id == id })
	}
}

// OnNotification registers a listener for one notification method.
func (c *Client) OnNotification(method string, listener NotificationListener) (dispose func()) {
	c.mu.Lock()
	c.nextListenerID++
	id := c.nextListenerID
	c.notifications[method] = append(c.notifications[method], listenerEntry[NotificationListener]{id, listener})
	c.mu.Unlock()
	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		remaining := slices.DeleteFunc(c.notifications[method], func(e listenerEntry[NotificationListener]) bool { return e.id == id })
		if len(remaining) == 0 {
			delete(c.notifications, method)
		} else {
			c.notifications[method] = remaining
		}
	}
}

// OnError registers a listener for errors that do not fail a request.
func (c *Client) OnError(listener ErrorListener) (dispose func()) {
	return addListener(c, &c.errorListeners, listener)
}

// OnClose registers a listener called once when the connection closes,
// whether the transport dropped or Close was called.
func (c *Client) OnClose(listener CloseListener) (dispose func()) {
	return addListener(c, &c.closeListeners, listener)
}

// Ping sends a ping request, or `server/discover` on the stateless revision which has no `ping`.
func (c *Client) Ping(ctx context.Context, options RequestOptions) error {
	c.mu.Lock()
	stateless := c.stateless
	c.mu.Unlock()
	method := "ping"
	if stateless {
		method = "server/discover"
	}
	_, err := c.Request(ctx, method, nil, options)
	return err
}

// ListTools returns every tool, following nextCursor through all pages.
func (c *Client) ListTools(ctx context.Context, options RequestOptions) ([]Tool, error) {
	pages, err := c.listAll(ctx, "tools/list", "tools", isTool, options)
	if err != nil {
		return nil, err
	}
	tools := make([]Tool, 0, len(pages))
	for _, raw := range pages {
		tool, err := decodeItem[Tool](raw, "tools/list")
		if err != nil {
			return nil, err
		}
		tools = append(tools, tool)
	}
	c.mu.Lock()
	stateless := c.stateless
	transport := c.transport
	c.mu.Unlock()
	hs, isHeaderSender := transport.(HeaderSender)
	if !stateless || !isHeaderSender || !hs.SendsHeaders() {
		return tools, nil
	}
	kept := make([]Tool, 0, len(tools))
	headers := make(map[string][]ToolHeaderBinding)
	for _, tool := range tools {
		bindings := ToolHeaderBindings(tool.InputSchema)
		if !bindings.Valid {
			c.emitError(fmt.Errorf(`Excluded MCP tool "%s": %s`, tool.Name, bindings.Reason))
			continue
		}
		if len(bindings.Bindings) > 0 {
			headers[tool.Name] = bindings.Bindings
		}
		kept = append(kept, tool)
	}
	c.mu.Lock()
	c.toolHeaders = headers
	c.mu.Unlock()
	return kept, nil
}

// withDefaultName is `{ ...item, name: item.name ?? fallback }`: the entry as sent, with `name` appended when absent.
func withDefaultName(raw json.RawMessage, item map[string]json.RawMessage, fallback string) json.RawMessage {
	if _, present := item["name"]; present {
		return raw
	}
	obj, err := orderedjson.Parse(raw)
	if err != nil {
		return raw
	}
	_ = obj.SetValue("name", fallback)
	withName, err := obj.MarshalJSON()
	if err != nil {
		return raw
	}
	return withName
}

func toResource(raw json.RawMessage, item map[string]json.RawMessage) (Resource, error) {
	resource, err := decodeItem[Resource](raw, "resources/list")
	if err != nil {
		return resource, err
	}
	resource.Raw = withDefaultName(raw, item, resource.URI)
	if _, present := item["name"]; !present {
		resource.Name = resource.URI
	}
	return resource, nil
}

func toResourceTemplate(raw json.RawMessage, item map[string]json.RawMessage) (ResourceTemplate, error) {
	template, err := decodeItem[ResourceTemplate](raw, "resources/templates/list")
	if err != nil {
		return template, err
	}
	template.Raw = withDefaultName(raw, item, template.URITemplate)
	if _, present := item["name"]; !present {
		template.Name = template.URITemplate
	}
	return template, nil
}

// ListResources returns every resource, following nextCursor through all pages.
func (c *Client) ListResources(ctx context.Context, options RequestOptions) ([]Resource, error) {
	raws, err := c.listAll(ctx, "resources/list", "resources", isResource, options)
	if err != nil {
		return nil, err
	}
	resources := make([]Resource, 0, len(raws))
	for _, raw := range raws {
		item, _ := objectFields(raw)
		resource, err := toResource(raw, item)
		if err != nil {
			return nil, err
		}
		resources = append(resources, resource)
	}
	return resources, nil
}

// ListResourcesPage returns one page of resources, starting at cursor.
func (c *Client) ListResourcesPage(ctx context.Context, cursor *string, options RequestOptions) (*ListResourcesResult, error) {
	page, err := c.listPage(ctx, "resources/list", "resources", isResource, cursor, options)
	if err != nil {
		return nil, err
	}
	result := &ListResourcesResult{Resources: make([]Resource, 0, len(page.raws)), NextCursor: page.nextCursor, HasNextCursor: page.hasNext}
	for i, raw := range page.raws {
		resource, err := toResource(raw, page.items[i])
		if err != nil {
			return nil, err
		}
		result.Resources = append(result.Resources, resource)
	}
	return result, nil
}

// ListResourceTemplates returns every resource template, following
// nextCursor through all pages.
func (c *Client) ListResourceTemplates(ctx context.Context, options RequestOptions) ([]ResourceTemplate, error) {
	raws, err := c.listAll(ctx, "resources/templates/list", "resourceTemplates", isResourceTemplate, options)
	if err != nil {
		return nil, err
	}
	templates := make([]ResourceTemplate, 0, len(raws))
	for _, raw := range raws {
		item, _ := objectFields(raw)
		template, err := toResourceTemplate(raw, item)
		if err != nil {
			return nil, err
		}
		templates = append(templates, template)
	}
	return templates, nil
}

// ListResourceTemplatesPage returns one page of resource templates.
func (c *Client) ListResourceTemplatesPage(ctx context.Context, cursor *string, options RequestOptions) (*ListResourceTemplatesResult, error) {
	page, err := c.listPage(ctx, "resources/templates/list", "resourceTemplates", isResourceTemplate, cursor, options)
	if err != nil {
		return nil, err
	}
	result := &ListResourceTemplatesResult{ResourceTemplates: make([]ResourceTemplate, 0, len(page.raws)), NextCursor: page.nextCursor, HasNextCursor: page.hasNext}
	for i, raw := range page.raws {
		template, err := toResourceTemplate(raw, page.items[i])
		if err != nil {
			return nil, err
		}
		result.ResourceTemplates = append(result.ResourceTemplates, template)
	}
	return result, nil
}

// ReadResource reads a resource.
func (c *Client) ReadResource(ctx context.Context, uri string, options RequestOptions) (*ReadResourceResult, error) {
	raw, err := c.Request(ctx, "resources/read", map[string]any{"uri": uri}, options)
	if err != nil {
		return nil, err
	}
	return validateReadResourceResult(raw)
}

func (c *Client) listPage(ctx context.Context, method, key string, isItem func(map[string]json.RawMessage) bool, cursor *string, options RequestOptions) (*listPage, error) {
	var params any
	if cursor != nil {
		params = map[string]any{"cursor": *cursor}
	}
	raw, err := c.Request(ctx, method, params, options)
	if err != nil {
		return nil, err
	}
	return validateListPage(method, key, raw, isItem)
}

// listAll returns every raw item of a paginated list method.
func (c *Client) listAll(ctx context.Context, method, key string, isItem func(map[string]json.RawMessage) bool, options RequestOptions) ([]json.RawMessage, error) {
	var items []json.RawMessage
	cursors := map[string]bool{}
	var cursor *string
	for range maxListPages {
		page, err := c.listPage(ctx, method, key, isItem, cursor, options)
		if err != nil {
			return nil, err
		}
		items = append(items, page.raws...)
		if !page.hasNext {
			return items, nil
		}
		if cursors[page.nextCursor] {
			return nil, fmt.Errorf("MCP %s returned duplicate cursor: %s", method, page.nextCursor)
		}
		cursors[page.nextCursor] = true
		next := page.nextCursor
		cursor = &next
	}
	return nil, fmt.Errorf("MCP %s exceeded %d pages", method, maxListPages)
}

// CallTool calls a tool. A nil args omits the arguments member; args may be a
// map, a struct, or json.RawMessage.
func (c *Client) CallTool(ctx context.Context, name string, args any, options RequestOptions) (*CallToolResult, error) {
	params := orderedjson.New()
	_ = params.SetValue("name", name)
	if args != nil {
		if raw, ok := args.(json.RawMessage); ok && raw == nil {
			args = nil
		}
	}
	if args != nil {
		if err := params.SetValue("arguments", args); err != nil {
			return nil, err
		}
	}
	call := func() (*CallToolResult, error) {
		c.mu.Lock()
		bindings := c.toolHeaders[name]
		c.mu.Unlock()
		var headers map[string]string
		if len(bindings) > 0 {
			headers = ToolParamHeaders(bindings, args)
		}
		raw, err := c.requestConnected(ctx, "tools/call", params, options, headers)
		if err != nil {
			return nil, err
		}
		return validateCallToolResult(raw)
	}
	res, err := call()
	if err == nil {
		return res, nil
	}
	c.mu.Lock()
	stateless := c.stateless
	c.mu.Unlock()
	var mcpErr *McpError
	if !stateless || !errors.As(err, &mcpErr) || mcpErr.Code != HeaderMismatchErrorCode {
		return nil, err
	}
	if _, listErr := c.ListTools(ctx, RequestOptions{}); listErr != nil {
		return nil, listErr
	}
	return call()
}

// Listen opens a `subscriptions/listen` stream on the stateless revision, resolving once the server
// acknowledges it via `notifications/subscriptions/acknowledged` (Pi client.ts:listen).
func (c *Client) Listen(ctx context.Context, filter SubscriptionFilter) (*Subscription, error) {
	c.mu.Lock()
	stateless := c.stateless
	c.mu.Unlock()
	if !stateless {
		return nil, errors.New("subscriptions/listen needs a server on the stateless revision")
	}
	if ctx == nil {
		ctx = context.Background() //portlint:allow ctxmapping nil-context fallback when caller omits context
	}
	subCtx, cancel := context.WithCancel(ctx)
	ackCh := make(chan SubscriptionFilter, 1)
	closedCh := make(chan error, 1)
	var endedByServer atomic.Bool
	var reqKey string
	var reqKeyMu sync.Mutex

	//portlint:allow golifetime subscription stream ends when server finishes, client closes, or Subscription.Close is called
	go func() {
		_, err := c.requestInternalWithSend(
			subCtx,
			"subscriptions/listen",
			map[string]any{"notifications": filter},
			RequestOptions{TimeoutMs: -1},
			false,
			nil,
			func(id JSONRPCID) {
				key := id.key()
				reqKeyMu.Lock()
				reqKey = key
				reqKeyMu.Unlock()
				c.mu.Lock()
				c.subscriptions[key] = &subscriptionHandle{
					ackCh: ackCh,
					endFn: func() {
						endedByServer.Store(true)
						c.cancelPending(key, NewMcpConnectionClosedError("MCP subscription ended"), false, "")
					},
				}
				c.mu.Unlock()
			},
		)
		reqKeyMu.Lock()
		key := reqKey
		reqKeyMu.Unlock()
		if key != "" {
			c.mu.Lock()
			delete(c.subscriptions, key)
			c.mu.Unlock()
		}
		if err != nil && !endedByServer.Load() && subCtx.Err() == nil {
			closedCh <- err
		} else {
			closedCh <- nil
		}
		close(closedCh)
	}()

	select {
	case notif := <-ackCh:
		return &Subscription{
			Notifications: notif,
			closed:        closedCh,
			closeFn:       cancel,
		}, nil
	case err := <-closedCh:
		cancel()
		if err != nil {
			return nil, err
		}
		return nil, errors.New("MCP subscription ended before the server acknowledged it")
	}
}

// Close rejects in-flight requests, closes the transport, and waits for the
// goroutines the client started for server requests.
func (c *Client) Close() error {
	c.mu.Lock()
	transport := c.transport
	c.transport = nil
	disposers := c.disposers
	c.disposers = nil
	c.mu.Unlock()
	for _, dispose := range disposers {
		dispose()
	}
	c.markClosed(NewMcpConnectionClosedError(""))
	var err error
	if transport != nil {
		err = transport.Close()
	}
	c.wg.Wait()
	return err
}

func abortReason(ctx context.Context) string {
	cause := context.Cause(ctx)
	switch {
	case cause == nil:
		return "Aborted"
	case errors.Is(cause, context.Canceled):
		return "AbortError: This operation was aborted"
	case errors.Is(cause, context.DeadlineExceeded):
		return "TimeoutError: The operation was aborted due to timeout"
	}
	return cause.Error()
}

func isInputMethod(method string) bool {
	return method == "tools/call" || method == "resources/read" || method == "prompts/get"
}

func mergeStatelessInput(base any, extra map[string]any) (any, error) {
	if len(extra) == 0 {
		return base, nil
	}
	obj := orderedjson.New()
	if base != nil {
		var raw json.RawMessage
		switch p := base.(type) {
		case json.RawMessage:
			raw = p
		case *orderedjson.Object:
			var err error
			raw, err = p.MarshalJSON()
			if err != nil {
				return nil, err
			}
		default:
			var err error
			raw, err = json.Marshal(base)
			if err != nil {
				return nil, err
			}
		}
		if len(raw) > 0 {
			if parsed, err := orderedjson.Parse(raw); err == nil {
				obj = parsed
			}
		}
	}
	keys := make([]string, 0, len(extra))
	for k := range extra {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if err := obj.SetValue(k, extra[k]); err != nil {
			return nil, err
		}
	}
	return obj, nil
}

func (c *Client) requestConnected(ctx context.Context, method string, params any, options RequestOptions, headers map[string]string) (json.RawMessage, error) {
	c.mu.Lock()
	stateless := c.stateless
	c.mu.Unlock()
	if !stateless {
		return c.requestInternalWithSend(ctx, method, params, options, false, headers, nil)
	}
	var input map[string]any
	for round := 0; ; round++ {
		merged, err := mergeStatelessInput(params, input)
		if err != nil {
			return nil, err
		}
		raw, err := c.requestInternalWithSend(ctx, method, merged, options, false, headers, nil)
		if err != nil {
			return nil, err
		}
		res, err := ReadStatelessResult(method, raw)
		if err != nil {
			return nil, err
		}
		if res.Kind == StatelessResultComplete {
			return res.Result, nil
		}
		if round+1 >= maxInputRounds {
			return nil, fmt.Errorf("MCP %s still asks for input after %d rounds", method, maxInputRounds)
		}
		input, err = c.answerStatelessResult(ctx, method, res, options)
		if err != nil {
			return nil, err
		}
	}
}

func (c *Client) answerStatelessResult(ctx context.Context, method string, res StatelessResult, options RequestOptions) (map[string]any, error) {
	if ctx == nil {
		ctx = context.Background() //portlint:allow ctxmapping nil-context fallback when caller omits context
	}
	if res.Kind == StatelessResultExtension {
		if options.OnExtensionResult == nil {
			return nil, invalidError(fmt.Sprintf("Unsupported MCP %s result type: %s", method, res.ResultType))
		}
		reqState, err := options.OnExtensionResult(ctx, res.Result)
		if err != nil {
			return nil, err
		}
		return map[string]any{"requestState": reqState}, nil
	}
	if !isInputMethod(method) {
		return nil, fmt.Errorf("MCP %s result asks for input, which it may not", method)
	}
	responses, err := c.answerInputRequests(ctx, res.InputRequests)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"inputResponses": responses}
	if res.RequestState != nil {
		out["requestState"] = *res.RequestState
	}
	return out, nil
}

func (c *Client) answerInputRequests(ctx context.Context, requests map[string]InputRequest) (map[string]any, error) {
	responses := make(map[string]any, len(requests))
	keys := make([]string, 0, len(requests))
	for k := range requests {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, key := range keys {
		req := requests[key]
		c.mu.Lock()
		entry, ok := c.requestHandlers[req.Method]
		c.mu.Unlock()
		if !ok || entry.fn == nil {
			return nil, fmt.Errorf("MCP server asked for input this client does not provide: %s", req.Method)
		}
		val, err := entry.fn(ctx, req.Params)
		if err != nil {
			return nil, err
		}
		if val == nil {
			val = map[string]any{}
		}
		responses[key] = val
	}
	return responses, nil
}

func (c *Client) requestInternalWithSend(ctx context.Context, method string, params any, options RequestOptions, allowConnecting bool, headers map[string]string, onID func(JSONRPCID)) (json.RawMessage, error) {
	if ctx == nil {
		ctx = context.Background() //portlint:allow ctxmapping nil-context fallback when caller omits context
	}
	c.mu.Lock()
	transport, err := c.requireTransportLocked(allowConnecting)
	if err != nil {
		c.mu.Unlock()
		return nil, err
	}
	if ctx.Err() != nil {
		c.mu.Unlock()
		return nil, NewMcpAbortError("")
	}
	id := c.nextRequestID
	c.nextRequestID++
	// A request is written after the one with the previous id (see OrderedSender), as Pi's transport.send calls run in
	// request order.
	slot := c.placed.Reserve()
	c.mu.Unlock()
	place := slot.Release
	sending := false
	defer func() {
		if !sending {
			place()
		}
	}()
	if options.OnIssued != nil {
		options.OnIssued()
	}

	requestID := NumberID(float64(id))
	key := requestID.key()
	if onID != nil {
		onID(requestID)
	}
	c.mu.Lock()
	stateless := c.stateless
	meta := c.meta
	c.mu.Unlock()
	rawParams, err := requestParamsWithStateless(params, options.OnProgress != nil, requestID, stateless, meta)
	if err != nil {
		return nil, err
	}
	message := NewRequest(requestID, method, rawParams)

	timeoutMs := options.TimeoutMs
	if timeoutMs == 0 {
		timeoutMs = c.options.RequestTimeoutMs
	}
	if timeoutMs == 0 {
		timeoutMs = defaultRequestTimeoutMs
	}
	//portlint:allow ctxmapping client.ts:431 sendController: new AbortController() is independent of options.signal; the caller's abort reaches it only through onAbort -> cancelPending -> removePending's sendController.abort() (context.AfterFunc below)
	sendSignal, cancelSend := context.WithCancel(context.Background())
	entry := &pendingRequest{
		done:        make(chan pendingResult, 1),
		timeoutMs:   timeoutMs,
		cancellable: method != "initialize",
		onProgress:  options.OnProgress,
		cancelSend:  cancelSend,
	}
	if options.OnProgress != nil {
		entry.hasProgress = true
		entry.progressToken = key
	}

	c.mu.Lock()
	if _, err := c.requireTransportLocked(allowConnecting); err != nil {
		c.mu.Unlock()
		cancelSend()
		return nil, err
	}
	c.pending[key] = entry
	if entry.hasProgress {
		c.progressRequests[entry.progressToken] = key
	}
	c.armTimeoutLocked(key, entry)
	// The spec forbids cancelling `initialize`. The callback needs c.mu, so it
	// cannot run before the request is registered.
	entry.stopAbort = context.AfterFunc(ctx, func() {
		c.cancelPending(key, NewMcpAbortError(""), method != "initialize", abortReason(ctx))
	})
	c.wg.Add(1)
	c.mu.Unlock()

	sending = true
	go func() {
		defer c.wg.Done()
		defer place()
		slot.Wait()
		var err error
		if ordered, ok := transport.(OrderedSender); ok {
			err = ordered.SendOrdered(sendSignal, message, place)
		} else {
			place()
			if hs, ok := transport.(HeaderSender); ok && len(headers) > 0 {
				err = hs.SendWithHeaders(sendSignal, message, headers)
			} else {
				err = transport.Send(sendSignal, message)
			}
		}
		if err != nil {
			c.cancelPending(key, err, false, "")
		}
	}()

	result := <-entry.done
	return result.value, result.err
}

func requestParamsWithStateless(params any, withProgress bool, id JSONRPCID, stateless bool, statelessMeta StatelessRequestMeta) (json.RawMessage, error) {
	if !stateless {
		return requestParams(params, withProgress, id)
	}
	var raw json.RawMessage
	switch p := params.(type) {
	case nil:
	case json.RawMessage:
		raw = p
	case *orderedjson.Object:
		data, err := p.MarshalJSON()
		if err != nil {
			return nil, err
		}
		raw = data
	default:
		data, err := json.Marshal(params)
		if err != nil {
			return nil, err
		}
		raw = data
	}
	obj := orderedjson.New()
	if raw != nil {
		if parsed, err := orderedjson.Parse(raw); err == nil {
			obj = parsed
		}
	}
	meta := orderedjson.New()
	if existing, ok := obj.Get("_meta"); ok {
		if parsed, err := orderedjson.Parse(existing); err == nil {
			meta = parsed
		}
	}
	_ = meta.SetValue("io.modelcontextprotocol/protocolVersion", statelessMeta.ProtocolVersion)
	_ = meta.SetValue("io.modelcontextprotocol/clientInfo", statelessMeta.ClientInfo)
	_ = meta.SetValue("io.modelcontextprotocol/clientCapabilities", statelessMeta.ClientCapabilities)
	if statelessMeta.LogLevel != "" {
		_ = meta.SetValue("io.modelcontextprotocol/logLevel", string(statelessMeta.LogLevel))
	}
	if withProgress {
		_ = meta.SetValue("progressToken", id)
	}
	metaRaw, err := meta.MarshalJSON()
	if err != nil {
		return nil, err
	}
	obj.Set("_meta", metaRaw)
	return obj.MarshalJSON()
}

func requestParams(params any, withProgress bool, id JSONRPCID) (json.RawMessage, error) {
	var raw json.RawMessage
	switch p := params.(type) {
	case nil:
	case json.RawMessage:
		raw = p
	case *orderedjson.Object:
		data, err := p.MarshalJSON()
		if err != nil {
			return nil, err
		}
		raw = data
	default:
		data, err := json.Marshal(params)
		if err != nil {
			return nil, err
		}
		raw = data
	}
	if !withProgress {
		return raw, nil
	}
	obj := orderedjson.New()
	if raw != nil {
		if parsed, err := orderedjson.Parse(raw); err == nil {
			obj = parsed
		}
	}
	meta := orderedjson.New()
	if existing, ok := obj.Get("_meta"); ok {
		if parsed, err := orderedjson.Parse(existing); err == nil {
			meta = parsed
		}
	}
	if err := meta.SetValue("progressToken", id); err != nil {
		return nil, err
	}
	metaRaw, _ := meta.MarshalJSON()
	obj.Set("_meta", metaRaw)
	return obj.MarshalJSON()
}

func (c *Client) notifyInternal(method string, params any, allowConnecting bool) error {
	c.mu.Lock()
	transport, err := c.requireTransportLocked(allowConnecting)
	c.mu.Unlock()
	if err != nil {
		return err
	}
	raw, err := requestParams(params, false, JSONRPCID{})
	if err != nil {
		return err
	}
	//portlint:allow ctxbackground Pi's notify sends without a signal (client.ts:451)
	return transport.Send(context.Background(), NewNotification(method, raw)) // Pi's notify sends without a signal (client.ts:451)
}

func (c *Client) requireTransportLocked(allowConnecting bool) (Transport, error) {
	if c.transport != nil && (c.state == ClientStateConnected || (allowConnecting && c.state == ClientStateConnecting)) {
		return c.transport, nil
	}
	return nil, NewMcpConnectionClosedError(fmt.Sprintf("MCP client is %s", c.state))
}

func (c *Client) handleMessage(message JSONRPCMessage) {
	switch {
	case message.IsResponse():
		response, _ := message.AsResponse()
		c.handleResponse(response)
	case message.IsRequest():
		c.startRequest(message)
	case IsJSONRPCNotification(message):
		c.handleNotification(message.Method, message.Params)
	default:
		c.emitError(NewMcpError(JSONRPCErrorCodes.InvalidRequest, "Received invalid JSON-RPC message", nil))
	}
}

func (c *Client) handleResponse(message JSONRPCResponse) {
	rawID := message.ResponseID()
	id := normalizeOwnRequestID(rawID)
	key := id.key()
	c.mu.Lock()
	entry := c.pending[key]
	if entry == nil {
		c.mu.Unlock()
		c.emitError(fmt.Errorf("Received response for unknown MCP request %s", rawID.String()))
		return
	}
	c.removePendingLocked(key, entry)
	c.mu.Unlock()
	switch response := message.(type) {
	case JSONRPCErrorResponse:
		entry.done <- pendingResult{err: NewMcpError(response.Error.Code, response.Error.Message, response.Error.Data)}
	case JSONRPCSuccessResponse:
		entry.done <- pendingResult{value: response.Result}
	}
}

// startRequest serves a server request on a goroutine the client owns and
// drains in Close. The request's context is registered before the next
// message is handled, so a following notifications/cancelled finds it.
func (c *Client) startRequest(message JSONRPCMessage) {
	c.mu.Lock()
	transport := c.transport
	if transport == nil {
		c.mu.Unlock()
		return
	}
	handler := c.requestHandlers[message.Method].fn
	key := message.ID.key()
	var ctx context.Context
	if handler != nil {
		var cancel context.CancelCauseFunc
		ctx, cancel = context.WithCancelCause(context.Background())
		c.incoming[key] = cancel
	}
	c.wg.Add(1)
	c.mu.Unlock()
	go func() {
		defer c.wg.Done()
		c.serveRequest(ctx, transport, handler, key, message)
	}()
}

func (c *Client) serveRequest(ctx context.Context, transport Transport, handler RequestHandler, key string, message JSONRPCMessage) {
	if handler == nil {
		//portlint:allow ctxmapping a method-not-found reply sends without a signal, as Pi's does
		if err := transport.Send(context.Background(), NewErrorResponse(*message.ID, JSONRPCErrorCodes.MethodNotFound, "Method not found: "+message.Method, nil)); err != nil {
			c.emitError(err)
		}
		return
	}
	defer func() {
		c.mu.Lock()
		if cancel := c.incoming[key]; cancel != nil {
			cancel(nil)
			delete(c.incoming, key)
		}
		c.mu.Unlock()
	}()
	result, err := runHandler(ctx, handler, message.Params)
	var response JSONRPCMessage
	if err != nil {
		if mcpErr, ok := errors.AsType[*McpError](err); ok {
			response = NewErrorResponse(*message.ID, mcpErr.Code, mcpErr.Message, mcpErr.Data)
		} else {
			response = NewErrorResponse(*message.ID, JSONRPCErrorCodes.InternalError, err.Error(), nil)
		}
	} else {
		if result == nil {
			result = map[string]any{}
		}
		raw, marshalErr := json.Marshal(result)
		if marshalErr != nil {
			response = NewErrorResponse(*message.ID, JSONRPCErrorCodes.InternalError, marshalErr.Error(), nil)
		} else {
			response = NewResult(*message.ID, raw)
		}
	}
	if err := transport.Send(context.WithoutCancel(ctx), response); err != nil { // Pi answers without a send signal (client.ts:510-517)
		c.emitError(err)
	}
}

func runHandler(ctx context.Context, handler RequestHandler, params json.RawMessage) (result any, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%v", r)
		}
	}()
	return handler(ctx, params)
}

func (c *Client) handleNotification(method string, params json.RawMessage) {
	switch method {
	case "notifications/progress":
		c.handleProgress(params)
	case "notifications/cancelled":
		c.handleCancelled(params)
	case "notifications/subscriptions/acknowledged":
		if subID, ok := subscriptionIDOf(params); ok {
			key := normalizeOwnRequestID(subID).key()
			c.mu.Lock()
			sub := c.subscriptions[key]
			c.mu.Unlock()
			if sub != nil {
				filter := ReadSubscriptionFilter(params)
				sub.ackOnce.Do(func() {
					sub.ackCh <- filter
				})
			}
		}
	}
	c.mu.Lock()
	listeners := append([]listenerEntry[NotificationListener](nil), c.notifications[method]...)
	c.mu.Unlock()
	for _, l := range listeners {
		if err := callListener(func() { l.fn(params) }); err != nil {
			c.emitError(err)
		}
	}
}

func callListener(f func()) (err error) {
	defer func() {
		if r := recover(); r != nil {
			if e, ok := r.(error); ok {
				err = e
			} else {
				err = fmt.Errorf("%v", r)
			}
		}
	}()
	f()
	return nil
}

func (c *Client) handleProgress(params json.RawMessage) {
	fields, ok := objectFields(params)
	if !ok {
		return
	}
	var token JSONRPCID
	var progress float64
	if token.UnmarshalJSON(fields["progressToken"]) != nil || json.Unmarshal(fields["progress"], &progress) != nil || !isNumber(fields["progress"]) {
		return
	}
	c.mu.Lock()
	requestKey, ok := c.progressRequests[normalizeOwnRequestID(token).key()]
	entry := c.pending[requestKey]
	if !ok || entry == nil {
		c.mu.Unlock()
		return
	}
	c.armTimeoutLocked(requestKey, entry)
	onProgress := entry.onProgress
	c.mu.Unlock()
	if onProgress == nil {
		return
	}
	var notification ProgressNotification
	if deepFallback(json.Unmarshal(params, &notification), params, &notification, func(shallow []byte) error { return json.Unmarshal(shallow, &notification) }) != nil {
		notification = ProgressNotification{ProgressToken: token, Progress: progress}
	}
	if err := callListener(func() { onProgress(notification) }); err != nil {
		c.emitError(err)
	}
}

// isNumber is `typeof value === "number"` for a decoded JSON value: a string and null are not numbers, though Go decodes null into a float64.
func isNumber(raw json.RawMessage) bool {
	var f float64
	return len(raw) > 0 && raw[0] != '"' && !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) && json.Unmarshal(raw, &f) == nil && !math.IsNaN(f)
}

func (c *Client) handleCancelled(params json.RawMessage) {
	fields, ok := objectFields(params)
	if !ok {
		return
	}
	var id JSONRPCID
	if id.UnmarshalJSON(fields["requestId"]) != nil {
		return
	}
	var reason string
	if raw, present := fields["reason"]; present {
		if isJSONString(raw) {
			_ = json.Unmarshal(raw, &reason)
		} else {
			reason = string(raw)
		}
	}
	c.mu.Lock()
	cancel := c.incoming[id.key()]
	sub := c.subscriptions[normalizeOwnRequestID(id).key()]
	c.mu.Unlock()
	if cancel != nil {
		cancel(errors.New(reason))
	}
	if sub != nil && sub.endFn != nil {
		sub.endFn()
	}
}

// armTimeoutLocked (re)starts the request's timer. Progress notifications
// renew it.
func (c *Client) armTimeoutLocked(key string, entry *pendingRequest) {
	if entry.stopTimer != nil {
		entry.stopTimer()
		entry.stopTimer = nil
	}
	entry.timerGen++
	if entry.timeoutMs <= 0 {
		return
	}
	timeoutMs, gen := entry.timeoutMs, entry.timerGen
	entry.stopTimer = c.afterFunc(time.Duration(timeoutMs)*time.Millisecond, func() {
		c.mu.Lock()
		current := c.pending[key]
		renewed := entry.timerGen != gen
		c.mu.Unlock()
		if current != entry || renewed {
			return
		}
		c.cancelPending(key, NewMcpTimeoutError(timeoutMs), entry.cancellable, "Request timed out")
	})
}

func (c *Client) cancelPending(key string, err error, notifyServer bool, reason string) {
	c.mu.Lock()
	entry := c.pending[key]
	if entry == nil {
		c.mu.Unlock()
		return
	}
	c.removePendingLocked(key, entry)
	transport := c.transport
	notify := notifyServer && transport != nil
	if notify {
		c.wg.Add(1)
	}
	c.mu.Unlock()
	entry.done <- pendingResult{err: err}
	if notify {
		raw, _ := json.Marshal(CancelledNotification{RequestID: requestIDFromKey(key), Reason: reason})
		go func() {
			defer c.wg.Done()
			//portlint:allow ctxbackground the cancel notification must outlive the cancelled request's context
			if sendErr := transport.Send(context.Background(), NewNotification("notifications/cancelled", raw)); sendErr != nil {
				c.emitError(sendErr)
			}
		}()
	}
}

func requestIDFromKey(key string) JSONRPCID {
	if len(key) > 2 && key[0] == 'n' {
		n, _ := strconv.ParseFloat(key[2:], 64)
		return NumberID(n)
	}
	return StringID(key[2:])
}

func (c *Client) removePendingLocked(key string, entry *pendingRequest) {
	delete(c.pending, key)
	if entry.stopTimer != nil {
		entry.stopTimer()
	}
	if entry.hasProgress {
		delete(c.progressRequests, entry.progressToken)
	}
	if entry.stopAbort != nil {
		entry.stopAbort()
	}
	entry.cancelSend()
}

func (c *Client) handleTransportClose() {
	c.markClosed(NewMcpConnectionClosedError(""))
}

// markClosed is idempotent: it rejects in-flight requests, aborts server
// requests being served, flips the state, and notifies the close listeners
// once.
func (c *Client) markClosed(err error) {
	c.mu.Lock()
	wasClosed := c.state == ClientStateClosed
	c.state = ClientStateClosed
	entries := c.pending
	c.pending = map[string]*pendingRequest{}
	c.progressRequests = map[string]string{}
	for _, entry := range entries {
		if entry.stopTimer != nil {
			entry.stopTimer()
		}
		if entry.stopAbort != nil {
			entry.stopAbort()
		}
		entry.cancelSend()
	}
	incoming := c.incoming
	c.incoming = map[string]context.CancelCauseFunc{}
	var listeners []listenerEntry[CloseListener]
	if !wasClosed {
		listeners = append(listeners, c.closeListeners...)
	}
	c.mu.Unlock()
	for _, entry := range entries {
		entry.done <- pendingResult{err: err}
	}
	for _, cancel := range incoming {
		cancel(err)
	}
	for _, l := range listeners {
		if listenerErr := callListener(l.fn); listenerErr != nil {
			c.emitError(listenerErr)
		}
	}
}

func (c *Client) emitError(err error) {
	c.mu.Lock()
	listeners := append([]listenerEntry[ErrorListener](nil), c.errorListeners...)
	c.mu.Unlock()
	for _, l := range listeners {
		l.fn(err)
	}
}
