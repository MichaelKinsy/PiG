import { toolHeaderBindings, toolParamHeaders } from "./protocol/http-headers.js";
import { isJsonRpcId, isJsonRpcNotification, isJsonRpcRequest, isJsonRpcResponse, isObject, JSON_RPC_ERROR_CODES, McpAbortError, McpConnectionClosedError, McpError, McpTimeoutError, normalizeOwnRequestId, toError, } from "./protocol/jsonrpc.js";
import { HEADER_MISMATCH_ERROR_CODE, readStatelessResult, readSubscriptionFilter, STATELESS_ERROR_CODES, subscriptionIdOf, validateDiscoverResult, withStatelessMeta, } from "./protocol/stateless.js";
import { LATEST_PROTOCOL_VERSION, STATELESS_PROTOCOL_VERSION, SUPPORTED_PROTOCOL_VERSIONS, } from "./protocol/types.js";
import { jsonRpcErrorIn, McpHttpError } from "./transports/streamable-http.js";
const DEFAULT_REQUEST_TIMEOUT_MS = 30_000;
const MAX_LIST_PAGES = 1_000;
/**
 * Bounds `server/discover` after a rejected `initialize`. The server already answered once, so a
 * stateless server answers quickly; a legacy server that ignores the request must not hold up the error.
 */
const DISCOVER_AFTER_INITIALIZE_TIMEOUT_MS = 10_000;
/**
 * Rounds of input a server may ask for before one request completes. Servers may ask again until they
 * have what they need; this bounds a server that never does.
 */
const MAX_INPUT_ROUNDS = 16;
/** Methods whose results may ask for input in MCP 2026-07-28 (multi round-trip requests). */
const INPUT_METHODS = new Set(["tools/call", "resources/read", "prompts/get"]);
/**
 * `connect()` failed after the server rejected `initialize`: `server/discover` on the same connection
 * failed too. Some stdio servers that only speak the stateless revision exit after rejecting
 * `initialize`, or refuse it on a process that saw `initialize`; a new process connected with
 * `protocol: "2026-07-28"` may still work.
 */
export class McpInitializeRejectedError extends Error {
    /** The server's answer to `initialize`. */
    rejection;
    /** Why `server/discover` failed. */
    discoverError;
    constructor(message, rejection, discoverError) {
        super(message);
        this.name = "McpInitializeRejectedError";
        this.rejection = rejection;
        this.discoverError = discoverError;
    }
}
function validateInitializeResult(value) {
    if (!isObject(value) ||
        typeof value.protocolVersion !== "string" ||
        !isObject(value.capabilities) ||
        !isObject(value.serverInfo) ||
        typeof value.serverInfo.name !== "string" ||
        typeof value.serverInfo.version !== "string" ||
        (value.instructions !== undefined && typeof value.instructions !== "string")) {
        throw new McpError(JSON_RPC_ERROR_CODES.invalidRequest, "Invalid MCP initialize result");
    }
    return value;
}
function invalid(message) {
    return new McpError(JSON_RPC_ERROR_CODES.invalidRequest, message);
}
/** One page of a paginated list: the items under `key`, each checked by `isItem`. */
function validateListPage(method, key, value, isItem) {
    const items = isObject(value) ? value[key] : undefined;
    if (!isObject(value) || !Array.isArray(items))
        throw invalid(`Invalid MCP ${method} result`);
    for (const item of items) {
        if (!isObject(item) || !isItem(item))
            throw invalid(`Invalid entry in MCP ${method} result`);
    }
    // Some servers end pagination with `null` or `""` instead of omitting the cursor.
    const nextCursor = value.nextCursor === null || value.nextCursor === "" ? undefined : value.nextCursor;
    if (nextCursor !== undefined && typeof nextCursor !== "string")
        throw invalid(`Invalid MCP ${method} cursor`);
    return { items, ...(nextCursor === undefined ? {} : { nextCursor }) };
}
const isTool = (tool) => typeof tool.name === "string" && isObject(tool.inputSchema);
// `name` is required by the spec, but some servers omit it; the URI stands in.
const isResource = (resource) => typeof resource.uri === "string" && (resource.name === undefined || typeof resource.name === "string");
const isResourceTemplate = (template) => typeof template.uriTemplate === "string" && (template.name === undefined || typeof template.name === "string");
function toResource(item) {
    return { ...item, name: item.name ?? item.uri };
}
function toResourceTemplate(item) {
    return { ...item, name: item.name ?? item.uriTemplate };
}
function pageCursor(page) {
    return page.nextCursor === undefined ? {} : { nextCursor: page.nextCursor };
}
function validateReadResourceResult(value) {
    if (!isObject(value) || !Array.isArray(value.contents))
        throw invalid("Invalid MCP resources/read result");
    for (const contents of value.contents) {
        if (!isObject(contents) ||
            typeof contents.uri !== "string" ||
            (typeof contents.text !== "string" && typeof contents.blob !== "string")) {
            throw invalid("Invalid contents in MCP resources/read result");
        }
    }
    return value;
}
/**
 * `content` is required by the spec, but servers that only return `structuredContent` omit it (the SDK defaults it too).
 * `structuredContent` may be any JSON value, as MCP 2026-07-28 allows.
 */
function validateCallToolResult(value) {
    if (!isObject(value) || (value.content !== undefined && !Array.isArray(value.content))) {
        throw new McpError(JSON_RPC_ERROR_CODES.invalidRequest, "Invalid MCP tools/call result");
    }
    return (value.content === undefined ? { ...value, content: [] } : value);
}
/**
 * What a failed `initialize` tells about the server. Servers that only speak the stateless revision
 * reject it with a JSON-RPC error, over HTTP with a 400: `stateless` when the error has a code only that
 * revision uses, `unknown` for other such rejections, and undefined for failures that are no answer
 * (timeouts, closed connections, authorization).
 */
function initializeRejection(error) {
    const code = error instanceof McpError
        ? error.code
        : error instanceof McpHttpError && error.status === 400
            ? jsonRpcErrorIn(error.body)?.code
            : null;
    if (code === null)
        return undefined;
    return code !== undefined && STATELESS_ERROR_CODES.includes(code) ? "stateless" : "unknown";
}
/** The connection closed under a request: the transport closed, or the stdio server was gone when written to. */
function isConnectionLost(error) {
    // Node's write errors are the trust boundary here: `code` is all they carry.
    return (error instanceof McpConnectionClosedError || (error instanceof Error && "code" in error && error.code === "EPIPE"));
}
/** Thrown for an `initialize` answered with the stateless revision, which has no handshake. */
class StatelessInitializeError extends Error {
}
export class McpClient {
    options;
    state = "idle";
    transport;
    nextRequestId = 1;
    serverInfoValue;
    serverCapabilitiesValue;
    instructionsValue;
    protocolVersionValue;
    /** Whether the connection speaks the stateless revision: every request carries {@link meta}. */
    stateless = false;
    meta;
    /** `Mcp-Param-*` bindings of the tools last listed, for servers on the stateless revision. */
    toolHeaders = new Map();
    /** Open `subscriptions/listen` requests by id. */
    subscriptions = new Map();
    pending = new Map();
    progressRequests = new Map();
    incoming = new Map();
    requestHandlers = new Map();
    notificationListeners = new Map();
    errorListeners = new Set();
    closeListeners = new Set();
    disposers = [];
    constructor(options) {
        this.options = Object.freeze({ ...options });
        const capabilities = { ...options.capabilities };
        if (options.roots && capabilities.roots === undefined)
            capabilities.roots = {};
        this.meta = {
            protocolVersion: STATELESS_PROTOCOL_VERSION,
            clientInfo: {
                name: options.name,
                version: options.version,
                ...(options.title === undefined ? {} : { title: options.title }),
            },
            clientCapabilities: capabilities,
            logLevel: options.logLevel,
        };
        this.requestHandlers.set("ping", () => ({}));
        const roots = options.roots;
        if (roots) {
            this.requestHandlers.set("roots/list", async () => ({
                roots: [...(typeof roots === "function" ? await roots() : roots)],
            }));
        }
    }
    get connectionState() {
        return this.state;
    }
    get serverInfo() {
        return this.serverInfoValue;
    }
    get serverCapabilities() {
        return this.serverCapabilitiesValue;
    }
    get instructions() {
        return this.instructionsValue;
    }
    get protocolVersion() {
        return this.protocolVersionValue;
    }
    /**
     * Connect over `transport`. Resolves to what the server reported about itself; for servers on the
     * stateless revision, a result in the shape of `initialize` built from `server/discover`.
     */
    async connect(transport) {
        if (this.state !== "idle")
            throw new Error(`Cannot connect MCP client in ${this.state} state`);
        this.state = "connecting";
        this.transport = transport;
        this.disposers = [
            transport.onMessage((message) => this.handleMessage(message)),
            // Transport errors are reported only. Pending requests fail when the transport closes.
            transport.onError((error) => this.emitError(error)),
            transport.onClose(() => this.handleTransportClose()),
        ];
        try {
            await transport.start();
            const result = this.options.protocol === STATELESS_PROTOCOL_VERSION
                ? await this.discover(transport, this.connectTimeoutMs())
                : await this.initializeOrDiscover(transport);
            this.state = "connected";
            return result;
        }
        catch (error) {
            await this.close().catch(() => { });
            throw error;
        }
    }
    /**
     * `initialize` first, so servers of every earlier revision see what they always saw. Only a server
     * that rejects it is asked with `server/discover`. When that fails too, the error is an
     * {@link McpInitializeRejectedError} with the rejection's message, or with the message of
     * `server/discover` when the rejection proved a stateless server that is still there. Such a server
     * failing `server/discover` without answering it (sign-in required, say) fails with that error.
     */
    async initializeOrDiscover(transport) {
        try {
            return await this.initialize(transport);
        }
        catch (error) {
            const rejection = error instanceof StatelessInitializeError ? "stateless" : initializeRejection(error);
            if (rejection === undefined)
                throw error;
            const timeoutMs = rejection === "stateless"
                ? this.connectTimeoutMs()
                : Math.min(this.connectTimeoutMs(), DISCOVER_AFTER_INITIALIZE_TIMEOUT_MS);
            try {
                return await this.discover(transport, timeoutMs);
            }
            catch (discoverError) {
                const answered = discoverError instanceof McpError;
                if (rejection === "stateless" && !answered && !isConnectionLost(discoverError))
                    throw discoverError;
                const message = rejection === "stateless" && answered ? discoverError.message : toError(error).message;
                throw new McpInitializeRejectedError(message, error, discoverError);
            }
        }
    }
    async initialize(transport) {
        const result = validateInitializeResult(await this.requestInternal("initialize", {
            protocolVersion: this.options.protocolVersion ?? LATEST_PROTOCOL_VERSION,
            capabilities: this.meta.clientCapabilities,
            clientInfo: this.meta.clientInfo,
        }, { timeoutMs: this.connectTimeoutMs() }, true));
        if (result.protocolVersion === STATELESS_PROTOCOL_VERSION) {
            throw new StatelessInitializeError("MCP server answered initialize with the stateless protocol revision");
        }
        if (!SUPPORTED_PROTOCOL_VERSIONS.includes(result.protocolVersion)) {
            throw new Error(`MCP server selected unsupported protocol version ${result.protocolVersion}`);
        }
        this.protocolVersionValue = result.protocolVersion;
        this.serverInfoValue = result.serverInfo;
        this.serverCapabilitiesValue = result.capabilities;
        this.instructionsValue = result.instructions;
        transport.setProtocolVersion?.(result.protocolVersion);
        await this.notifyInternal("notifications/initialized", undefined, true);
        return result;
    }
    /** Speak the stateless revision: no handshake, `server/discover` tells what the server offers. */
    async discover(transport, timeoutMs) {
        this.stateless = true;
        transport.setProtocolVersion?.(STATELESS_PROTOCOL_VERSION);
        const { result, serverInfo } = validateDiscoverResult(await this.requestInternal("server/discover", undefined, { timeoutMs }, true));
        if (!result.supportedVersions.includes(STATELESS_PROTOCOL_VERSION)) {
            throw new Error(`MCP server supports none of this client's protocol versions: ${result.supportedVersions}`);
        }
        this.protocolVersionValue = STATELESS_PROTOCOL_VERSION;
        this.serverInfoValue = serverInfo;
        this.serverCapabilitiesValue = result.capabilities;
        this.instructionsValue = result.instructions;
        return {
            protocolVersion: STATELESS_PROTOCOL_VERSION,
            capabilities: result.capabilities,
            serverInfo: serverInfo ?? { name: "", version: "" },
            ...(result.instructions === undefined ? {} : { instructions: result.instructions }),
        };
    }
    request(method, params, options = {}) {
        return this.requestConnected(method, params, options);
    }
    notify(method, params) {
        return this.notifyInternal(method, params, false);
    }
    /**
     * Answer requests of `method` from the server: requests a legacy server sends, and the input requests
     * of the same method that results of the stateless revision ask for (`roots/list`, say).
     */
    setRequestHandler(method, handler) {
        this.requestHandlers.set(method, handler);
        return () => {
            if (this.requestHandlers.get(method) === handler)
                this.requestHandlers.delete(method);
        };
    }
    onNotification(method, listener) {
        const listeners = this.notificationListeners.get(method) ?? new Set();
        this.notificationListeners.set(method, listeners);
        listeners.add(listener);
        return () => {
            listeners.delete(listener);
            if (listeners.size === 0)
                this.notificationListeners.delete(method);
        };
    }
    onError(listener) {
        this.errorListeners.add(listener);
        return () => this.errorListeners.delete(listener);
    }
    /** Called once when the connection closes, whether the transport dropped or `close()` was called. */
    onClose(listener) {
        this.closeListeners.add(listener);
        return () => this.closeListeners.delete(listener);
    }
    /** Check that the server answers: `ping`, or `server/discover` on the stateless revision, which has no `ping`. */
    async ping(options = {}) {
        await this.request(this.stateless ? "server/discover" : "ping", undefined, options);
    }
    /**
     * Every tool, following `nextCursor` through all pages. On the stateless revision over HTTP, tools
     * whose `x-mcp-header` annotations are invalid are left out and reported through `onError`.
     */
    async listTools(options = {}) {
        const tools = (await this.listAll("tools/list", "tools", isTool, options));
        if (!this.stateless || !this.transport?.sendsHeaders)
            return tools;
        const kept = [];
        const headers = new Map();
        for (const tool of tools) {
            const bindings = toolHeaderBindings(tool.inputSchema);
            if (bindings.kind === "invalid") {
                this.emitError(new Error(`Excluded MCP tool "${tool.name}": ${bindings.reason}`));
                continue;
            }
            if (bindings.bindings.length > 0)
                headers.set(tool.name, bindings.bindings);
            kept.push(tool);
        }
        this.toolHeaders = headers;
        return kept;
    }
    /** Every resource, following `nextCursor` through all pages. */
    async listResources(options = {}) {
        return (await this.listAll("resources/list", "resources", isResource, options)).map(toResource);
    }
    /** One page of resources, starting at `cursor`. */
    async listResourcesPage(cursor, options = {}) {
        const page = await this.listPage("resources/list", "resources", isResource, cursor, options);
        return { resources: page.items.map(toResource), ...pageCursor(page) };
    }
    /** Every resource template, following `nextCursor` through all pages. */
    async listResourceTemplates(options = {}) {
        const templates = await this.listAll("resources/templates/list", "resourceTemplates", isResourceTemplate, options);
        return templates.map(toResourceTemplate);
    }
    /** One page of resource templates, starting at `cursor`. */
    async listResourceTemplatesPage(cursor, options = {}) {
        const page = await this.listPage("resources/templates/list", "resourceTemplates", isResourceTemplate, cursor, options);
        return { resourceTemplates: page.items.map(toResourceTemplate), ...pageCursor(page) };
    }
    async readResource(uri, options = {}) {
        return validateReadResourceResult(await this.request("resources/read", { uri }, options));
    }
    async listPage(method, key, isItem, cursor, options) {
        return validateListPage(method, key, await this.request(method, cursor === undefined ? undefined : { cursor }, options), isItem);
    }
    /** Every item of a paginated list method. */
    async listAll(method, key, isItem, options) {
        const items = [];
        const cursors = new Set();
        let cursor;
        for (let pageNumber = 0; pageNumber < MAX_LIST_PAGES; pageNumber++) {
            const page = await this.listPage(method, key, isItem, cursor, options);
            items.push(...page.items);
            if (page.nextCursor === undefined)
                return items;
            if (cursors.has(page.nextCursor))
                throw new Error(`MCP ${method} returned duplicate cursor: ${page.nextCursor}`);
            cursors.add(page.nextCursor);
            cursor = page.nextCursor;
        }
        throw new Error(`MCP ${method} exceeded ${MAX_LIST_PAGES} pages`);
    }
    /**
     * Call a tool. On the stateless revision, arguments the tool marks with `x-mcp-header` go into
     * `Mcp-Param-*` headers too; when the server reports that they do not match, the tools are listed
     * again for their current annotations and the call is sent once more.
     */
    async callTool(name, args, options = {}) {
        const params = { name, ...(args === undefined ? {} : { arguments: args }) };
        const call = async () => {
            const bindings = this.toolHeaders.get(name);
            const headers = bindings ? toolParamHeaders(bindings, args) : undefined;
            return validateCallToolResult(await this.requestConnected("tools/call", params, options, headers));
        };
        try {
            return await call();
        }
        catch (error) {
            if (!(this.stateless && error instanceof McpError && error.code === HEADER_MISMATCH_ERROR_CODE))
                throw error;
            await this.listTools(options.signal ? { signal: options.signal } : {});
            return await call();
        }
    }
    /**
     * Open a `subscriptions/listen` stream of a server on the stateless revision, which delivers the
     * notifications `filter` names to `onNotification` listeners. Resolves once the server acknowledged
     * it; servers of earlier revisions send their notifications without one.
     */
    async listen(filter, options = {}) {
        if (!this.stateless)
            throw new Error("subscriptions/listen needs a server on the stateless revision");
        const controller = new AbortController();
        const close = () => controller.abort();
        options.signal?.addEventListener("abort", close, { once: true });
        let id;
        let endedByServer = false;
        let acknowledge = (_notifications) => { };
        const acknowledged = new Promise((resolve) => {
            acknowledge = resolve;
        });
        const request = this.requestInternal("subscriptions/listen", { notifications: filter }, { signal: controller.signal, timeoutMs: Number.POSITIVE_INFINITY }, false, {
            onId: (requestId) => {
                id = requestId;
                const end = () => {
                    endedByServer = true;
                    this.cancelPending(requestId, new McpConnectionClosedError("MCP subscription ended"), false);
                };
                this.subscriptions.set(requestId, { acknowledge, end });
            },
        });
        // The server ends a subscription with a result or `notifications/cancelled`; the client by aborting it.
        const closed = request
            .then(() => undefined, (error) => {
            if (!endedByServer && !controller.signal.aborted)
                throw error;
        })
            .finally(() => {
            if (id !== undefined)
                this.subscriptions.delete(id);
            options.signal?.removeEventListener("abort", close);
        });
        const endedEarly = closed.then(() => {
            throw new Error("MCP subscription ended before the server acknowledged it");
        });
        // Only the race waits for it; once acknowledged, the caller waits for `closed`.
        endedEarly.catch(() => { });
        return { notifications: await Promise.race([acknowledged, endedEarly]), closed, close };
    }
    async close() {
        const transport = this.transport;
        this.transport = undefined;
        this.disposeTransportListeners();
        this.markClosed(new McpConnectionClosedError());
        await transport?.close();
    }
    /**
     * A request on the connection. On the stateless revision, a result that asks for input is answered
     * with the handlers of the input requests' methods, and one of an extension result type with
     * `onExtensionResult`; the request is sent again with the answers until it completes. Every attempt
     * is a new JSON-RPC request.
     */
    async requestConnected(method, params, options, headers) {
        if (!this.stateless)
            return this.requestInternal(method, params, options, false, { headers });
        let input = {};
        for (let round = 0;; round++) {
            const result = readStatelessResult(method, await this.requestInternal(method, { ...params, ...input }, options, false, { headers }));
            if (result.kind === "complete")
                return result.result;
            if (round + 1 >= MAX_INPUT_ROUNDS) {
                throw new Error(`MCP ${method} still asks for input after ${MAX_INPUT_ROUNDS} rounds`);
            }
            input = await this.answerResult(method, result, options);
        }
    }
    /** The params that answer a result asking for more, which the request is sent again with. */
    async answerResult(method, result, options) {
        const signal = options.signal ?? new AbortController().signal;
        if (result.kind === "extension") {
            if (!options.onExtensionResult)
                throw invalid(`Unsupported MCP ${method} result type: ${result.resultType}`);
            const { requestState } = await options.onExtensionResult(result.result, { signal });
            return { requestState };
        }
        if (!INPUT_METHODS.has(method))
            throw new Error(`MCP ${method} result asks for input, which it may not`);
        return {
            inputResponses: await this.answerInputRequests(result.inputRequests, signal),
            ...(result.requestState === undefined ? {} : { requestState: result.requestState }),
        };
    }
    async answerInputRequests(requests, signal) {
        const responses = {};
        for (const [key, request] of Object.entries(requests)) {
            const handler = this.requestHandlers.get(request.method);
            if (!handler)
                throw new Error(`MCP server asked for input this client does not provide: ${request.method}`);
            responses[key] = (await handler(request.params, { signal })) ?? {};
        }
        return responses;
    }
    requestTimeoutMs() {
        return this.options.requestTimeoutMs ?? DEFAULT_REQUEST_TIMEOUT_MS;
    }
    connectTimeoutMs() {
        return this.options.connectTimeoutMs ?? this.requestTimeoutMs();
    }
    async requestInternal(method, params, options, allowConnecting, send = {}) {
        const transport = this.requireTransport(allowConnecting);
        if (options.signal?.aborted)
            throw new McpAbortError();
        const id = this.nextRequestId++;
        send.onId?.(id);
        const { headers } = send;
        const progressToken = options.onProgress ? id : undefined;
        const metaParams = this.stateless ? withStatelessMeta(params, this.meta) : params;
        const requestParams = progressToken === undefined
            ? metaParams
            : { ...metaParams, _meta: { ...(isObject(metaParams?._meta) ? metaParams._meta : {}), progressToken } };
        const message = {
            jsonrpc: "2.0",
            id,
            method,
            ...(requestParams === undefined ? {} : { params: requestParams }),
        };
        return new Promise((resolve, reject) => {
            const entry = {
                resolve,
                reject,
                timeoutMs: options.timeoutMs ?? this.requestTimeoutMs(),
                timer: undefined,
                signal: options.signal,
                // The spec forbids cancelling `initialize`.
                onAbort: () => this.cancelPending(id, new McpAbortError(), method !== "initialize", String(options.signal?.reason ?? "Aborted")),
                sendController: new AbortController(),
                cancellable: method !== "initialize",
                onProgress: options.onProgress,
                progressToken,
            };
            this.pending.set(id, entry);
            if (progressToken !== undefined)
                this.progressRequests.set(progressToken, id);
            options.signal?.addEventListener("abort", entry.onAbort, { once: true });
            this.armTimeout(id, entry);
            transport
                .send(message, { signal: entry.sendController.signal, ...(headers === undefined ? {} : { headers }) })
                .catch((error) => this.cancelPending(id, error, false));
        });
    }
    async notifyInternal(method, params, allowConnecting) {
        await this.requireTransport(allowConnecting).send({
            jsonrpc: "2.0",
            method,
            ...(params === undefined ? {} : { params }),
        });
    }
    requireTransport(allowConnecting) {
        if (this.transport && (this.state === "connected" || (allowConnecting && this.state === "connecting"))) {
            return this.transport;
        }
        throw new McpConnectionClosedError(`MCP client is ${this.state}`);
    }
    handleMessage(message) {
        if (isJsonRpcResponse(message)) {
            this.handleResponse(message);
            return;
        }
        if (isJsonRpcRequest(message)) {
            void this.handleRequest(message);
            return;
        }
        if (isJsonRpcNotification(message)) {
            this.handleNotification(message.method, message.params);
            return;
        }
        this.emitError(new McpError(JSON_RPC_ERROR_CODES.invalidRequest, "Received invalid JSON-RPC message"));
    }
    handleResponse(message) {
        const id = normalizeOwnRequestId(message.id);
        const entry = this.pending.get(id);
        if (!entry) {
            this.emitError(new Error(`Received response for unknown MCP request ${String(message.id)}`));
            return;
        }
        this.removePending(id, entry);
        if ("error" in message)
            entry.reject(new McpError(message.error.code, message.error.message, message.error.data));
        else
            entry.resolve(message.result);
    }
    async handleRequest(message) {
        const transport = this.transport;
        if (!transport)
            return;
        const handler = this.requestHandlers.get(message.method);
        if (!handler) {
            await transport
                .send({
                jsonrpc: "2.0",
                id: message.id,
                error: { code: JSON_RPC_ERROR_CODES.methodNotFound, message: `Method not found: ${message.method}` },
            })
                .catch((error) => this.emitError(error));
            return;
        }
        const controller = new AbortController();
        this.incoming.set(message.id, controller);
        try {
            const result = await handler(message.params, { signal: controller.signal });
            await transport.send({ jsonrpc: "2.0", id: message.id, result: result ?? {} });
        }
        catch (error) {
            const responseError = error instanceof McpError
                ? { code: error.code, message: error.message, data: error.data }
                : { code: JSON_RPC_ERROR_CODES.internalError, message: toError(error).message };
            await transport
                .send({ jsonrpc: "2.0", id: message.id, error: responseError })
                .catch((sendError) => this.emitError(sendError));
        }
        finally {
            this.incoming.delete(message.id);
        }
    }
    handleNotification(method, params) {
        if (method === "notifications/progress")
            this.handleProgress(params);
        else if (method === "notifications/cancelled")
            this.handleCancelled(params);
        else if (method === "notifications/subscriptions/acknowledged")
            this.subscriptionOf(params)?.acknowledge(readSubscriptionFilter(params));
        for (const listener of this.notificationListeners.get(method) ?? []) {
            try {
                listener(params);
            }
            catch (error) {
                this.emitError(error);
            }
        }
    }
    handleProgress(params) {
        if (!isObject(params) || !isJsonRpcId(params.progressToken) || typeof params.progress !== "number")
            return;
        const requestId = this.progressRequests.get(normalizeOwnRequestId(params.progressToken));
        const entry = requestId === undefined ? undefined : this.pending.get(requestId);
        if (requestId === undefined || !entry)
            return;
        this.armTimeout(requestId, entry);
        try {
            entry.onProgress?.(params);
        }
        catch (error) {
            this.emitError(error);
        }
    }
    /** Servers cancel requests they sent, and on the stateless revision end subscriptions this way. */
    handleCancelled(params) {
        if (!isObject(params) || !isJsonRpcId(params.requestId))
            return;
        this.incoming.get(params.requestId)?.abort(params.reason);
        this.subscriptions.get(normalizeOwnRequestId(params.requestId))?.end();
    }
    subscriptionOf(params) {
        const id = subscriptionIdOf(params);
        return isJsonRpcId(id) ? this.subscriptions.get(normalizeOwnRequestId(id)) : undefined;
    }
    armTimeout(id, entry) {
        if (entry.timer)
            clearTimeout(entry.timer);
        if (!Number.isFinite(entry.timeoutMs) || entry.timeoutMs <= 0)
            return;
        entry.timer = setTimeout(() => {
            this.cancelPending(id, new McpTimeoutError(entry.timeoutMs), entry.cancellable, "Request timed out");
        }, entry.timeoutMs);
    }
    cancelPending(id, error, notifyServer, reason) {
        const entry = this.pending.get(id);
        if (!entry)
            return;
        this.removePending(id, entry);
        entry.reject(error);
        if (notifyServer && this.transport) {
            void this.transport
                .send({
                jsonrpc: "2.0",
                method: "notifications/cancelled",
                params: { requestId: id, ...(reason ? { reason } : {}) },
            })
                .catch((sendError) => this.emitError(sendError));
        }
    }
    removePending(id, entry) {
        this.pending.delete(id);
        if (entry.timer)
            clearTimeout(entry.timer);
        if (entry.progressToken !== undefined)
            this.progressRequests.delete(entry.progressToken);
        entry.signal?.removeEventListener("abort", entry.onAbort);
        entry.sendController.abort();
    }
    rejectPending(error) {
        for (const [id, entry] of this.pending) {
            this.removePending(id, entry);
            entry.reject(error);
        }
    }
    handleTransportClose() {
        this.markClosed(new McpConnectionClosedError());
    }
    /** Idempotent: rejects in-flight requests, aborts server requests we are serving, and flips the state. */
    markClosed(error) {
        const wasClosed = this.state === "closed";
        this.state = "closed";
        this.rejectPending(error);
        for (const controller of this.incoming.values())
            controller.abort(error);
        this.incoming.clear();
        if (wasClosed)
            return;
        for (const listener of [...this.closeListeners]) {
            try {
                listener();
            }
            catch (listenerError) {
                this.emitError(listenerError);
            }
        }
    }
    emitError(error) {
        const normalized = toError(error);
        for (const listener of this.errorListeners)
            listener(normalized);
    }
    disposeTransportListeners() {
        for (const dispose of this.disposers.splice(0))
            dispose();
    }
}
//# sourceMappingURL=client.js.map