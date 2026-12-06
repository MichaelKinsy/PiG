package mcpext

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/internal/coding/pigversion"
	"github.com/MichaelKinsy/PiG/internal/configvalue"
	"github.com/MichaelKinsy/PiG/internal/jsstring"
	"github.com/MichaelKinsy/PiG/internal/nodeurl"
	"github.com/MichaelKinsy/PiG/mcp"
	"github.com/MichaelKinsy/PiG/mcp/oauth"
)

// Ports packages/coding-agent/src/extensions/mcp/runtime.ts.
//
// The part of the MCP integration that talks to servers: connections,
// transports, and OAuth sign-in.

const (
	// upstream: packages/coding-agent/src/extensions/mcp/runtime.ts:DEFAULT_TIMEOUT_SECONDS
	defaultTimeoutSeconds = 60
	stderrTailChars       = 2_000
)

// connectRetryDelays are the delays between attempts to connect to an HTTP
// server that failed with a transient error.
// upstream: packages/coding-agent/src/extensions/mcp/runtime.ts:CONNECT_RETRY_DELAYS_MS
var connectRetryDelays = []time.Duration{250 * time.Millisecond, 1_000 * time.Millisecond}

// listenRetryDelays are the delays before reopening a stateless subscriptions/listen stream.
// upstream: packages/coding-agent/src/extensions/mcp/runtime.ts:LISTEN_RETRY_DELAYS_MS
var listenRetryDelays = []time.Duration{1 * time.Second, 5 * time.Second, 30 * time.Second}

// restartConnectTimeoutMs bounds server/discover of a stdio server restarted after rejecting initialize.
// upstream: packages/coding-agent/src/extensions/mcp/runtime.ts:RESTART_CONNECT_TIMEOUT_MS
const restartConnectTimeoutMs = 10_000

// stderrTailOf is `stderr.trim().slice(-STDERR_TAIL_CHARS)`: the last stderrTailChars UTF-16 units of the trimmed text.
func stderrTailOf(stderr string) string {
	return jsstring.SliceTail(strings.TrimFunc(stderr, isJSWhitespace), stderrTailChars)
}

// ServerState is the state of one [Connection]. `disconnected` means the
// connection dropped (for example the stdio server exited); the next call
// reconnects.
type ServerState string

// Connection states.
const (
	StateConnecting   ServerState = "connecting"
	StateConnected    ServerState = "connected"
	StateDisconnected ServerState = "disconnected"
	StateNeedsAuth    ServerState = "needs-auth"
	StateFailed       ServerState = "failed"
	StateClosed       ServerState = "closed"
)

// TransportFactory creates the transport of a server.
type TransportFactory func(entry McpServerEntry, cwd string, authProvider mcp.AuthProvider) (mcp.Transport, error)

// signInRequiredMessage names the command that signs in: `/login <provider>` for a server with `auth.provider`, else `/mcp`.
func signInRequiredMessage(entry McpServerEntry) string {
	command := "/mcp"
	if entry.Config.IsHTTP() && entry.Config.Auth != nil && entry.Config.Auth.Provider != "" {
		command = "/login " + entry.Config.Auth.Provider
	}
	return fmt.Sprintf(`MCP server "%s" requires sign-in. Run %s to sign in.`, entry.Name, command)
}

// isTransientError: network failures and overloaded or restarting servers,
// which are worth another attempt.
func isTransientError(err error) bool {
	if httpErr, ok := errors.AsType[*mcp.McpHttpError](err); ok {
		return httpErr.Status == 408 || httpErr.Status == 429 || (httpErr.Status >= 500 && httpErr.Status != 501)
	}
	var urlErr *url.Error
	var netErr net.Error
	return errors.As(err, &urlErr) || errors.As(err, &netErr) || errors.Is(err, io.ErrUnexpectedEOF)
}

// usesOAuth: HTTP servers authenticate with OAuth unless the config supplies
// an `Authorization` header or `auth`.
func usesOAuth(entry McpServerEntry) bool {
	if !entry.Config.IsHTTP() || entry.Config.Auth != nil {
		return false
	}
	for _, name := range entry.Config.Headers.Keys() {
		if strings.EqualFold(name, "authorization") {
			return false
		}
	}
	return true
}

// expandHome: `~` and `~/…` (also `~\…` on Windows) name the home directory,
// like in a shell.
func expandHome(value string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return value
	}
	if value == "~" {
		return home
	}
	if strings.HasPrefix(value, "~/") || (runtime.GOOS == "windows" && strings.HasPrefix(value, `~\`)) {
		return filepath.Join(home, value[2:])
	}
	return value
}

// resolveHeadersOrThrow resolves every header value like an API key, failing
// with the header's name in the message.
func resolveHeaders(headers *extension.OrderedStrings, description string) (map[string]string, error) {
	if headers == nil || len(headers.Keys()) == 0 {
		return nil, nil
	}
	resolved := map[string]string{}
	for _, key := range headers.Keys() {
		value, _ := headers.Get(key)
		out, err := configvalue.ResolveOrError(value, fmt.Sprintf(`%s header "%s"`, description, key), nil)
		if err != nil {
			return nil, err
		}
		resolved[key] = out
	}
	return resolved, nil
}

// CreateDefaultTransport builds the stdio or streamable HTTP transport a
// server's config asks for.
func CreateDefaultTransport(entry McpServerEntry, cwd string, authProvider mcp.AuthProvider) (mcp.Transport, error) {
	config, name := entry.Config, entry.Name
	if config.IsHTTP() {
		// pig divergence (D156): the transport connects to the expanded URL (Pi #10654).
		headers, err := resolveHeaders(config.Headers, fmt.Sprintf(`MCP server "%s"`, name))
		if err != nil {
			return nil, err
		}
		return mcp.NewStreamableHTTPTransport(mcp.StreamableHTTPTransportOptions{URL: extension.ExpandMcpURL(config.URL), Headers: headers, Fetch: nodeFetch(), AuthProvider: authProvider})
	}
	env := map[string]string{}
	for _, key := range config.Env.Keys() {
		value, _ := config.Env.Get(key)
		resolved, err := configvalue.ResolveOrError(value, fmt.Sprintf(`MCP server "%s" env "%s"`, name, key), nil)
		if err != nil {
			return nil, err
		}
		env[key] = resolved
	}
	args := make([]string, len(config.Args))
	for i, arg := range config.Args {
		args[i] = expandHome(arg)
	}
	dir := expandHome(config.Cwd)
	if config.Cwd == "" {
		dir = "."
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(cwd, dir)
	}
	return mcp.NewStdioTransport(mcp.StdioTransportOptions{
		Command: expandHome(config.Command), Args: args, Cwd: filepath.Clean(dir), Env: env, Stderr: "pipe",
	}), nil
}

// withoutTemplates: servers that do not implement `resources/templates/list`
// have no templates.
func withoutTemplates[T any](list func() (T, error), empty T) (T, error) {
	value, err := list()
	if err != nil {
		var mcpErr *mcp.McpError
		if errors.As(err, &mcpErr) && mcpErr.Code == mcp.JSONRPCErrorCodes.MethodNotFound {
			return empty, nil
		}
	}
	return value, err
}

func listTemplates(ctx context.Context, client *mcp.Client, options mcp.RequestOptions) ([]mcp.ResourceTemplate, error) {
	return withoutTemplates(func() ([]mcp.ResourceTemplate, error) { return client.ListResourceTemplates(ctx, options) }, []mcp.ResourceTemplate{})
}

// ConnectionOptions configure a [Connection].
type ConnectionOptions struct {
	Entry           McpServerEntry
	Cwd             string
	CreateTransport TransportFactory
	Credentials     *McpOAuthCredentialStore
	// ProviderToken is the current token of a pi provider, for servers with `auth.provider`. It returns "" when the
	// provider has none.
	ProviderToken func(ctx context.Context, provider string) string
	// OnTools is called when the server's tools or resources change.
	OnTools func(*Connection)
	// OnChange is called when the state, error, or tools change.
	OnChange func(*Connection)
	// Log receives the server's log messages (`notifications/message`).
	Log *McpServerLog
	// ClientName and ClientVersion identify this client to servers. Defaults:
	// "pig" and the PiG version (upstream sends its VERSION).
	ClientName    string
	ClientVersion string
	// ClientExtensions optionally advertises protocol extension settings from
	// this connection, including on reconnect. Settings must be JSON-encodable.
	// NewConnection takes a snapshot. A nil or empty outer map preserves the
	// default; a nil settings map advertises that extension with an empty object.
	// pig additive (D667): host-supplied MCP extension advertisement.
	ClientExtensions map[string]map[string]any
}

type openFlight struct {
	done   chan struct{}
	client *mcp.Client
	err    error
}

// Connection is one configured server. It reconnects lazily when a call finds
// the connection gone. It is safe for concurrent use.
type Connection struct {
	// Entry is the server's configuration.
	Entry McpServerEntry

	cwd             string
	createTransport TransportFactory
	authProvider    mcp.AuthProvider
	// settled returns when no token refresh is running; nil for a provider token.
	settled       func(context.Context)
	onTools       func(*Connection)
	onChange      func(*Connection)
	log           *McpServerLog
	clientName    string
	clientVersion string

	clientExtensions map[string]map[string]any

	mu           sync.Mutex
	state        ServerState
	errText      string
	tools        []mcp.Tool
	hasResources bool
	instructions string
	challenge    *oauth.OAuthChallenge
	client       *mcp.Client
	opening      *openFlight
	closed       bool
	closedCh     chan struct{}
	// lifetime ends when the connection closes; it aborts a connect in flight.
	lifetime    context.Context
	endLifetime context.CancelFunc
	stderrTail  string
	background  sync.WaitGroup
}

// NewConnection returns a connection in the connecting state. It does not
// connect until the first call to [Connection.GetClient].
func NewConnection(options ConnectionOptions) (*Connection, error) {
	var extensions map[string]map[string]any
	if len(options.ClientExtensions) > 0 {
		// Snapshot nested settings, not only the outer maps. UseNumber keeps
		// numeric settings lossless through the JSON round trip.
		encoded, err := json.Marshal(options.ClientExtensions)
		if err != nil {
			return nil, fmt.Errorf("MCP client extensions: %w", err)
		}
		decoder := json.NewDecoder(bytes.NewReader(encoded))
		decoder.UseNumber()
		if err := decoder.Decode(&extensions); err != nil {
			return nil, fmt.Errorf("MCP client extensions: %w", err)
		}
		for id, settings := range extensions {
			if settings == nil {
				// Extensions advertise settings objects, not JSON null.
				extensions[id] = map[string]any{}
			}
		}
	}
	c := &Connection{
		Entry:           options.Entry,
		cwd:             options.Cwd,
		createTransport: options.CreateTransport,
		onTools:         options.OnTools,
		onChange:        options.OnChange,
		log:             options.Log,
		clientName:      options.ClientName,
		clientVersion:   options.ClientVersion,
		state:           StateConnecting,
		closedCh:        make(chan struct{}),

		clientExtensions: extensions,
	}
	c.lifetime, c.endLifetime = context.WithCancel(context.Background())
	if c.clientName == "" {
		c.clientName = "pig"
	}
	if c.clientVersion == "" {
		c.clientVersion = pigversion.Version
	}
	if url := c.OAuthURL(); url != "" {
		store, err := options.Credentials.ForServer(c.Name(), url)
		if err != nil {
			return nil, err
		}
		provider := NewMcpAuthProvider(McpAuthProviderOptions{
			ServerURL: url, Store: store, AppName: c.clientName,
			Settings:    c.OAuthSettings,
			OnChallenge: func(challenge oauth.OAuthChallenge) { c.setChallenge(&challenge) },
		})
		c.authProvider, c.settled = provider, provider.Settled
	} else if entry := c.Entry.Config; entry.IsHTTP() && entry.Auth != nil {
		// Read on every request, so the provider's refreshes apply; MCP stores no copy.
		c.authProvider = providerTokenAuth{provider: entry.Auth.Provider, token: options.ProviderToken}
	}
	return c, nil
}

// Name is the server's name.
func (c *Connection) Name() string { return c.Entry.Name }

// State is the connection state.
func (c *Connection) State() ServerState {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state
}

// Error is the last error, or "".
func (c *Connection) Error() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.errText
}

// Tools returns the tools the server offered at the last connect or change.
func (c *Connection) Tools() []mcp.Tool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]mcp.Tool(nil), c.tools...)
}

// HasResources reports whether the server offers resources, which the resource tools list and read on demand. They
// are not listed at connect: listing every resource can take long (a large drive, say).
func (c *Connection) HasResources() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hasResources
}

// Instructions are the server instructions from `initialize`, describing its
// tools as a group.
func (c *Connection) Instructions() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.instructions
}

// Challenge is the last OAuth challenge from the server; sign-in uses its
// resource metadata URL and scope.
func (c *Connection) Challenge() *oauth.OAuthChallenge {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.challenge
}

func (c *Connection) setChallenge(challenge *oauth.OAuthChallenge) {
	c.mu.Lock()
	c.challenge = challenge
	c.mu.Unlock()
}

// ClearChallenge drops the challenge that asked for a sign-in, once it is answered.
func (c *Connection) ClearChallenge() { c.setChallenge(nil) }

// Timeout is the per-request timeout.
func (c *Connection) Timeout() time.Duration {
	seconds := float64(defaultTimeoutSeconds)
	if c.Entry.Config.Timeout != nil {
		seconds = *c.Entry.Config.Timeout
	}
	return time.Duration(seconds * float64(time.Second))
}

// providerTokenAuth sends the current token of a pi provider. The provider's own refresh keeps it current; a 401 means the user has to sign in to the provider again.
type providerTokenAuth struct {
	provider string
	token    func(ctx context.Context, provider string) string
}

func (a providerTokenAuth) Token(ctx context.Context) (string, error) {
	if a.token == nil {
		return "", nil
	}
	return a.token(ctx, a.provider), nil
}

// OAuthURL is the server URL when the server authenticates with OAuth, or "".
func (c *Connection) OAuthURL() string {
	if usesOAuth(c.Entry) {
		// pig divergence (D156): the URL is expanded like headers and env values (Pi #10654).
		return extension.ExpandMcpURL(c.Entry.Config.URL)
	}
	return ""
}

// OAuthSettings resolves the server's OAuth settings. A client secret that
// fails to resolve is an error.
func (c *Connection) OAuthSettings() (oauth.McpOAuthSettings, error) {
	oauthConfig := c.Entry.Config.OAuth
	if !c.Entry.Config.IsHTTP() || oauthConfig == nil {
		return oauth.McpOAuthSettings{}, nil
	}
	settings := oauth.McpOAuthSettings{
		ClientID: oauthConfig.ClientID, CallbackPort: oauthConfig.CallbackPort, CallbackURL: oauthConfig.CallbackURL, Scope: oauthConfig.Scope, ClientName: oauthConfig.ClientName, ClientRegistration: oauthConfig.ClientRegistration,
	}
	if oauthConfig.AuthServerMetadataURL != "" {
		// Config validation accepted the URL; this is its `new URL()`.
		metadataURL, err := nodeurl.ParseURL(oauthConfig.AuthServerMetadataURL)
		if err != nil {
			return oauth.McpOAuthSettings{}, err
		}
		settings.AuthServerMetadataURL = &metadataURL
	}
	if oauthConfig.ClientSecret != "" {
		secret, err := configvalue.ResolveOrError(oauthConfig.ClientSecret, fmt.Sprintf(`MCP server "%s" oauth.clientSecret`, c.Entry.Name), nil)
		if err != nil {
			return oauth.McpOAuthSettings{}, err
		}
		settings.ClientSecret = secret
	}
	return settings, nil
}

// GetClient returns the connected client, connecting first when needed.
// Concurrent callers share one connection attempt.
func (c *Connection) GetClient(ctx context.Context) (*mcp.Client, error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, fmt.Errorf(`MCP server "%s" is shut down`, c.Entry.Name)
	}
	if c.client != nil && c.client.ConnectionState() == mcp.ClientStateConnected {
		client := c.client
		c.mu.Unlock()
		return client, nil
	}
	flight := c.opening
	if flight == nil {
		flight = &openFlight{done: make(chan struct{})}
		c.opening = flight
		c.background.Go(func() {
			flight.client, flight.err = c.open(c.lifetime)
			c.mu.Lock()
			c.opening = nil
			c.mu.Unlock()
			close(flight.done)
		})
	}
	c.mu.Unlock()
	select {
	case <-flight.done:
		return flight.client, flight.err
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
}

// CallTool calls a tool, reconnecting when needed. Tool calls are not retried
// after a transient HTTP error, since they may have run.
func (c *Connection) CallTool(ctx context.Context, name string, args any, options mcp.RequestOptions) (*mcp.CallToolResult, error) {
	return withClient(ctx, c, false, func(client *mcp.Client) (*mcp.CallToolResult, error) {
		return client.CallTool(ctx, name, args, options)
	})
}

// ReadResource reads a resource.
func (c *Connection) ReadResource(ctx context.Context, uri string, options mcp.RequestOptions) (*mcp.ReadResourceResult, error) {
	return withClient(ctx, c, true, func(client *mcp.Client) (*mcp.ReadResourceResult, error) {
		return client.ReadResource(ctx, uri, options)
	})
}

// ResourcesPage lists one page of resources.
func (c *Connection) ResourcesPage(ctx context.Context, cursor *string, options mcp.RequestOptions) (*mcp.ListResourcesResult, error) {
	return withClient(ctx, c, true, func(client *mcp.Client) (*mcp.ListResourcesResult, error) {
		return client.ListResourcesPage(ctx, cursor, options)
	})
}

// ResourceTemplatesPage lists one page of resource templates.
func (c *Connection) ResourceTemplatesPage(ctx context.Context, cursor *string, options mcp.RequestOptions) (*mcp.ListResourceTemplatesResult, error) {
	return withClient(ctx, c, true, func(client *mcp.Client) (*mcp.ListResourceTemplatesResult, error) {
		return withoutTemplates(func() (*mcp.ListResourceTemplatesResult, error) {
			return client.ListResourceTemplatesPage(ctx, cursor, options)
		}, &mcp.ListResourceTemplatesResult{ResourceTemplates: []mcp.ResourceTemplate{}})
	})
}

// AllResources lists every resource.
func (c *Connection) AllResources(ctx context.Context, options mcp.RequestOptions) ([]mcp.Resource, error) {
	return withClient(ctx, c, true, func(client *mcp.Client) ([]mcp.Resource, error) {
		return client.ListResources(ctx, options)
	})
}

// AllResourceTemplates lists every resource template.
func (c *Connection) AllResourceTemplates(ctx context.Context, options mcp.RequestOptions) ([]mcp.ResourceTemplate, error) {
	return withClient(ctx, c, true, func(client *mcp.Client) ([]mcp.ResourceTemplate, error) {
		return listTemplates(ctx, client, options)
	})
}

// withClient runs a request, reconnecting when needed. `readOnly` requests are
// retried once after a transient HTTP error; tool calls are not, since they may
// have run.
func withClient[T any](ctx context.Context, c *Connection, readOnly bool, run func(*mcp.Client) (T, error)) (T, error) {
	var zero T
	for attempt := 1; ; attempt++ {
		client, err := c.GetClient(ctx)
		if err != nil {
			return zero, err
		}
		value, err := run(client)
		if err == nil {
			return value, nil
		}
		var httpErr *mcp.McpHttpError
		if readOnly && attempt == 1 && errors.As(err, &httpErr) && isTransientError(err) {
			if !c.sleep(ctx, connectRetryDelays[0]) {
				return zero, context.Cause(ctx)
			}
			continue
		}
		var expired *mcp.McpSessionExpiredError
		if errors.As(err, &expired) && attempt == 1 {
			// The server no longer knows the session (restart, deploy), so it did not run the request.
			// Retry once on a new session. The old client is detached but not closed: closing would
			// fail its other in-flight calls, which instead get the same 404 and retry the same way.
			c.mu.Lock()
			if c.client == client {
				c.client = nil
			}
			c.mu.Unlock()
			continue
		}
		if !c.needsSignIn(err) {
			return zero, err
		}
		c.dropClient(client)
		c.markNeedsAuth()
		return zero, errors.New(signInRequiredMessage(c.Entry))
	}
}

// sleep waits d, or until ctx or the connection ends. It reports whether the
// full time passed.
func (c *Connection) sleep(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// Reconnect connects again with fresh credentials, for example after signing in.
// It finishes closing the previous client before honoring cancellation; a canceled caller does not start a replacement connection.
func (c *Connection) Reconnect(ctx context.Context) error {
	c.waitOpening()
	c.mu.Lock()
	client := c.client
	c.mu.Unlock()
	if client != nil {
		c.dropClient(client)
	}
	if err := context.Cause(ctx); err != nil {
		return err
	}
	_, err := c.GetClient(ctx)
	return err
}

// SignOut disconnects after the stored credentials were removed.
func (c *Connection) SignOut() {
	c.waitOpening()
	c.mu.Lock()
	client, closed := c.client, c.closed
	c.mu.Unlock()
	if client != nil {
		c.dropClient(client)
	}
	if !closed {
		c.markNeedsAuth()
	}
}

func (c *Connection) waitOpening() {
	c.mu.Lock()
	flight := c.opening
	c.mu.Unlock()
	if flight != nil {
		<-flight.done
	}
}

// needsSignIn: OAuth servers that still reject the request after a refresh
// need the user to sign in again.
func (c *Connection) needsSignIn(err error) bool {
	if _, ok := errors.AsType[*oauth.McpOAuthAuthorizationRequiredError](err); ok {
		return true
	}
	var authErr *mcp.McpAuthRequiredError
	return c.authProvider != nil && errors.As(err, &authErr)
}

func (c *Connection) markNeedsAuth() {
	c.mu.Lock()
	c.state = StateNeedsAuth
	c.errText = ""
	c.mu.Unlock()
	c.changed()
}

func (c *Connection) changed() {
	if c.onChange != nil {
		c.onChange(c)
	}
}

func (c *Connection) dropClient(client *mcp.Client) {
	c.mu.Lock()
	if c.client == client {
		c.client = nil
	}
	c.mu.Unlock()
	_ = client.Close()
}

func (c *Connection) open(ctx context.Context) (*mcp.Client, error) {
	c.mu.Lock()
	c.state = StateConnecting
	c.mu.Unlock()
	c.changed()
	var retries []time.Duration
	if c.Entry.Config.IsHTTP() {
		retries = connectRetryDelays
	}
	configured := mcp.McpProtocolMode(c.Entry.Config.Protocol)
	protocol := configured
	if protocol == "" {
		protocol = mcp.McpProtocolModeAuto
	}
	var rejected *mcp.McpInitializeRejectedError
	for attempt := 0; ; {
		c.mu.Lock()
		c.stderrTail = ""
		c.mu.Unlock()
		connectTimeoutMs := 0
		if rejected != nil {
			connectTimeoutMs = restartConnectTimeoutMs
		}
		client, err := c.connectOnce(ctx, protocol, connectTimeoutMs)
		if err == nil {
			return client, nil
		}
		var initRejected *mcp.McpInitializeRejectedError
		var discoverTimeout *mcp.McpTimeoutError
		c.mu.Lock()
		closed := c.closed
		c.mu.Unlock()
		if configured == "" && rejected == nil && !c.Entry.Config.IsHTTP() &&
			errors.As(err, &initRejected) && !errors.As(initRejected.DiscoverError, &discoverTimeout) && !closed {
			rejected = initRejected
			protocol = mcp.McpProtocolModeStateless
			continue
		}
		reported := err
		if rejected != nil {
			reported = rejected
		}
		if closed || attempt >= len(retries) || !isTransientError(err) {
			return nil, c.connectFailed(reported)
		}
		delay := retries[attempt]
		attempt++
		select {
		case <-time.After(delay): //portlint:allow golifetime cold reconnect backoff loop exits on ctx.Done
		case <-c.closedCh:
		}
		c.mu.Lock()
		closed = c.closed
		c.mu.Unlock()
		if closed {
			return nil, c.connectFailed(reported)
		}
	}
}

// pathToFileURL is Node's url.pathToFileURL(path).href (Node 24.19.0).
func pathToFileURL(path string) string {
	return nodeurl.PathToFileURL(path, runtime.GOOS == "windows")
}

func pathToFileURLFor(path string, windows bool) string { return nodeurl.PathToFileURL(path, windows) }

func (c *Connection) connectOnce(ctx context.Context, protocol mcp.McpProtocolMode, connectTimeoutMs int) (*mcp.Client, error) {
	timeoutMs := int(c.Timeout().Milliseconds())
	opts := mcp.ClientOptions{
		Name: c.clientName, Version: c.clientVersion,
		Protocol:         protocol,
		RequestTimeoutMs: timeoutMs,
		Roots:            []mcp.Root{{URI: pathToFileURL(c.cwd), Name: filepath.Base(c.cwd)}},
	}
	if c.clientExtensions != nil {
		opts.Capabilities = &mcp.ClientCapabilities{Extensions: c.clientExtensions}
	}
	if connectTimeoutMs > 0 {
		opts.ConnectTimeoutMs = min(connectTimeoutMs, timeoutMs)
	}
	if c.log != nil {
		opts.LogLevel = "info"
	}
	client := mcp.NewClient(opts)
	if c.log != nil {
		client.OnNotification("notifications/message", func(params json.RawMessage) { c.log.Write(c.Entry.Name, params) })
	}
	var stdio *mcp.StdioTransport
	fail := func(err error) (*mcp.Client, error) {
		_ = client.Close()
		if stdio != nil {
			tail := stderrTailOf(stdio.Stderr())
			c.mu.Lock()
			c.stderrTail = tail
			c.mu.Unlock()
		}
		return nil, err
	}
	var authProvider mcp.AuthProvider
	if c.authProvider != nil {
		authProvider = c.authProvider
	}
	transport, err := c.createTransport(c.Entry, c.cwd, authProvider)
	if err != nil {
		return fail(err)
	}
	stdio, _ = transport.(*mcp.StdioTransport)
	if _, err := client.Connect(ctx, transport); err != nil {
		return fail(err)
	}
	client.OnNotification("notifications/tools/list_changed", func(json.RawMessage) { c.startBackground(func() { c.refreshTools(client) }) })
	client.OnClose(func() { c.handleClientClose(client, stdio) })
	// Servers without the tools capability (prompts or resources only) do not answer tools/list.
	caps := client.ServerCapabilities()
	hasResources := caps != nil && caps.Resources != nil
	var tools []mcp.Tool
	if caps != nil && caps.Tools != nil {
		var err error
		if tools, err = client.ListTools(ctx, mcp.RequestOptions{}); err != nil {
			return fail(err)
		}
	}
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	if closed {
		return fail(errors.New("shut down while connecting"))
	}
	if client.ConnectionState() != mcp.ClientStateConnected {
		return fail(errors.New("connection closed during setup"))
	}
	c.mu.Lock()
	c.client = client
	c.tools = tools
	c.hasResources = hasResources
	c.instructions = ""
	if instructions := client.Instructions(); instructions != nil {
		c.instructions = strings.TrimFunc(*instructions, isJSWhitespace)
	}
	c.state = StateConnected
	c.errText = ""
	c.mu.Unlock()
	if c.onTools != nil {
		c.onTools(c)
	}
	c.changed()
	if client.ProtocolVersion() == mcp.StatelessProtocolVersion && caps != nil && caps.Tools != nil && caps.Tools.ListChanged != nil && *caps.Tools.ListChanged {
		c.startBackground(func() { c.watchToolChanges(client) })
	}
	return client, nil
}

// watchToolChanges keeps a `subscriptions/listen` stream open while client is the active stateless connection,
// reopening with backoff and refreshing tools on reopen (Pi runtime.ts:watchToolChanges).
func (c *Connection) watchToolChanges(client *mcp.Client) {
	isCurrent := func() bool {
		c.mu.Lock()
		ok := c.client == client && !c.closed
		c.mu.Unlock()
		return ok && client.ConnectionState() == mcp.ClientStateConnected
	}
	lastDelay := listenRetryDelays[len(listenRetryDelays)-1]
	ends := 0
	for opened := 0; isCurrent(); opened++ {
		openedAt := time.Now()
		wantTools := true
		sub, err := client.Listen(c.lifetime, mcp.SubscriptionFilter{ToolsListChanged: &wantTools})
		if err == nil {
			if sub.Notifications.ToolsListChanged == nil || !*sub.Notifications.ToolsListChanged {
				sub.Close()
				return
			}
			if opened > 0 {
				c.startBackground(func() { c.refreshTools(client) })
			}
			_ = sub.Wait()
		}
		if time.Since(openedAt) > lastDelay {
			ends = 1
		} else {
			ends++
		}
		if ends-1 >= len(listenRetryDelays) || !isCurrent() {
			return
		}
		if !c.sleep(c.lifetime, listenRetryDelays[ends-1]) {
			return
		}
	}
}

// startBackground runs f on a goroutine the connection owns and drains in Close.
func (c *Connection) startBackground(f func()) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.background.Add(1)
	c.mu.Unlock()
	go func() {
		defer c.background.Done()
		f()
	}()
}

func (c *Connection) connectFailed(err error) error {
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	if c.needsSignIn(err) && !closed {
		c.markNeedsAuth()
		return errors.New(signInRequiredMessage(c.Entry))
	}
	c.mu.Lock()
	if c.closed {
		c.state = StateClosed
	} else {
		c.state = StateFailed
	}
	c.errText = err.Error()
	if c.stderrTail != "" {
		c.errText += "\n" + c.stderrTail
	}
	message := fmt.Sprintf(`MCP server "%s" failed to connect: %s`, c.Entry.Name, c.errText)
	c.mu.Unlock()
	c.changed()
	return errors.New(message)
}

// handleClientClose: the transport dropped. The next call reconnects; until
// then the status shows why. A closed client is never reused.
func (c *Connection) handleClientClose(client *mcp.Client, stdio *mcp.StdioTransport) {
	c.mu.Lock()
	if c.client != client || c.closed {
		c.mu.Unlock()
		return
	}
	c.client = nil
	c.state = StateDisconnected
	c.errText = "Connection closed"
	if stdio != nil {
		tail := stderrTailOf(stdio.Stderr())
		if tail != "" {
			c.errText = "Connection closed\n" + tail
		}
	}
	c.mu.Unlock()
	c.changed()
}

func (c *Connection) refreshTools(client *mcp.Client) {
	tools, err := client.ListTools(context.Background(), mcp.RequestOptions{})
	c.mu.Lock()
	if err != nil {
		c.errText = "Failed to refresh tools: " + err.Error()
		c.mu.Unlock()
		c.changed()
		return
	}
	if c.client != client || c.closed {
		c.mu.Unlock()
		return
	}
	c.tools = tools
	c.mu.Unlock()
	if c.onTools != nil {
		c.onTools(c)
	}
	c.changed()
}

// Close shuts the connection down and waits for its background work.
func (c *Connection) Close() {
	c.mu.Lock()
	if !c.closed {
		c.closed = true
		close(c.closedCh)
	}
	c.state = StateClosed
	client := c.client
	c.client = nil
	c.mu.Unlock()
	c.endLifetime()
	c.changed()
	if client != nil {
		_ = client.Close()
	}
	// A refresh the server already answered may have rotated the refresh token; exiting before the
	// new tokens are saved would lose the grant.
	if c.settled != nil {
		c.settled(context.Background())
	}
	c.background.Wait()
}
