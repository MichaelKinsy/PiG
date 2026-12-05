import { modelFetchCallbacks } from "./model-fetch.mjs";
import { withFileMutationQueue } from "./shims/file-mutation-queue-bridge.mjs";
import { AutocompleteRuntime } from "./autocomplete.mjs";
import { dispatchFacet, dispatchFacetSync, hasFacetBridge } from "./facet-bridge.mjs";
import { syncTerminalGeometry } from "./terminal-geometry.mjs";
import { mountedOverlayHandle, overlayFocusTarget } from "./overlay-handle.mjs";
import { disposeIndependentSessions } from "./independent-session-owner.mjs";
import { dispatchNativeProvider, nativeDeclaration } from "./native-provider.mjs";
import { dispatchProviderObjectSync, dispatchProviderObjectCallback, refreshModelsContext, remoteProvider } from "./provider-object.mjs";
import { isWaiting, ProviderSocket, setProviderSocketsRef, shareDecodedFrames } from "./provider-socket.mjs";
import { diagnose } from "./diagnostic.mjs";
import { constants as bufferConstants } from "node:buffer";
import { MessageChannel } from "node:worker_threads";
import net from "node:net";
import { closeSync, openSync, readSync } from "node:fs";
import { basename } from "node:path";
import { AsyncLocalStorage } from "node:async_hooks";
import { randomUUID } from "node:crypto";
import { inspect, isDeepStrictEqual } from "node:util";
import { runtimeRequire as requireModule } from "./runtime-modules.mjs";
import { stringWidget } from "./widget-component.mjs";
import { installTimerOrigin, originKind, originToolCallId, outsideTimer, setHandlersRunning, setTimerDefer, setToolCallIdSource } from "./timer-origin.mjs";
import { currentRuntime, runWithRuntime, setRuntime } from "./state.mjs";
import { getKeybindings, KeybindingsManager, setKeybindings } from "./shims/pi-dist/pi-tui/keybindings.js";
import { EditorComponentHost } from "./editor-component.mjs";
import { setCapabilities as setTerminalCapabilities } from "./shims/pi-dist/pi-tui/terminal-image.js";
import { loadAllHighlightLanguages } from "./shims/syntax-highlight.mjs";
// The timers of node:timers are not the globals installTimerOrigin wraps: the runtime's own delays are no extension timer.
import { clearTimeout as rawClearTimeout, setImmediate as rawSetImmediate, setTimeout as rawSetTimeout } from "node:timers";
import { themeFromPalette, wireColors } from "./theme-palette.mjs";
import { Chalk } from "./shims/chalk/source/index.js";
import { classifierErrorResult, imageErrorResult } from "./shims/pi-dist/pi-ai/utils/model-operations.js";
import { backgroundAnsi, foregroundAnsi, parseColor, styleTextWithAnsi } from "./shims/pi-dist/pi-tui/colors.js";
import { initTheme, setThemeInstance } from "./shims/pi-dist/pi-coding-agent/modes/interactive/theme/theme.js";
import { createExtensionRuntime } from "./shims/pi-dist/pi-coding-agent/core/extensions/loader.js";
import { installCloneHooks, installTestCollect, Realm } from "./xref.mjs";
import { SharedBus } from "./event-bus.mjs";
import { deriveView, surfaceTheme, VIEW_THEME_TOKENS } from "./view-walk.mjs";
import { dispatchComponentMouse, dispatchOverlayMouse, mouseRegions, takesMouse } from "./mouse.mjs";
import { EventReplicas } from "./event-stream.mjs";

installTimerOrigin();
setToolCallIdSource(() => {
  for (const runtime of liveRuntimes) {
    const toolCallId = runtime.requestContext.getStore()?.toolCallId;
    if (toolCallId !== undefined) return toolCallId;
  }
  return undefined;
});
setHandlersRunning(() => {
  for (const runtime of liveRuntimes) {
    for (const request of runtime.requestRecords.values()) {
      if (!request.settled) return true;
    }
  }
  return false;
});

// Pi hands every extension one shared event bus (resource-loader.ts creates
// one per loader and passes it to each extension). Every Node realm of this
// Host shares it: this process's listeners stay in its own heap, and
// payloads cross to other realms by reference (xref.mjs).
const liveRuntimes = new Set();

// pig additive (D20): the last step of the highlight.js load (shims/syntax-highlight.mjs: the first load of Pi's highlighter and its registration pass) holds this thread for tens of milliseconds. Pi starts it once the startup transcript is rendered (interactive-mode.ts init: renderInitialMessages, then loadAllHighlightLanguages); the host renders that transcript through requests to this process, which the pass would keep waiting. So the pass starts only while no host request is being handled or waits to be read, and once one has been answered or, when the host asks nothing, idleDelay after the grammars were imported: an extension the host never asks still gets every language. maxWait after the grammars were imported the pass starts whatever is outstanding, so requests that leave no gap cannot keep the languages away.
export class HighlightLoadGate {
  constructor(outstanding, { idleDelay = 250, maxWait = 2000, setTimer = rawSetTimeout, clearTimer = rawClearTimeout, defer = rawSetImmediate } = {}) {
    this.outstanding = outstanding;
    this.idleDelay = idleDelay;
    this.maxWait = maxWait;
    this.setTimer = setTimer;
    this.clearTimer = clearTimer;
    this.defer = defer;
    this.answered = false;
    this.idle = false;
    this.checking = false;
  }

  // wait resolves when the pass may start. The first call starts the two delays.
  wait() {
    this.waiting ??= new Promise((resolve) => {
      this.open = resolve;
      this.timers = [
        this.setTimer(() => {
          this.idle = true;
          this.check();
        }, this.idleDelay),
        this.setTimer(() => this.release(), this.maxWait),
      ];
      // The delays are no work of their own: they do not keep the process alive.
      for (const timer of this.timers) timer?.unref?.();
      this.check();
    });
    return this.waiting;
  }

  // requestAnswered tells the gate that the handling of a host request ended.
  requestAnswered() {
    this.answered = true;
    this.check();
  }

  // check opens the gate a turn later if nothing is outstanding then: a request the host wrote behind the answered one has been read by that turn.
  check() {
    if (!this.open || this.checking) return;
    this.checking = true;
    this.defer(() => {
      this.checking = false;
      if ((this.answered || this.idle) && !this.outstanding()) this.release();
    });
  }

  release() {
    if (!this.open) return;
    for (const timer of this.timers) this.clearTimer(timer);
    const open = this.open;
    this.open = undefined;
    open();
  }
}

// hostRequestOutstanding reports whether a runtime of this process handles a host request or holds one it has not read.
function hostRequestOutstanding() {
  const request = (env) => env.type === "request";
  for (const runtime of liveRuntimes) {
    if (runtime.requestRecords.size > 0 || runtime.conn?.queue.some(request) || runtime.conn?.held.some(request)) return true;
  }
  return false;
}

// One load serves every runtime of the process, so one gate does.
export const highlightLoadGate = new HighlightLoadGate(hostRequestOutstanding);

// siblingToolPending reports whether a tool call of group is still running in this process: its handler has not returned, so it may await real work, and Pi's loop turns while it does. pig additive (D232): a member with a group counts only its own Host's tools, because another session's tool is no sibling of its session; a group-less member counts the whole process, as before.
function siblingToolPending(group) {
  for (const runtime of liveRuntimes) {
    if (group && runtime.group !== group) continue;
    for (const request of runtime.requestRecords.values()) {
      if (request.toolCall && !request.settled) return true;
    }
  }
  return false;
}
const xrefRealm = new Realm(() => {
  const preferred = currentRuntime();
  // pig additive (D232): a payload crosses to a connection of the requesting runtime's group before any other, and never to another group's when the requester has a group; a group-less process keeps the unfiltered order.
  if (preferred && preferred.group !== "") {
    for (const runtime of [preferred, ...liveRuntimes]) {
      if (runtime.group !== preferred.group) continue;
      const connection = runtime.connection();
      if (connection && !connection.closed) return runtime.xrefTransport;
    }
    return undefined;
  }
  const first = preferred?.connection();
  if (first && !first.closed) return preferred.xrefTransport;
  for (const runtime of liveRuntimes) {
    const connection = runtime.connection();
    if (connection && !connection.closed) return runtime.xrefTransport;
  }
  return undefined;
});
installCloneHooks(xrefRealm);
installTestCollect(xrefRealm);
xrefRealm.messages = { numberOf: messageNumber, resolve: resolveMessage };
const sharedBus = new SharedBus(xrefRealm, process.env.PIG_EVENT_BUS === "routed");
// pig additive (D232): a runtime that belongs to a group keeps that group's own bus, so pi.events of one Host's session never reach another's instance in this process; the group-less runtime keeps the process-wide bus.
const groupBuses = new Map();
function busFor(group) {
  if (!group) return sharedBus;
  let bus = groupBuses.get(group);
  if (!bus) {
    bus = new SharedBus(xrefRealm, process.env.PIG_EVENT_BUS === "routed");
    groupBuses.set(group, bus);
  }
  return bus;
}
const XREF_REQUESTS = new Set(["xref.op", "events.dispatch", "events.migrate"]);
// Emissions whose foreign listener prefix ran while this process was idle. Pi runs such a listener's continuations only after the emitter's synchronous run, so this process waits for the emitter's first microtask (events.proceed) before its own microtasks run.
const lockstep = new Set();
// The host sends each model registry publication to every member of a cell. Its handler only reads the snapshot, and applyModelRegistryState copies what an extension can reach, so the members share one decoded publication.
shareDecodedFrames((envelope) => envelope?.type === "notify" && envelope.notify?.method === "model_registry_update");

// Marks the renderers of a definition from Pi's create<Tool>ToolDefinition
// (shims/builtin-tools.mjs): the host draws those halves with its built-in
// renderers for the named tool.
const builtInToolRenderer = Symbol.for("pig.builtInToolRenderer");

// A host call the runtime cancels (its parent request was cancelled, or its connection closed on shutdown, reload or session replacement) rejects with an error made here. Pi never rejects a host call that way: its calls are in-process and outlive the command that started them (interactive-mode.ts showExtensionCustom 2858-2940 settles only through done() or a factory failure). An extension that dropped the call's promise, as pi-mcp-adapter drops ctx.ui.custom's, owns nothing that can observe this rejection, so it must not end the process, which a packed cell shares with the successor generation of a reload. Every other unhandled rejection keeps Node's default (lib/internal/process/promises.js, --unhandled-rejections=throw): an extension listener handles it, and with none it raises as an uncaught exception, as in Pi, whose process the extension shares.
const hostCancellations = new WeakSet();

function hostCancelled(message) {
  const error = new Error(message);
  hostCancellations.add(error);
  return error;
}

// A run that ends because the host closed its connection (normal exit, reload, replacement) is a shutdown, not a runtime failure.
export function isHostCancellation(error) {
  return hostCancellations.has(error);
}

// A host call the host answered with an error: it ran the call and refused it, so the call took no effect. A caller that showed the effect ahead of the answer (RuntimeSessionManager.appendCustomEntry) takes it back. A cancelled call (isHostCancellation) has no answer, and whether it took effect is unknown.
const hostRejections = new WeakSet();

export function isHostRejection(error) {
  return hostRejections.has(error);
}

process.on("unhandledRejection", (reason) => {
  if (hostCancellations.has(reason)) return;
  // Node raises only when no listener handles the event; this listener is registered before any extension loads.
  if (process.listenerCount("unhandledRejection") > 1) return;
  // Node's isErrorLike: an object with its own stack is raised as is.
  if (typeof reason === "object" && reason !== null && Object.hasOwn(reason, "stack")) throw reason;
  const error = new Error(`This error originated either by throwing inside of an async function without a catch block, or by rejecting a promise which was not handled with .catch(). The promise rejected with the reason "${inspect(reason)}".`);
  error.code = "ERR_UNHANDLED_REJECTION";
  throw error;
});

const USER_BLOCKING_CALLS = new Set(["ui.select", "ui.confirm", "ui.input", "ui.editor", "ui.custom"]);
// A request's controller aborts its signal. An ordinary cancel also ends the request's host calls; a signal-only cancel (session_before_compact, session_before_tree: Pi's abort fires event.signal and nothing else) does not, and its handler's host calls, pending and later, are answered. signalOnly marks a controller whose only abort was that one; a later ordinary cancel clears it.
function abortSignalOnly(controller, reason) {
  if (!controller) return;
  if (!controller.signal.aborted) controller.signalOnly = true;
  controller.abort(reason);
}
function cancelsHostCalls(controller) {
  return controller?.signal.aborted === true && controller.signalOnly !== true;
}
const MAX_FRAME_SIZE = 128 * 1024 * 1024;
// A process keeps this many of the message objects its events carried (messageObjects), and this many message entries the host named that no log it holds has shown yet (Runtime.entrySeqs).
const MESSAGE_OBJECT_LIMIT = 128;
const MESSAGE_ENTRY_LIMIT = 256;

// Pi hands one object to every payload that holds a message: message_end's message is the object agent-session.ts appendMessage stores in the session entry, message_start (system, user, toolResult), turn_end and agent_end carry it too, and extensions of one process share it. The host numbers each message (RequestPayload.message_seqs) and names the entry that persisted it (SessionStatePayload.messageEntries), and this table, one per process so the extensions packed in a cell share it, holds the object the first event gave for each number. The newest message_end handlers hold the object the entry shows.
const messageObjects = new Map(); // number -> { object, hostValue }: the object and the JSON of the value the host last sent for it
// The session the process holds message objects of. The first runtime to see another session id drops the table (the numbers never repeat, so no later number finds an old object, and the old messages become collectable, as Pi's WeakMap of them is); the other runtimes of the process then see the id the table is already for.
let messageObjectsSession = "";

// replaceMessageInPlace makes target hold the members of source and no others, as agent-session.ts _replaceMessageInPlace overwrites the object a message_end replacement replaces.
function replaceMessageInPlace(target, source) {
  if (target === source) return;
  for (const key of Object.keys(target)) delete target[key];
  Object.assign(target, source);
}

// eventEditMessages are the message objects of an event a handler may edit in place, by the position the reply names them at (_pigEventEdits): message_end has one. The reply is about these objects, so a handler that assigns another message to the event changes nothing, as in Pi (the event is made for each handler).
function eventEditMessages(name, event) {
  if (name === "message_start" || name === "message_end") return [event.message];
  if (name === "agent_end") return Array.isArray(event.messages) ? event.messages : [];
  if (name === "turn_end") return [event.message, ...(Array.isArray(event.toolResults) ? event.toolResults : [])];
  return [];
}

// snapshotEventMessages is the JSON text of each message as the handler received it, or undefined for a value that is no object.
function snapshotEventMessages(messages) {
  return messages.map((message) => (message && typeof message === "object" ? JSON.stringify(message) : undefined));
}

// eventMessageEdits names the messages whose JSON text the handler changed, with the message as it left it, or is undefined when it changed none.
function eventMessageEdits(messages, before) {
  const edits = [];
  for (let at = 0; at < messages.length; at++) {
    if (before[at] !== undefined && JSON.stringify(messages[at]) !== before[at]) edits.push({ at, message: messages[at] });
  }
  return edits.length > 0 ? edits : undefined;
}

// MEMBER_EVENTS are the events whose own members a handler may assign, reassign or delete for the later handlers of the dispatch: Pi hands every handler of an emit the one event object (runner.ts emit).
const MEMBER_EVENTS = new Set(["message_start", "message_update", "turn_start", "agent_start", "agent_end"]);

// eventMemberEdits names the members the handler left different from the ones it received, as the second form of the reply's entries: {member, value} for one it added or whose value is another object or primitive (identity), {member, deleted: true} for one it deleted or set to undefined. It is undefined when the handler changed none. The event is the handler's own copy of the payload, so a member another handler left is already in `before`.
function eventMemberEdits(event, before) {
  let edits;
  for (const name of Object.keys(before)) {
    if (!Object.hasOwn(event, name)) (edits ??= []).push({ member: name, deleted: true });
    else if (event[name] !== before[name]) (edits ??= []).push(memberEdit(name, event[name]));
  }
  for (const name of Object.keys(event)) {
    if (!Object.hasOwn(before, name)) (edits ??= []).push(memberEdit(name, event[name]));
  }
  return edits;
}

function memberEdit(name, value) {
  return JSON.stringify(value) === undefined ? { member: name, deleted: true } : { member: name, value };
}

// messageNumbers is the number the host gave each message object this process holds: an object that crosses to another process (pi.events, xref) names its message by it, and the receiving process resolves the number to its own object (resolveMessage), so the message is === the receiver's own payload message, as in Pi's one realm.
const messageNumbers = new WeakMap();

// pig divergence (D541): only a process that holds the message resolves it; one that does not gets a proxy to the sender's object, and an edit made later to one process's object is not made to the other's.
function messageNumber(object) {
  return messageNumbers.get(object);
}

function resolveMessage(seq) {
  return messageObjects.get(seq)?.object;
}

// applyHostValue records value as the one the host last sent for held, and makes the held object hold it when it is another value. The same members in another order (an entry's JSON against an event payload's) are the same value, and an edit a handler made to the object since stays: it is the handler's own, and a payload that carries the host's value again does not undo it.
function applyHostValue(held, value) {
  const text = JSON.stringify(value);
  if (text === held.hostValue) return;
  const previous = JSON.parse(held.hostValue);
  held.hostValue = text;
  if (isDeepStrictEqual(previous, value)) return;
  if (value !== held.object && !isDeepStrictEqual(held.object, value)) replaceMessageInPlace(held.object, value);
}

// sharedMessage is the object this process holds for the message the host numbered seq, which an event carries as message: the object an earlier event or the session entry gave it, made to hold the value the event carries, or message itself the first time. A message the host did not number, or one this process cannot tell from another, stays as it came.
function sharedMessage(seq, message) {
  if (!Number.isSafeInteger(seq) || seq <= 0 || !message || typeof message !== "object") return message;
  const held = messageObjects.get(seq);
  if (held === undefined) {
    messageObjects.set(seq, { object: message, hostValue: JSON.stringify(message) });
    messageNumbers.set(message, seq);
    if (messageObjects.size > MESSAGE_OBJECT_LIMIT) messageObjects.delete(messageObjects.keys().next().value);
    return message;
  }
  applyHostValue(held, message);
  return held.object;
}

// shareEventMessages gives the messages of a message_start, message_end, turn_end or agent_end event the objects this process holds for them, numbered by seqs in the order the event holds them: message_start and message_end have one, turn_end its message and then its tool results, agent_end its messages. An assistant message_start carries the partial message, which the host does not number.
function shareEventMessages(name, event, seqs) {
  if (name === "message_start" || name === "message_end") {
    event.message = sharedMessage(seqs[0], event.message);
  } else if (name === "turn_end") {
    event.message = sharedMessage(seqs[0], event.message);
    if (Array.isArray(event.toolResults)) {
      for (let i = 0; i < event.toolResults.length; i++) event.toolResults[i] = sharedMessage(seqs[1 + i], event.toolResults[i]);
    }
  } else if (name === "agent_end" && Array.isArray(event.messages)) {
    for (let i = 0; i < event.messages.length; i++) event.messages[i] = sharedMessage(seqs[i], event.messages[i]);
  }
}

const REMOTE_RENDER_INTERVAL_MS = 16;

function uuid(prefix = "c") {
  return `${prefix}${Math.random().toString(16).slice(2)}${Date.now().toString(16)}`;
}

// toolContent converts a tool result's content to the wire shape: a string
// stays a string, and upstream's (TextContent | ImageContent)[] passes through
// block by block, unchanged. Any other value becomes one text block of JSON.
function toolContent(content) {
  if (content == null) return "";
  if (typeof content === "string") return content;
  const items = Array.isArray(content) ? content : [content];
  return items.map((item) => {
    if (typeof item === "string") return { type: "text", text: item };
    if (item?.type === "text") return { type: "text", text: String(item.text ?? "") };
    if (item?.type === "image") return { type: "image", data: String(item.data ?? ""), mimeType: String(item.mimeType ?? "") };
    let text;
    try { text = JSON.stringify(item); } catch { text = String(item); }
    return { type: "text", text };
  });
}

function providerIDFromModel(model) {
  if (!model || typeof model !== "object") return "";
  if (typeof model.provider === "string") return model.provider;
  if (model.provider && typeof model.provider.id === "string") return model.provider.id;
  if (typeof model.id === "string" && model.id.includes("/")) return model.id.split("/", 1)[0];
  return "";
}

function modelIDFromModel(model) {
  if (!model || typeof model !== "object") return "";
  if (typeof model.modelId === "string") return model.modelId;
  if (typeof model.id !== "string") return "";
  const hasProvider = typeof model.provider === "string" || (model.provider && typeof model.provider.id === "string");
  if (hasProvider) return model.id;
  return model.id.includes("/") ? model.id.split("/").slice(1).join("/") : model.id;
}

function inferAPIForProvider(provider) {
  switch (provider) {
    case "anthropic": return "anthropic-messages";
    case "google": return "google-generative-ai";
    case "google-gemini-cli": return "google-gemini-cli";
    case "google-antigravity": return "google-gemini-cli";
    case "google-vertex": return "google-vertex";
    case "amazon-bedrock": return "bedrock-converse-stream";
    case "azure-openai": return "azure-openai-responses";
    case "openai-codex": return "openai-codex-responses";
    default: return "openai-responses";
  }
}

function modelRegistryKey(provider, modelId) {
  return `${provider}\u0000${modelId}`;
}

// virtual-models.ts: the api of a virtual model.
const VIRTUAL_MODEL_API = "pi-virtual";

// replaceProviderEntries returns entries (the catalog Map, or a list of models) with the models of provider name replaced by replacements, in the place of the provider's first entry, or last when it had none.
function replaceProviderEntries(entries, name, replacements) {
  if (entries instanceof Map) {
    const next = new Map();
    let placed = false;
    const place = () => {
      for (const model of replacements) next.set(modelRegistryKey(name, modelIDFromModel(model)), model);
      placed = true;
    };
    for (const [key, model] of entries) {
      if (model.provider !== name) next.set(key, model);
      else if (!placed) place();
    }
    if (!placed) place();
    return next;
  }
  const index = entries.findIndex((model) => model.provider === name);
  const kept = entries.filter((model) => model.provider !== name);
  kept.splice(index < 0 ? kept.length : index, 0, ...replacements);
  return kept;
}

// models.ts EXTENDED_THINKING_LEVELS, getSupportedThinkingLevels and clampThinkingLevel; defaults.ts THINKING_LEVEL_OPTIONS.
const THINKING_LEVELS = ["off", "minimal", "low", "medium", "high", "xhigh", "max"];

function supportedThinkingLevels(model) {
  if (!model.reasoning) return ["off"];
  return THINKING_LEVELS.filter((level) => {
    const mapped = model.thinkingLevelMap?.[level];
    if (mapped === null) return false;
    if (level === "xhigh" || level === "max") return mapped !== undefined;
    return true;
  });
}

// agent-session.ts setThinkingLevel: the level the session adopts for a requested one.
function effectiveThinkingLevel(model, level) {
  if (!model) return THINKING_LEVELS.includes(level) ? level : "off";
  const available = supportedThinkingLevels(model);
  if (available.includes(level)) return level;
  const requested = THINKING_LEVELS.indexOf(level);
  if (requested === -1) return available[0] ?? "off";
  for (let i = requested; i < THINKING_LEVELS.length; i++) if (available.includes(THINKING_LEVELS[i])) return THINKING_LEVELS[i];
  for (let i = requested - 1; i >= 0; i--) if (available.includes(THINKING_LEVELS[i])) return THINKING_LEVELS[i];
  return available[0] ?? "off";
}

// normalizeModel returns the model object an extension reads. The host sends Pi's model object (extension.ModelObject), which
// already has id, provider, name and api, so spreading it keeps its members and their order; a model the host only names gets
// them filled in. No member Pi's object lacks is added (runner.ts:609 hands extensions the runtime's model object).
function normalizeModel(model) {
  if (!model || typeof model !== "object") return undefined;
  const provider = providerIDFromModel(model);
  const modelId = modelIDFromModel(model);
  if (!provider && !modelId) return undefined;
  return {
    ...model,
    id: modelId,
    provider,
    name: model.name ?? model.displayName ?? modelId,
    api: model.api ?? inferAPIForProvider(provider),
  };
}

// catalogOf returns a registry snapshot's catalog: each model's normalized form under its registry key, in the order the runtime has always kept them (a key keeps its first position and takes its last model). The members of a cell receive one decoded snapshot (shareDecodedFrames below), so the catalog is built once per snapshot, and each member reads its own copy of a model (Runtime.modelFor) as an isolated extension holds its own.
const catalogs = new WeakMap();
const emptyCatalog = new Map();
function catalogOf(models) {
  if (!Array.isArray(models)) return emptyCatalog;
  let catalog = catalogs.get(models);
  if (catalog) return catalog;
  catalog = new Map();
  for (const raw of models) {
    const model = normalizeModel(raw);
    if (!model) continue;
    const provider = providerIDFromModel(model);
    const modelId = modelIDFromModel(model);
    if (provider && modelId) catalog.set(modelRegistryKey(provider, modelId), model);
  }
  catalogs.set(models, catalog);
  return catalog;
}

// The encoding a reply to a context event would carry for messages, or undefined when they do not encode: the reply then carries the list.
function contextMessagesEncoding(messages) {
  try {
    return JSON.stringify(messages);
  } catch {
    return undefined;
  }
}

// Pi's session projection and builtin provider modules load on first use:
// most extensions never read them, and loading them costs every extension
// process startup time. require() of an ES module is synchronous, as the
// ctx.sessionManager and ctx.modelRegistry reads that need them are.
let piSessionModule;
// The registerTool calls of this process still waiting for the host, and its setActiveTools calls the host has not finished, in every
// runtime it serves: the host asks each extension's prepareLoadout hooks before it finishes either (Connection.nestedRequest).
let registerToolWaits = 0;
let setActiveToolsInFlight = 0;
function piSession() {
  piSessionModule ??= requireModule("./shims/pi-dist/pi-coding-agent/core/session-manager.js");
  return piSessionModule;
}
function piProviderComposer() {
  return requireModule("./shims/pi-dist/pi-coding-agent/core/provider-composer.js");
}
// Renderers get the host's keyText and keyHint (Pi 9376c8d1, #4748) on the tool render context and the message and entry options. They load with the first render, not at startup: the module draws in pi-tui's bundle.
function piKeybindingHints() {
  return requireModule("./shims/pi-dist/pi-coding-agent/modes/interactive/components/keybinding-hints.js");
}
function piVirtualModels() {
  return requireModule("./shims/pi-dist/pi-coding-agent/core/virtual-models.js");
}
let piBuiltinProviderMap;
function piBuiltinProvider(id) {
  piBuiltinProviderMap ??= new Map(requireModule("./shims/pi-dist/pi-ai/sdk-bundle/providers.js").builtinProviders().map((provider) => [provider.id, provider]));
  return piBuiltinProviderMap.get(id);
}

// Upstream SessionManager's generateId: 8 hex characters, unique among the
// log's ids, else a full UUID.
function generateEntryId(byId) {
  for (let i = 0; i < 100; i++) {
    const id = randomUUID().slice(0, 8);
    if (!byId.has(id)) return id;
  }
  return randomUUID();
}

// indexSessionEntry adds one log entry to upstream's byId, labelsById and labelTimestampsById.
function indexSessionEntry(index, entry) {
  if (!entry || entry.type === "session") return;
  index.byId.set(entry.id, entry);
  if (entry.type !== "label") return;
  if (entry.label) {
    index.labelsById.set(entry.targetId, entry.label);
    index.labelTimestampsById.set(entry.targetId, entry.timestamp);
  } else {
    index.labelsById.delete(entry.targetId);
    index.labelTimestampsById.delete(entry.targetId);
  }
}

// 0.3.0: replaced by Pi runner wiring
// ctx.sessionManager: upstream hands extensions its SessionManager, typed as
// ReadonlySessionManager (session-manager.ts). The reads answer from the
// session log the host replicates into this process, through Pi's own
// projection code (pi-dist session-manager.js) and line-for-line ports of the
// SessionManager methods over it. The header facts (cwd, session directory,
// persistence, header) arrive with the host's state pushes.
class RuntimeSessionManager {
  constructor(runtime) { this.runtime = runtime; }

  // _entries is the replicated log followed by the entries appendCustomEntry
  // appended that the host has not yet sent back, so a read sees an append at
  // once, as upstream's in-process log does. The host's log is the truth: an
  // appended entry stays only until the host sends it back (it then takes the
  // host's record) or refuses it (retractPending).
  _entries() {
    this.runtime.ensureSessionLog();
    const entries = this.runtime.state.session?.entries || [];
    const pending = this.runtime.pendingEntries;
    if (pending.length === 0) return entries;
    // The host confirms a pending entry only with a new replicated log, so while the log is unchanged an append only extends the view, as upstream's appendCustomEntry only pushes onto its log.
    const view = this._view;
    if (view && view.base === entries && view.baseLength === entries.length && view.pending === pending) {
      for (let i = view.pendingLength; i < pending.length; i++) view.entries.push(pending[i]);
      view.pendingLength = pending.length;
      return view.entries;
    }
    const replicated = new Map();
    entries.forEach((entry, index) => replicated.set(entry?.id, index));
    const unconfirmed = [];
    let collided = false;
    for (const entry of pending) {
      const index = replicated.get(entry.id);
      const hosted = index === undefined ? undefined : entries[index];
      if (hosted === undefined) {
        unconfirmed.push(entry);
        continue;
      }
      // A record of another kind under the id is not this entry: the host refuses an id its log holds, and the refusal retracts an append. The entries adoptHostLeafEntry adds (a label, a session name, a custom message) are the host's own records, so their copies match.
      if (hosted.type !== entry.type || hosted.customType !== entry.customType) {
        collided = true;
        unconfirmed.push(entry);
        continue;
      }
      // The host's copy holds the same values, except that it links the entry to its own leaf when it appends it, not to the entry this process showed last (an append the host refused, a message it appended meanwhile). Keep the object the caller holds, as upstream's log holds the entry it returned, with the host's parent.
      entry.parentId = hosted.parentId;
      entries[index] = entry;
    }
    if (unconfirmed.length !== pending.length) {
      this.runtime.pendingEntries = unconfirmed;
      this.runtime.dropBranchCache();
    }
    if (unconfirmed.length === 0) {
      this._view = undefined;
      return entries;
    }
    const combined = entries.concat(unconfirmed);
    this._view = { base: entries, baseLength: entries.length, pending: this.runtime.pendingEntries, pendingLength: unconfirmed.length, entries: combined, collided };
    return combined;
  }

  // _index mirrors upstream's byId, labelsById and labelTimestampsById,
  // rebuilt when the log changes.
  _index() {
    const base = this.runtime.state.session?.entries;
    const entries = this._entries();
    const cached = this._cachedIndex;
    // The log only grows while it stays the same array, so an append indexes only the new entries.
    if (cached && cached.base === base && cached.entries === entries && cached.count <= entries.length) {
      for (let i = cached.count; i < entries.length; i++) indexSessionEntry(cached, entries[i]);
      cached.count = entries.length;
      return cached;
    }
    const index = { base, entries, count: entries.length, byId: new Map(), labelsById: new Map(), labelTimestampsById: new Map() };
    for (const entry of entries) indexSessionEntry(index, entry);
    this._cachedIndex = index;
    return index;
  }

  _info() { return this.runtime.state.session?.info ?? {}; }

  // An empty host leaf is a reset to the root, not the last stored entry.
  _leafId() {
    this._entries();
    const pending = this.runtime.pendingEntries;
    if (pending.length > 0) return pending[pending.length - 1].id;
    return this.runtime.state.session?.leafId || null;
  }

  isPersisted() { return this._info().persisted ?? Boolean(this.runtime.state.session?.sessionFile); }
  getCwd() { return this._info().cwd ?? this.runtime.contextValues.cwd; }
  getSessionDir() { return this._info().sessionDir ?? ""; }
  usesDefaultSessionDir() { return this._info().usesDefaultSessionDir === true; }
  getSessionId() { return this.runtime.state.session?.sessionId || ""; }
  getSessionFile() { return this.runtime.state.session?.sessionFile || undefined; }
  getSessionName() { return this.runtime.state.session?.sessionName?.trim() || undefined; }
  getLeafId() { return this._leafId(); }
  getLeafEntry() {
    const leafId = this._leafId();
    return leafId ? this._index().byId.get(leafId) : undefined;
  }
  getEntry(id) { return this._index().byId.get(id); }
  getChildren(parentId) {
    const children = [];
    for (const entry of this._index().byId.values()) {
      if (entry.parentId === parentId) children.push(entry);
    }
    return children;
  }
  getLabel(id) { return this._index().labelsById.get(id); }
  getBranch(fromId) {
    if (fromId === undefined && this.runtime.pendingEntries.length === 0) {
      // The first session read requests the log, whichever read it is.
      this._entries();
      return this.runtime.branchFromEntries();
    }
    const { byId } = this._index();
    const startId = fromId ?? this._leafId();
    const path = [];
    let current = startId ? byId.get(startId) : undefined;
    while (current) {
      path.push(current);
      current = current.parentId ? byId.get(current.parentId) : undefined;
    }
    path.reverse();
    return path;
  }
  buildContextEntries() {
    const { byId } = this._index();
    return piSession().buildContextEntries(this.getEntries(), this._leafId(), byId);
  }
  buildSessionProjection() {
    const { byId } = this._index();
    return piSession().buildSessionProjection(this.getEntries(), this._leafId(), byId);
  }
  buildSessionContext() {
    const { messages, thinkingLevel, model } = this.buildSessionProjection();
    return { messages, thinkingLevel, model };
  }
  getHeader() { return this._info().header ?? null; }
  getEntries() {
    return this._entries().filter((entry) => entry?.type !== "session");
  }
  getTree() {
    const { labelsById, labelTimestampsById } = this._index();
    const entries = this.getEntries();
    const nodeMap = new Map();
    const roots = [];
    for (const entry of entries) {
      const label = labelsById.get(entry.id);
      const labelTimestamp = labelTimestampsById.get(entry.id);
      nodeMap.set(entry.id, { entry, children: [], label, labelTimestamp });
    }
    for (const entry of entries) {
      const node = nodeMap.get(entry.id);
      if (entry.parentId === null || entry.parentId === entry.id) {
        roots.push(node);
      } else {
        const parent = nodeMap.get(entry.parentId);
        if (parent) parent.children.push(node);
        else roots.push(node);
      }
    }
    const stack = [...roots];
    while (stack.length > 0) {
      const node = stack.pop();
      node.children.sort((a, b) => new Date(a.entry.timestamp).getTime() - new Date(b.entry.timestamp).getTime());
      stack.push(...node.children);
    }
    return roots;
  }

  // appendCustomEntry is the write the host's session log takes from an
  // extension (upstream pi.appendEntry calls it). The id is generated here,
  // against the replicated log, so it returns synchronously as upstream's does.
  // event marks pi.appendEntry, after which the host emits entry_appended as upstream's runtime action does (agent-session.ts:3406-3411); a direct ctx.sessionManager.appendCustomEntry only writes the log.
  // Upstream's append cannot fail. Here the entry is shown before the host has appended it, so a host that answers with an error takes it back out.
  appendCustomEntry(customType, data, event = false) {
    const entry = {
      type: "custom",
      customType,
      data,
      id: generateEntryId(this._index().byId),
      parentId: this._leafId(),
      timestamp: new Date().toISOString(),
    };
    this.runtime.pendingEntries.push(entry);
    const direct = { id: entry.id, timestamp: entry.timestamp };
    if (event) direct.event = true;
    this.runtime.fireAndForget("appendEntry", { customType, data, direct }, () => this.retractPending(entry.id));
    return entry.id;
  }

  // retractPending removes the entry appendCustomEntry showed when the host refused to append it, and only that entry: the others in flight stay. The entries appended after it were linked to it here, so they take its parent, where the host links them when it appends them; the host's copy corrects any other parent when it arrives. An entry the replicated log already holds is the host's and stays.
  retractPending(id) {
    // Confirm what the replicated log holds first, so the refusal drops only what the host does not have.
    this._entries();
    const pending = this.runtime.pendingEntries;
    const at = pending.findIndex((entry) => entry.id === id);
    if (at < 0) return;
    const dropped = pending[at];
    for (let i = at + 1; i < pending.length; i++) {
      if (pending[i].parentId === dropped.id) pending[i].parentId = dropped.parentId;
    }
    pending.splice(at, 1);
    // The view and the id index follow the removal, so a refusal costs the entries in flight and not the log. A view that does not match, or one that sits beside a host record of the same id, is rebuilt by the next read.
    const view = this._view;
    const position = view === undefined ? -1 : view.baseLength + at;
    if (view === undefined || view.collided || view.pending !== pending || view.pendingLength !== pending.length + 1 || view.entries[position] !== dropped) {
      this._view = undefined;
      return;
    }
    view.entries.splice(position, 1);
    view.pendingLength = pending.length;
    const index = this._cachedIndex;
    if (index !== undefined && index.entries === view.entries && index.count > position) {
      index.count--;
      if (index.byId.get(dropped.id) === dropped) index.byId.delete(dropped.id);
    }
  }
}

// ReplacedSessionManager is the ReadonlySessionManager of a withSession context (types.ts:442, session-manager.ts:245-262). It reads the replacement Session through synchronous sessionRead host calls of the with_session request, which the host serves from the replacement Session.
class ReplacedSessionManager {
  constructor(runtime, parent) { this.runtime = runtime; this.parent = parent; }
  _read(method, args) { return this.runtime.conn.callSync("sessionRead", { method, args }, this.parent()); }
  _optional(method, args) { return this._read(method, args) ?? undefined; }
  getCwd() { return this._read("getCwd"); }
  getSessionDir() { return this._read("getSessionDir"); }
  getSessionId() { return this._read("getSessionId"); }
  getSessionFile() { return this._optional("getSessionFile"); }
  getSessionName() { return this._optional("getSessionName"); }
  getLeafId() { return this._read("getLeafId") ?? null; }
  getLeafEntry() { return this._optional("getLeafEntry"); }
  getEntry(id) { return this._optional("getEntry", { id }); }
  getLabel(id) { return this._optional("getLabel", { id }); }
  getBranch(fromId) { return this._read("getBranch", { fromId }) ?? []; }
  getHeader() { return this._read("getHeader") ?? null; }
  getEntries() { return this._read("getEntries") ?? []; }
  getTree() { return this._read("getTree") ?? []; }
  buildContextEntries() { return this._read("buildContextEntries") ?? []; }
  buildSessionProjection() { return this._read("buildSessionProjection"); }
}

// SetupSessionManager is the SessionManager of newSession's setup callback (types.ts:411, agent-session-runtime.ts:254-257): the reads of ReplacedSessionManager and the appends that seed the replacement Session. Each append is a synchronous sessionWrite host call of the setup request and returns the new entry's id, as Pi's do.
class SetupSessionManager extends ReplacedSessionManager {
  _write(method, args) { return this.runtime.conn.callSync("sessionWrite", { method, args }, this.parent()); }
  appendMessage(message) { return this._write("appendMessage", { message }); }
  appendCustomEntry(customType, data) { return this._write("appendCustomEntry", { customType, data }); }
  appendCustomMessageEntry(customType, content, display, details) { return this._write("appendCustomMessageEntry", { customType, content, display, details }); }
  appendSessionInfo(name) { return this._write("appendSessionInfo", { name }); }
  appendModelChange(provider, modelId) { return this._write("appendModelChange", { provider, modelId }); }
  appendThinkingLevelChange(thinkingLevel) { return this._write("appendThinkingLevelChange", { thinkingLevel }); }
  appendLabelChange(targetId, label) { return this._write("appendLabelChange", { targetId, label: label ?? null }); }
}

// 0.3.0: replaced by Pi runner wiring
// ctx.modelRegistry: upstream's ModelRegistry facade over the session's
// ModelRuntime (model-registry.ts). Its synchronous reads answer from the
// registry snapshot the host pushes (model_registry_update); refresh,
// getProviderAuth and request auth ask the host; registrations go to the host,
// which shares them with every extension as upstream's one runtime does.
class RuntimeModelRegistry {
  constructor(host) { this.host = host; }

  // model-registry.ts:48-52 keeps the ModelRuntime in a private field that createAgentSession's `modelRuntime` option takes: an extension that starts a nested Session shares the parent's auth and providers by passing `ctx.modelRegistry.runtime`.
  get runtime() {
    this.modelRuntime ??= new RuntimeModelRuntime(this);
    return this.modelRuntime;
  }

  _providerState(provider) { return ownEntry(this.host.registryState.providers, provider); }

  async refresh(options = {}) {
    const result = await this.host.call("refreshModelRegistry", {
      allowNetwork: options?.allowNetwork,
      providers: options?.providers,
      force: options?.force,
    });
    if (result?.state) this.host.applyModelRegistryState(result.state);
    const errors = new Map();
    for (const [provider, message] of Object.entries(result?.errors ?? {})) errors.set(provider, new Error(message));
    return { aborted: result?.aborted === true || options?.signal?.aborted === true, errors };
  }
  getError() { return this.host.registryState.error || undefined; }
  getAll() { return [...this.host.allModels().values()]; }
  getAvailable() { return this.getAll().filter((model) => {const state=this._providerState(model.provider);return state?.configured===true&&(!state.availableModelIds||state.availableModelIds.includes(model.id))}); }
  find(provider, modelId) {
    return this.host.getModel(provider, modelId);
  }
  // model-registry.ts:71-79,135-177. Chat models come from the registry snapshot's models and the others from its typedModels, in the host's order (model-registry.ts:145-161); getAvailableOfType and classify ask the host.
  findOfType(type, provider, modelId) { return this.getModelOfType(type, provider, modelId); }
  getModelsOfType(type, provider) {
    const typed = this.host.registryState.typedModels ?? [];
    return [...this.getAll(), ...typed].filter((model) => (model.type ?? "chat") === type && (provider === undefined || model.provider === provider));
  }
  async getAvailableOfType(type, provider, options) {
    return (await this.host.call("getAvailableOfType", { type, provider })) ?? [];
  }
  getModelOfType(type, provider, modelId) { return this.getModelsOfType(type, provider).find((model) => model.id === modelId); }
  // Never rejects: a failure, and an aborted request, are a result that names the model (model-registry.ts:168-177, model-runtime.ts:800-815). The result is aborted when the caller's signal aborted or, as in the Go, Rust and Python SDKs, when the calling request was cancelled.
  async classify(model, context, options) {
    const signal = options?.signal;
    const owner = this.host.requestContext.getStore();
    let onAbort;
    try {
      // The signal and any callback of the options cannot cross the process boundary.
      const { signal: _signal, ...rest } = options ?? {};
      const sent = options === undefined ? undefined : JSON.parse(JSON.stringify(rest));
      const aborted = new Promise((_, reject) => {
        const reason = () => reject(signal.reason ?? new Error("The operation was aborted"));
        if (signal?.aborted) reason();
        else if (signal) { onAbort = reason; signal.addEventListener("abort", onAbort, { once: true }); }
      });
      aborted.catch(() => {});
      const request = this.host.call("classify", { model, context, options: sent });
      return await (signal ? Promise.race([request, aborted]) : request);
    } catch (error) {
      return classifierErrorResult(model, error, signal?.aborted === true || owner?.controller?.signal.aborted === true);
    } finally {
      if (onAbort) signal.removeEventListener("abort", onAbort);
    }
  }
  // Never rejects: a failure, and an aborted request, are a result that names the model (model-registry.ts:181-188, model-runtime.ts:783-798). Like classify, the result is aborted when the caller's signal aborted or the calling request was cancelled.
  async generateImages(model, context, options) {
    const signal = options?.signal;
    const owner = this.host.requestContext.getStore();
    let onAbort;
    try {
      // The signal and any callback of the options cannot cross the process boundary.
      const { signal: _signal, ...rest } = options ?? {};
      const sent = options === undefined ? undefined : JSON.parse(JSON.stringify(rest));
      const aborted = new Promise((_, reject) => {
        const reason = () => reject(signal.reason ?? new Error("The operation was aborted"));
        if (signal?.aborted) reason();
        else if (signal) { onAbort = reason; signal.addEventListener("abort", onAbort, { once: true }); }
      });
      aborted.catch(() => {});
      const request = this.host.call("generateImages", { model, context, options: sent });
      return await (signal ? Promise.race([request, aborted]) : request);
    } catch (error) {
      return imageErrorResult(model, error, signal?.aborted === true || owner?.controller?.signal.aborted === true);
    } finally {
      if (onAbort) signal.removeEventListener("abort", onAbort);
    }
  }
  // model-registry.ts:211-213 and model-runtime.ts:955-963: the facade's registrations are the runtime's, and its route gets the request alone. pi.registerVirtualModel's route also gets a context (loader.ts:493-501).
  registerVirtualModel(definition) { this.host.registerVirtualModel(Object.assign(Object.create(definition), { route: (request) => definition.route(request) })); }
  unregisterVirtualModel(provider, id) { this.host.unregisterVirtualModel(provider, id); }
  hasConfiguredAuth(model) { return this._providerState(model?.provider)?.configured === true; }
  async getApiKeyAndHeaders(model) {
    return this.host.call("getModelAuth", { provider: providerIDFromModel(model), modelId: modelIDFromModel(model) });
  }
  getProviderAuthStatus(provider) {
    const status = this._providerState(provider)?.authStatus;
    return status ? { ...status } : { configured: false };
  }
  getProvider(provider) { return this.host.getRegistryProvider(provider); }
  stream(model, context, options = {}) {
    return this.host.startModelStream(model, context, options);
  }
  streamSimple(model, context, options = {}) {
    return this.host.startModelStream(model, context, options,true);
  }
  complete(model, context, options = {}) {
    return this.stream(model, context, options).result();
  }
  getProviderDisplayName(provider) { return this._providerState(provider)?.name ?? this.getProvider(provider)?.name ?? provider; }
  async getProviderAuth(provider) {
    return (await this.host.call("getProviderAuth", { provider })) ?? undefined;
  }
  async getApiKeyForProvider(provider) {
    try {
      return (await this.getProviderAuth(provider))?.auth.apiKey;
    } catch {
      return undefined;
    }
  }
  isUsingOAuth(model) { return this._providerState(model?.provider)?.usingOAuth === true; }
  registerProvider(providerOrName, config) {
    if (typeof providerOrName === "string") {
      if (!config) throw new Error("Provider config is required when registering by name");
      this.host.registerProvider(providerOrName, config);
      return;
    }
    this.host.registerNativeProvider(providerOrName);
  }
  unregisterProvider(providerName) { this.host.unregisterProvider(providerName); }
  getRegisteredProviderConfig(providerName) {
    const local = this.host.registeredProviderConfig(providerName);
    if (local) return local;
    const entry = this.host.registryState.registered?.find((candidate) => candidate.name === providerName);
    if (!entry?.config) return undefined;
    const foreign = this.host.foreignProviderConfig(providerName);
    if (foreign) return foreign;
    // pig divergence (D78): a registration from a native SDK author is snapshot data, not the author's live configuration object.
    return entry.config;
  }
  // Native Providers remain local when their owner shares the cell; other owners expose connection-bound method handles.
  getRegisteredNativeProvider(providerName) {
    const native = this.host.nativeProviderObjects.get(providerName)?.provider;
    if (native) return native;
    const declaration = this.host.registryState.registered?.find(entry => entry.name === providerName)?.native;
    return declaration ? remoteProvider(this.host, declaration, ModelEventStream) : undefined;
  }
  getRegisteredProviderIds() {
    return [...new Set([
      ...(this.host.registryState.registered ?? []).map((entry) => entry.name),
      ...(this.host.loadState === "active" ? this.host.providerConfigObjects.keys() : this.host.registeredProviderConfigs.keys()),
      ...this.host.nativeProviders.keys(),
    ])];
  }
}

// The ModelRuntime behind ctx.modelRegistry (model-runtime.ts), as far as an AgentSession built from it reads it (agent-session.ts, sdk.ts, model-resolver.ts). Like the registry facade it answers from the host's registry snapshot and asks the host for auth, availability, refresh and streaming, so a nested Session shares the parent's credentials and providers.
class RuntimeModelRuntime {
  constructor(registry) { this.registry = registry; }

  getModels(providerId) { return this.registry.getAll().filter((model) => providerId === undefined || model.provider === providerId); }
  getModel(providerId, modelId) { return this.registry.find(providerId, modelId); }
  // model-runtime.ts:759-762: a catalog chat model that is not virtual.
  getPhysicalModel(providerId, modelId) {
    const model = this.registry.find(providerId, modelId);
    // virtual-models.ts: a virtual catalog entry has API id "pi-virtual".
    return model && model.api !== "pi-virtual" ? model : undefined;
  }
  getAvailableSnapshot() { return this.registry.getAvailable(); }
  // model-runtime.ts:489-505: a provider's availability is checked live.
  async getAvailable(providerId) {
    if (providerId === undefined) return this.registry.getAvailable();
    return (await this.registry.getAvailableOfType("chat", providerId)).filter((model) => model.provider === providerId);
  }
  getError() { return this.registry.getError(); }
  refresh(options) { return this.registry.refresh(options); }
  getProvider(providerId) { return this.registry.getProvider(providerId); }
  getProviderAuthStatus(providerId) { return this.registry.getProviderAuthStatus(providerId); }
  getRegisteredProviderIds() { return this.registry.getRegisteredProviderIds(); }
  // model-runtime.ts:543-553: the configured and OAuth state are the snapshot's.
  isUsingOAuth(providerId) { return this.registry._providerState(providerId)?.usingOAuth === true; }
  hasConfiguredAuth(providerId) { return this.registry._providerState(providerId)?.configured === true; }
  // model-runtime.ts:310-312: the provider's credentials, or undefined when it has none.
  async checkAuth(providerId) { return this.registry.getProviderAuth(providerId); }
  // model-runtime.ts:369-385 getAuth(providerId | model): the model overload goes through the registry's request auth, whose "No API key" result is the absence of a resolution.
  async getAuth(providerOrModel) {
    if (typeof providerOrModel === "string") return this.registry.getProviderAuth(providerOrModel);
    const resolved = await this.registry.getApiKeyAndHeaders(providerOrModel);
    if (!resolved.ok) {
      if (resolved.error === `No API key found for "${providerOrModel.provider}"`) return undefined;
      throw new Error(resolved.error);
    }
    if (resolved.apiKey === undefined && resolved.headers === undefined) return undefined;
    return { auth: { apiKey: resolved.apiKey, headers: resolved.headers, ...(resolved.baseUrl ? { baseUrl: resolved.baseUrl } : {}) }, env: resolved.env };
  }
  stream(model, context, options) { return this.registry.stream(model, context, options); }
  streamSimple(model, context, options) { return this.registry.streamSimple(model, context, options); }
  complete(model, context, options) { return this.registry.complete(model, context, options); }
  completeSimple(model, context, options) { return this.registry.streamSimple(model, context, options).result(); }
  registerProvider(providerId, config) { this.registry.registerProvider(providerId, config); }
  registerNativeProvider(provider) { this.registry.registerProvider(provider); }
  unregisterProvider(providerId) { this.registry.unregisterProvider(providerId); }
  registerVirtualModel(definition) { this.registry.registerVirtualModel(definition); }
  unregisterVirtualModel(providerId, id) { this.registry.unregisterVirtualModel(providerId, id); }
  // model-runtime.ts:733-757: routes through the virtual models this Node process registered.
  async resolveModel(model, messages, options) {
    const name = `Virtual model ${model.provider}/${model.id}`;
    const virtual = this.registry.host.virtualModels.get(JSON.stringify([model.provider, model.id]));
    if (!virtual) throw new Error(`${name} is not registered by this extension; its route runs in the extension that registered it.`);
    const { failed, ...request } = options;
    // The Pi modules load on the first routing, not at startup.
    const { findLatestResponse } = await import("./shims/pi-dist/pi-coding-agent/core/virtual-models.js");
    const { clampThinkingLevel } = await import("./shims/pi-dist/pi-ai/sdk-bundle/index.js");
    const latest = findLatestResponse(messages);
    const previousModel = latest && this.getPhysicalModel(latest.provider, latest.model);
    const failedModel = failed && this.getPhysicalModel(failed.provider, failed.model);
    const route = await virtual.route({
      ...request,
      model,
      previous: previousModel && { model: previousModel, thinkingLevel: latest?.thinkingLevel },
      failed: failedModel && failed && { model: failedModel, thinkingLevel: failed.thinkingLevel, message: failed },
      messages,
    });
    const target = this.getPhysicalModel(route.model.provider, route.model.id);
    const routed = `${name} routed to ${route.model.provider}/${route.model.id}`;
    if (!target) throw new Error(`${routed}, which is not a physical model.`);
    if (!this.hasConfiguredAuth(target.provider)) throw new Error(`${routed}, which has no credentials.`);
    return { model: target, thinkingLevel: clampThinkingLevel(target, route.thinkingLevel), state: route.state };
  }
}

// The chalk ThemeShim draws modifiers with: whether they draw is the host's
// palette.modifiers (chalk's level for the host's stdout), not this pipe's.
const modifierChalk = new Chalk({ level: 1 });
export class ThemeShim {
  constructor() {
    this.foregrounds = {};
    this.backgrounds = {};
    // Upstream's bold, italic, underline, inverse and strikethrough are chalk
    // styles, which chalk drops when the host's stdout has no color support.
    this.modifiers = true;
    // The host resolves the appearance and the concrete colors with the palette (they depend on the terminal's reported colors, which this process cannot see). Before a palette there is none.
    this.appearance = undefined;
    this.sourceInfo = undefined;
    this.colors = Object.freeze({});
  }
  setPalette(palette = {}) {
    this.foregrounds = palette.foregrounds && typeof palette.foregrounds === "object" ? palette.foregrounds : {};
    this.backgrounds = palette.backgrounds && typeof palette.backgrounds === "object" ? palette.backgrounds : {};
    this.modifiers = palette.modifiers !== false;
    this.name = typeof palette.name === "string" ? palette.name : undefined;
    this.sourcePath = typeof palette.sourcePath === "string" && palette.sourcePath !== "" ? palette.sourcePath : undefined;
    // Theme.sourceInfo (theme.ts:188): where the resource loader found the theme, absent for a theme it did not load.
    this.sourceInfo = palette.sourceInfo && typeof palette.sourceInfo === "object" ? palette.sourceInfo : undefined;
    this.mode = palette.mode === "256color" ? "256color" : "truecolor";
    this.appearance = palette.appearance === "light" || palette.appearance === "dark" ? palette.appearance : undefined;
    this.colors = wireColors(palette.colors);
    this.tokenColorPalettes = undefined;
    setThemeInstance(this);
  }
  // withTokenColors runs fn with the given [token, "#rrggbb"] entries
  // overriding the palette, as the host derives a view's surface theme with
  // tui.Theme.WithTokenColors (D107 §13.3): each color escaped in the
  // palette's color mode, a faint token staying faint. The palette is
  // restored afterwards, unless fn installed another one.
  withTokenColors(entries, fn) {
    const saved = { foregrounds: this.foregrounds, backgrounds: this.backgrounds, colors: this.colors };
    const derived = this.tokenColorPalette(entries);
    Object.assign(this, derived);
    try {
      return fn();
    } finally {
      if (this.foregrounds === derived.foregrounds) Object.assign(this, saved);
    }
  }
  // tokenColorPalette is the overridden palette, kept per override so a
  // steady surface reuses one palette (the view walk caches by its identity).
  tokenColorPalette(entries) {
    const key = JSON.stringify(entries);
    this.tokenColorPalettes ??= new Map();
    let derived = this.tokenColorPalettes.get(key);
    if (derived) return derived;
    const mode = this.getColorMode();
    const foregrounds = { ...this.foregrounds };
    const backgrounds = { ...this.backgrounds };
    const colors = { ...this.colors };
    for (const [token, value] of entries) {
      const color = parseColor(value);
      colors[token] = color;
      if (VIEW_THEME_TOKENS[token] === "bg") backgrounds[token] = backgroundAnsi(color, mode);
      else foregrounds[token] = foregroundAnsi(color, mode) + (ownEntry(this.foregrounds, token)?.endsWith?.("\x1b[2m") ? "\x1b[2m" : "");
    }
    derived = { foregrounds, backgrounds, colors: Object.freeze(colors) };
    // A surface whose override changes every frame (a track color) must not grow this without bound.
    if (this.tokenColorPalettes.size >= 32) this.tokenColorPalettes.clear();
    this.tokenColorPalettes.set(key, derived);
    return derived;
  }
  // Upstream Theme.style over the palette's escape sequences (theme.ts:342-367). The attributes are SGR drawn directly, whatever the host's chalk level is.
  style(text, options) {
    const { fg, bg } = options;
    // The palette's foreground appends SGR 2 to a faint token's color; a color never ends in it.
    const faint = typeof fg === "string" && this.tokenAnsi(this.foregrounds, fg).endsWith("\x1b[2m");
    const fgAnsi = fg === undefined ? undefined : typeof fg === "string" ? this.tokenAnsi(this.foregrounds, fg) : foregroundAnsi(fg, this.getColorMode());
    const bgAnsi = bg === undefined ? undefined : typeof bg === "string" ? this.tokenAnsi(this.backgrounds, bg) : backgroundAnsi(bg, this.getColorMode());
    return styleTextWithAnsi(String(text ?? ""), faint ? fgAnsi.slice(0, -"\x1b[2m".length) : fgAnsi, bgAnsi, faint ? { ...options, dim: true } : options);
  }
  tokenAnsi(tokens, token) {
    const ansi = Object.hasOwn(tokens, token) ? tokens[token] : undefined;
    if (typeof ansi !== "string" || ansi === "") throw new Error(`Unknown theme color: ${token}`);
    return ansi;
  }
  // Upstream's modifiers are chalk's (theme.ts bold, italic, ...): chalk
  // re-opens a style after an inner close of it and around each line break.
  modifier(style, text) {
    const value = String(text ?? "");
    return this.modifiers ? modifierChalk[style](value) : value;
  }
  // The host sends each foreground as Pi's getFgAnsi opening, which ends in SGR 2 for a faint token (theme.ts:399-402). Pi's fg closes a faint token with SGR 22;39 (theme.ts:363), so the faint attribute does not leak past the text.
  fg(token, text) {
    const value = String(text ?? "");
    const open = ownEntry(this.foregrounds, token) || "";
    if (!open) return this.unknownOrUnstyled(token, value);
    return `${open}${value}${open.endsWith("\x1b[2m") ? "\x1b[22;39m" : "\x1b[39m"}`;
  }
  bg(token, text) {
    const value = String(text ?? "");
    const open = ownEntry(this.backgrounds, token) || "";
    return open ? `${open}${value}\x1b[49m` : this.unknownOrUnstyled(token, value);
  }
  // A token the palette lacks is Pi's `Unknown theme color` throw (theme.ts:374); a theme the host has not sent a palette to has no tokens to lack.
  unknownOrUnstyled(token, value) {
    if (Object.keys(this.foregrounds).length === 0 && Object.keys(this.backgrounds).length === 0) return value;
    throw new Error(`Unknown theme color: ${token}`);
  }
  bold(text) { return this.modifier("bold", text); }
  dim(text) { return `\x1b[2m${String(text ?? "")}\x1b[22m`; }
  italic(text) { return this.modifier("italic", text); }
  underline(text) { return this.modifier("underline", text); }
  inverse(text) { return this.modifier("inverse", text); }
  strikethrough(text) { return this.modifier("strikethrough", text); }
  // Upstream Theme.getFgAnsi, getBgAnsi, getColorMode, getThinkingBorderColor
  // and getBashModeBorderColor over the host's palette.
  getFgAnsi(color) {
    const ansi = ownEntry(this.foregrounds, color);
    if (!ansi) throw new Error(`Unknown theme color: ${color}`);
    return ansi;
  }
  getBgAnsi(color) {
    const ansi = ownEntry(this.backgrounds, color);
    if (!ansi) throw new Error(`Unknown theme color: ${color}`);
    return ansi;
  }
  getColorMode() { return this.mode ?? "truecolor"; }
  getThinkingBorderColor(level) {
    const token = { off: "thinkingOff", minimal: "thinkingMinimal", low: "thinkingLow", medium: "thinkingMedium", high: "thinkingHigh", xhigh: "thinkingXhigh", max: "thinkingMax" }[level] ?? "thinkingOff";
    return (text) => this.fg(token, text);
  }
  getBashModeBorderColor() { return (text) => this.fg("bashMode", text); }
}

// The requests whose author the host goes on awaiting after their abort, as Pi awaits them, and whose drained loop this runtime reports: an extension's streamSimple stream. pig additive (D19): after stdin ended, such a request, aborted and unanswered, lets this process's loop drain while it waits for its author, and the drain is reported as a pending quit handler's is (runtime_drained): Pi's process exits when its loop empties while its shutdown awaits the aborted run. The host awaits a native Provider's stream (provider_stream) and a user_bash exec the same way (Conn.request); they are not in the set, because every wait of their handlers on this runtime's own transport must be marked first, as the streamSimple loop marks its one (forwarding).
const AUTHOR_HELD_REQUESTS = new Set(["provider_stream_simple"]);
// The events whose handlers the run awaits (message_end, turn_end, agent_end, and tool_call, tool_result, context, which an abort does not race): an unanswered one at stdin's end lets the loop drain, which the runtime reports (quitDrainState).
const RUN_AWAITED_EVENTS = new Set(["message_end", "turn_end", "agent_end", "tool_call", "tool_result", "context"]);

// pig additive (D19): after RPC stdin ends, the transport must not keep an otherwise drained Node event loop alive. Report the drain to the process owner without resolving any pending extension Promise. A process reports when its loop drained with a pending quit session_shutdown handler (runtime_drained: Pi's exit when its loop empties), and, when it has none, whatever it has left unanswered, also nothing at all (runtime_commands_drained: the host then knows that nothing keeps this process's loop alive, and that the process cannot answer the commands it had started, as Pi's single loop would not either). Pi has one loop for every extension: a quit whose dispose cannot return exits when no extension holds a timer, a socket or a child process, so the host needs each process's own drained loop before it acts on one process's pending handler. A process reports once per drained loop: anything that reaches it or that it starts afterwards (refreshQuitDrain) makes the loop reportable again. Before runtime_input_end it reports nothing and its sockets stay referenced.
const quitDrain = newQuitDrain();
// pig additive (D232): a connection end drains only its own group; the group-less runtime keeps the process-wide drain.
const groupDrains = new Map();
function newQuitDrain() {
  // loopReported: the process reported its drained loop and nothing has happened in the drain's runtimes since.
  return { active: false, inputEnded: false, reported: false, loopReported: false, listening: false, tailCheck: false, runtimes: new Set() };
}
function drainFor(group) {
  if (!group) return quitDrain;
  let drain = groupDrains.get(group);
  if (!drain) {
    drain = newQuitDrain();
    groupDrains.set(group, drain);
  }
  return drain;
}
// releaseGroup drops the bus and the drain of a group whose last runtime left. pig additive (D232): a long-lived shared process serves many Hosts one after another, so their per-group state must not accumulate. A bus that still holds a listener, or a drain that still holds a runtime, stays until it empties.
function releaseGroup(group) {
  if (!group) return;
  for (const runtime of liveRuntimes) if (runtime.group === group) return;
  const drain = groupDrains.get(group);
  if (drain && drain.runtimes.size === 0) groupDrains.delete(group);
  const bus = groupBuses.get(group);
  if (bus && bus.stats().handlers === 0) groupBuses.delete(group);
}

// drainOf is the drain of the group a request's connection serves.
function drainOf(request) {
  return drainFor(request.connection?.owner?.group);
}

function quitDrainState(drain) {
  let outstanding = false;
  let commands = false;
  let tail = false;
  let hostWaits = false;
  let held = false;
  let forwarding = false;
  for (const runtime of drain.runtimes) {
    for (const request of runtime.requestRecords.values()) {
      if (request.responded) continue;
      outstanding ||= request.quit;
      // An aborted request whose author the host goes on awaiting: Pi awaits the run's end at stdin's end (dispose awaits session.abort()), and its process exits when its loop empties, which is what an author that holds no timer and no I/O leaves.
      held ||= request.authorHeld && !request.forwarding && request.controller?.signal.aborted === true;
      // A run handler or a tool the run awaits that has not answered at stdin's end: Pi's dispose awaits the aborted run (agent-session.ts abort -> waitForIdle), which awaits that handler, and a promise that settles nothing holds no handle, so the process exits when its loop empties (Pi 1.5.2: 15 ms over RPC). A handler with a timer, a socket or a host call keeps the loop and reports nothing here.
      // The abort that Pi's dispose makes in the tick stdin ends (agent-session-runtime.ts dispose awaits session.abort(), whose synchronous prefix aborts the run's signal) reaches this process after runtime_input_end, which the host sends when stdin ends. While this runtime's run signal is active and not aborted, and this request has not been cancelled, an empty loop only means that abort is still on its way, and a handler or tool that waits for nothing but its signal is woken by it. The report waits for it: the run_signal and cancel frames refresh this state, and the transports stay referenced meanwhile (reportQuitExit), so this process lives to read them.
      const abortComing = runtime.runSignal !== undefined && !runtime.runSignal.controller.signal.aborted && request.controller?.signal.aborted !== true;
      held ||= !request.forwarding && !abortComing && (request.toolCall || RUN_AWAITED_EVENTS.has(request.event));
      commands ||= request.command && !request.drainReported;
      tail ||= request.quitTail;
      // The request waits on this runtime's transport, which is not a drained loop.
      forwarding ||= request.forwarding === true;
    }
    for (const pending of runtime.conn?.pending.values() ?? []) {
      if (pending.synchronous || !USER_BLOCKING_CALLS.has(pending.method)) hostWaits = true;
    }
  }
  return { outstanding, commands, tail, hostWaits, held, forwarding };
}

function refreshQuitDrain(drain) {
  if (!drain.inputEnded) return;
  // A request arrived or settled, or a host call started or ended: the runtimes ran, so the loop's next drain is reported again.
  drain.loopReported = false;
  const { outstanding, commands, tail, hostWaits, held, forwarding } = quitDrainState(drain);
  const quitWaits = !drain.reported && ((drain.active && outstanding) || held);
  // The transports stop keeping the loop alive, so beforeExit tells when nothing else does. A host call the host is serving is work Pi's loop waits for, and a request that waits on this runtime's own transport (forwarding) needs it referenced unless a pending quit handler or a command has a drain to report. pig additive (D232): a group still serving keeps the provider sockets referenced.
  setProviderSocketsRef(hostWaits || (forwarding && !quitWaits && !commands) || otherGroupServing(drain));
  // Pi flushRawStdout lets immediately fulfilled Promise continuations run, but does not await a post-disposal handler's future timer or I/O. IPC must not turn that suspension into a Session join.
  if (drain.active && !drain.reported && tail && !outstanding && !hostWaits && !drain.tailCheck) {
    drain.tailCheck = true;
    setImmediate(() => {
      drain.tailCheck = false;
      const current = quitDrainState(drain);
      if (current.tail && !current.outstanding && !current.hostWaits) reportQuitExit("runtime_quit_yield", drain);
    });
  }
}

// pig additive (D19): Pi reads the prompt line, and stdin's end one event-loop iteration later; then shutdown() exits within microtasks and one tick unless a session_shutdown handler awaits a timer or I/O (rpc-mode.ts:728-744, output-guard.ts:105-108). A command therefore answers after stdin ended only if it settles inside its own window: its microtasks and the setImmediate queued behind its handler's synchronous prefix. The runtime measures that window from the invocation and reports the request suspended (request_state) when the window closes unresponded; the host decides what stdin's end makes of that: it holds a suspended command's response unless a quit session_shutdown handler is suspended too, which keeps Pi's process alive. Only a host call that settles synchronously or through microtasks in Pi keeps a window open; these host calls are I/O, a child process, a dialog or a session change there.
const WINDOW_CLOSING_CALLS = new Set([
  ...USER_BLOCKING_CALLS, "exec", "modelStream", "getModelAuth", "getProviderAuth", "getAvailableOfType", "classify", "generateImages", "refreshModelRegistry", "compact", "waitForIdle",
  "setModel", "newSession", "fork", "navigateTree", "switchSession", "reload", "oauth.cb.onSelect", "oauth.cb.onPrompt", "oauth.cb.onManualCodeInput",
]);

function windowPending(owner) {
  for (const pending of owner.connection.pending.values()) {
    if (pending.parentRequestId === owner.id && !WINDOW_CLOSING_CALLS.has(pending.method)) return true;
  }
  return false;
}

// armRequestWindow closes the window of a command or of a quit session_shutdown handler at the next check phase after its handler's synchronous prefix, or once its pending short host calls settle. A command arms it before its handler runs with early set: its immediate is then queued ahead of every immediate the handler and its microtask continuations queue in this iteration, and it closes a MessagePort, whose close callback runs in this iteration's closing phase, after the check phase and before the next poll phase. A threadpool completion, a nested immediate and a timer therefore land after the window closes.
// pig divergence (D85): a continuation that runs after this window closes can still execute in this runtime process until the host stops it, and the window cannot see a suspended session_shutdown handler of another runtime process; Pi runs everything on one event loop and exits.
function armRequestWindow(owner, early = false) {
  const drain = drainOf(owner);
  const close = () => {
    if (owner.responded || owner.turned) return;
    if (windowPending(owner)) {
      owner.windowWait = true;
      return;
    }
    owner.turned = true;
    // pig divergence (D86 cured): the window of an input, before_agent_start or command handler closing unanswered is the handler awaiting a timer, I/O or another real wait, which is what Pi's loop serves stdin during. The caller that holds stdin for the handler (rpcAwaitHandler) is released by this blocked report, once. A command that awaits waitForIdle is reported by the host (Conn.settleBlockedCall): Pi's call returns at once while the Session is idle.
    if (owner.reportsWait && !owner.waitReported && !(owner.command && awaitsWaitForIdle(owner.connection, owner.id))) {
      owner.waitReported = true;
      if (!owner.connection.closed) owner.connection.requestState(owner.id, "blocked", "external_io");
    }
    if (owner.reportsWait && !owner.command) return;
    // A command's suspension decides only what stdin's end makes of it. Reporting it before then would latch a continuation that Pi runs before it reads stdin's end, so the report waits for runtime_input_end (releaseCommandSuspensions).
    if (owner.command && !owner.quit && !drain.inputEnded) {
      owner.unreportedAt = hostCallEpoch(owner);
      return;
    }
    if (!owner.connection.closed) owner.connection.requestState(owner.id, "suspended");
  };
  if (early) {
    closeInCloseCallbacks(close);
  } else setImmediate(close);
}

// hostCallEpoch counts the host calls the request started or finished, so a command whose window closed can be told apart from one that has run since.
function hostCallEpoch(owner) {
  return owner.connection?.callEpochs?.get(owner.id) ?? 0;
}

// pig additive (D19): Pi's commands share one event loop with stdin, so it has no report to defer; this runtime is a separate process and must tell the host what Pi's loop would have done at stdin's end.
// releaseCommandSuspensions applies runtime_input_end to the commands whose window closed unresponded earlier. Pi reads stdin's end in the iteration after the line that starts a command only when the client closes stdin at once; a client that closes it later (on seeing the handler's notification, say) finds every continuation that ran in between answered. A command that started or finished a host call since its window closed ran meanwhile, so it gets a fresh window from here: it is suspended again only if it still waits when that window closes. A command that did nothing since is suspended now.
function releaseCommandSuspensions(drain) {
  for (const runtime of drain.runtimes) {
    for (const request of runtime.requestRecords.values()) {
      if (request.unreportedAt === undefined || request.responded) continue;
      const at = request.unreportedAt;
      request.unreportedAt = undefined;
      if (hostCallEpoch(request) !== at) {
        request.turned = false;
        armRequestWindow(request);
      } else if (!request.connection.closed) {
        request.connection.requestState(request.id, "suspended");
      }
    }
  }
}

// closeInCloseCallbacks runs fn in the closing phase of the current loop iteration: after the iteration's check-phase immediates and before the next timers and poll. It closes a MessagePort, a libuv handle whose 'close' event fires from the handle's close callback. The port is unref'd and opens no fd or socket. Verified on Node 22, 24 and 25. If the mechanism throws, fn runs two immediates later, the previous behaviour, and the failure never reaches the command. fn runs exactly once.
export function closeInCloseCallbacks(fn, factory = () => new MessageChannel()) {
  let port;
  try {
    port = factory().port1;
    if (typeof port?.once !== "function" || typeof port?.close !== "function") throw new TypeError("no message port");
  } catch {
    setImmediate(() => setImmediate(fn));
    return;
  }
  setImmediate(() => {
    try {
      port.once("close", fn);
      port.close();
    } catch {
      setImmediate(fn);
    }
  });
}

// resumeRequestWindows rearms the windows that waited for short host calls, and the turn window of a request whose handler started or finished a host call since it last turned the event loop.
function resumeRequestWindows(drain) {
  for (const runtime of drain.runtimes) {
    for (const request of runtime.requestRecords.values()) {
      if (request.windowWait && !windowPending(request)) {
        request.windowWait = false;
        if (request.turnWindow) armTurnWindow(request);
        else armRequestWindow(request);
      } else if (request.turnedAt !== undefined && request.turnedAt !== hostCallEpoch(request) && !windowPending(request)) {
        request.turnedAt = undefined;
        armTurnWindow(request);
      }
    }
  }
}

function drainQuitRequests(drain) {
  if (!drain.inputEnded) return;
  const { outstanding, commands, hostWaits, held, forwarding } = quitDrainState(drain);
  if (hostWaits) return;
  if (!drain.reported && ((outstanding && drain.active) || held)) reportQuitExit("runtime_drained", drain, held);
  // A group other than this one that still serves keeps the transports referenced (refreshQuitDrain), so a drained loop is not observable while it does: the idle report waits for it as the sockets do. pig additive (D232).
  else if (commands || (!drain.loopReported && !forwarding && !otherGroupServing(drain))) reportQuitExit("runtime_commands_drained", drain);
}

// held reports the drain of a loop that an aborted author-held request left empty (quitDrainState), which needs no pending quit handler.
function reportQuitExit(method, drain, held = false) {
  if (!drain.inputEnded) return;
  if (method !== "runtime_commands_drained") {
    if ((!drain.active && !held) || drain.reported) return;
    drain.reported = true;
  }
  // The report covers the commands the process started before it: the host marks those whose started state precedes the report on their connection. A drained loop with a pending quit handler cannot answer its commands either.
  if (method !== "runtime_quit_yield") {
    drain.loopReported = true;
    for (const runtime of drain.runtimes) {
      for (const request of runtime.requestRecords.values()) {
        if (request.command && !request.responded) request.drainReported = true;
      }
    }
  }
  setProviderSocketsRef(true);
  // Every hosted connection reports, so the host has read each connection's earlier frames, such as a command's response, before it acts on the drain.
  for (const runtime of drain.runtimes) {
    if (runtime.conn && !runtime.conn.closed) runtime.conn.notify(method);
  }
}

let beforeExitInstalled = false;
function listenForQuitDrain(drain) {
  if (drain.listening) return;
  drain.listening = true;
  // pig additive (D232): one process-wide listener serves every group's drain, so a long-lived shared process adds no listener per Host.
  if (beforeExitInstalled) return;
  beforeExitInstalled = true;
  process.on("beforeExit", () => {
    for (const live of [quitDrain, ...groupDrains.values()]) if (live.listening) drainQuitRequests(live);
  });
}

function enterQuitDrain(drain) {
  drain.active = true;
  listenForQuitDrain(drain);
}

// otherGroupServing is whether a group other than drain's still has runtimes whose input has not ended.
function otherGroupServing(drain) {
  for (const other of [quitDrain, ...groupDrains.values()]) {
    if (other !== drain && other.runtimes.size > 0 && !other.inputEnded) return true;
  }
  return false;
}

// Pi's print and JSON modes await each prompt and go on in the same continuation: to the next prompt, or to disposing the runtime, which runs session_shutdown and then invalidates the runner (print-mode.ts:131-166, agent-session-runtime.ts:404-410, agent-session.ts:1393-1406). A prompt ends with its command, its handled input or agent_settled, so a timer, immediate or I/O callback an extension queued runs only once the next prompt reaches the agent's I/O, or after the ctx went stale. This process answers the host over IPC, which would give the event loop such a callback before the host's next step arrives: pi-goal-x's agent_settled continuation timer then started a run during disposal, which failed with the stale message. So in those modes, after answering a call that can end a prompt, or session_shutdown, while no run is in progress, the process stays in that call until the host's next step reaches it: a request, a run beginning, invalidate, reload_started, loop_turned, shutdown or a closed connection. Every Node generation of the process waits together, packed or isolated alike. State the host replicates meanwhile is applied in order after the wait.
// The host sends invalidate and a run's run_signal frames to every connection, and a packed process reads its sockets in no fixed order: one member's copy can arrive after another member's, or after a later frame of another member. So invalidate and a run beginning end the wait only once every open connection of the process has read its own copy, and only a run newer than every run the process had read of before the wait begins one: a member that reads a finished run's frames late, before its first request, is not reading a run beginning. run is the newest run the process has read of on any connection; baseRun and broadcast are the wait's.
const PROMPT_END_MODES = new Set(["print", "json"]);
const PROMPT_END_EVENTS = new Set(["input", "agent_settled", "session_shutdown"]);
const hostStep = { waiting: false, arrived: false, run: 0, baseRun: 0, broadcast: new Set() };

// Pi's runner awaits each extension's handler in turn, on one event loop (runner.ts:1089-1116). When a later extension's handler awaits a timer, I/O or a child process, that loop turns and runs the callbacks an earlier extension queued, with a live ctx, before the handler resumes. A packed process shares that loop. Another process's handler suspends on its own loop, so in print and JSON mode a request's turn window tells the host when its handler yielded to the event loop: the window closes at the first check phase after the handler's synchronous run and microtasks (it is armed before the handler runs, ahead of every immediate the handler queues), or once the handler's pending short host calls settle (windowPending: Pi settles those in microtasks). If the request is unanswered then, the runtime sends loop_turned, and the host forwards it to every other Node process as its next step; the process stays in the turn until the host reports it taken (awaitTurnTaken). A host call the request starts or finishes after that is its handler running again, so the request gets a fresh window once its calls settle. A request that arrives during a run arms no window: the run's I/O already turns Pi's loop, and the run beginning ended every wait.
function armTurnWindow(owner) {
  owner.turnWindow = true;
  // The process stays in the turn from the closing phase of this iteration: after every immediate of its check phase, such as a quit handler's suspension report, which goes out as early as before, and before the timers and I/O the handler awaits.
  closeInCloseCallbacks(() => {
    const turn = owner.turnSent;
    owner.turnSent = undefined;
    if (turn !== undefined && !owner.settled) awaitTurnTaken(owner.connection, turn);
  });
  setImmediate(() => {
    if (owner.settled || owner.connection.closed) return;
    if (windowPending(owner)) {
      owner.windowWait = true;
      return;
    }
    owner.turnedAt = hostCallEpoch(owner);
    owner.turnSent = sendTurn(owner.connection);
  });
}

// turnWait.turn is the turn this process waits to hear taken, 0 for none; turnWait.sent numbers the turns it sends.
const turnWait = { sent: 0, turn: 0 };

// sendTurn sends loop_turned and returns its number, or undefined when the connection closed meanwhile: the host forwards nothing for it.
function sendTurn(conn) {
  const turn = ++turnWait.sent;
  try {
    conn.notify("loop_turned", { turn });
  } catch {
    return undefined;
  }
  return turn;
}

// awaitTurnTaken stays in the turn until the host reports that every other Node process took it (loop_turn_taken), so the handler resumes from a timer or I/O only after the immediates and the due timers they had queued ran, as on Pi's one loop, however the OS schedules the processes: a stalled process otherwise read the turn after this handler had answered and ran its callbacks after the runner's invalidate. A request or shutdown for this process also ends the wait, since the host needs the process then, and so does the connection's close.
function awaitTurnTaken(conn, turn) {
  turnWait.turn = turn;
  try {
    conn.socket.waitUntil(() => turnWait.turn !== turn || conn.closed);
  } catch {
    // The connection closed while waiting; nothing waits for the turn.
  } finally {
    turnWait.turn = 0;
  }
}

// A loop_turned that ends this process's wait stands for the other handler's yield. On Pi's one loop every immediate queued before that yield runs before anything the handler queues itself, so before its continuation and, after session_shutdown, the runner's invalidate. The host's frames after the turn follow that continuation, and they can arrive with the turn itself. So the process delivers each frame that arrives after the turn from an immediate it queues on the turn's arrival: the immediates queued before the turn run first, with a live ctx. It takes the turn from a zero-delay timer it queues then, after the timers already due, and the other handler's process stays in the turn from its closing phase until every process took it: on Pi's loop an earlier extension's due timer runs before the continuation of a handler that waits for a later timer or I/O, which therefore resumes after it here too. A handler that waits for an immediate resumes in its own check phase, before that wait, as before. A connection that closes delivers its held frames at once.
const turnHold = { immediate: undefined, connections: new Set() };

function holdAfterTurn() {
  if (turnHold.immediate !== undefined) return;
  turnHold.immediate = setImmediate(() => {
    turnHold.immediate = undefined;
    for (const conn of turnHold.connections) conn.releaseHeld();
    turnHold.connections.clear();
  });
}

// declaredMode is the mode the host declared in its ready payload, the run mode it drives. ctx.mode defaults an omitted mode to "print" (runner.ts:361), but a host that declares none, such as an embedding SDK host, has not promised print mode's continuation, so its runtime does not wait.
// runActive is whether the host's run_signal, synced before every request, held a run in progress. A call answered during a run, such as the input of a steer or follow-up an extension sends with sendUserMessage (agent-session.ts:1968-2000, 2365-2394), ends no prompt: Pi's prompt() queues the message and returns while the run goes on doing I/O, so Pi's event loop turns.
function endsPrompt(request, declaredMode, runActive) {
  if (!PROMPT_END_MODES.has(declaredMode) || runActive) return false;
  return request?.method === "command" || (request?.method === "event" && PROMPT_END_EVENTS.has(request.event));
}

// noteHostStep records env, read on conn, toward the host's next step: a request, shutdown or reload_started is the step; invalidate or a run beginning is the step once every open connection of the process has read its copy.
// A run beginning stands for the loop turn Pi's run makes at the bash tool's I/O, which runs the immediates and due timers the prompt's last handler queued before anything the host does next. A process the OS scheduled late reads the run's later frames, the run's end and the shutdown request among them, in the same pass as the run beginning, and its serve loop would run that request in the microtasks that follow the wait, before the check phase and with the wait entered again, so the immediate never ran: the frames after the run beginning are held until an immediate queued now runs (holdAfterTurn), after those queued earlier.
function noteHostStep(conn, env) {
  let broadcast = false;
  let runBeginning = false;
  if (env.type === "notify" && env.notify?.method === "run_signal") {
    let args = env.notify.args;
    try {
      if (typeof args === "string") args = JSON.parse(args);
    } catch {
      return;
    }
    const run = typeof args?.run === "number" ? args.run : 0;
    broadcast = args?.active === true && run > hostStep.baseRun;
    runBeginning = broadcast;
    if (run > hostStep.run) hostStep.run = run;
    if (!broadcast) return;
  } else if (env.type === "notify" && env.notify?.method === "invalidate") {
    broadcast = true;
  } else if (env.type !== "request" && env.type !== "shutdown" && !(env.type === "notify" && env.notify?.method === "reload_started")) {
    return;
  }
  if (!hostStep.waiting) return;
  if (broadcast) {
    hostStep.broadcast.add(conn);
    if (!broadcastRead()) return;
    if (runBeginning && !hostStep.arrived) holdAfterTurn();
  }
  hostStep.arrived = true;
}

// broadcastRead reports whether every open connection of the process has read the broadcast step the wait has begun to read.
function broadcastRead() {
  if (hostStep.broadcast.size === 0) return false;
  for (const runtime of liveRuntimes) {
    const conn = runtime.conn;
    if (conn && !conn.closed && !hostStep.broadcast.has(conn)) return false;
  }
  return true;
}

// awaitHostStep returns at once while a request of this process is unanswered: its continuation needs the event loop, as Pi's would.
function awaitHostStep(conn) {
  if (conn.closed || isWaiting()) return;
  for (const runtime of liveRuntimes) {
    for (const request of runtime.requestRecords.values()) {
      if (!request.responded) return;
    }
  }
  hostStep.waiting = true;
  hostStep.arrived = false;
  hostStep.baseRun = hostStep.run;
  hostStep.broadcast.clear();
  try {
    conn.socket.waitUntil(() => hostStep.arrived || conn.closed);
  } catch {
    // The connection closed while waiting; nothing remains to order.
  } finally {
    hostStep.waiting = false;
    hostStep.broadcast.clear();
  }
}

// awaitsWaitForIdle reports whether the request's handler waits on a waitForIdle host call. Pi's returns at once while the Session is idle (agent-session.ts waitForIdle: `if (this.isIdle) return`), so the handler goes on in microtasks and is not suspended; the host knows whether the call waits and reports the suspension then (Conn.settleBlockedCall).
function awaitsWaitForIdle(conn, requestId) {
  for (const pending of conn.pending.values()) {
    if (pending.parentRequestId === requestId && pending.method === "waitForIdle") return true;
  }
  return false;
}

export class Connection {
  constructor(socket) {
    this.socket = socket;
    this.pending = new Map();
    this.callEpochs = new Map();
    this.queue = [];
    this.waiters = [];
    this.held = [];
    this.handedOff = undefined;
    this.takenFrame = undefined;
    this.closed = false;
    this.streamStarts = new Map();
    socket.on("envelope", env => this.onEnvelope(env));
    socket.on("close", () => this.onClose());
    socket.on("error", () => this.onClose());
  }

  onClose() {
    if (this.closed) return;
    this.closed = true;
    // A member whose connection closes has no copy left to read.
    if (hostStep.waiting && !hostStep.arrived && broadcastRead()) hostStep.arrived = true;
    this.releaseHeld();
    for (const waiter of this.waiters.splice(0)) waiter(null);
    for (const [id, pending] of this.pending) {
      // A received result still belongs to the ordered receive loop, even if the peer closes before that loop reaches it.
      if (pending.responseQueued) continue;
      this.pending.delete(id);
      pending.reject(hostCancelled("connection closed"));
    }
  }

  onEnvelope(env) {
    // Cross-process reference operations and bus dispatches are restricted synchronous requests: they run whether this process is idle or waiting in a synchronous host call, at any nesting depth.
    if (env.type === "request" && XREF_REQUESTS.has(env.request?.method)) {
      this.xrefHandler(env);
      return;
    }
    if (env.type === "notify" && ["xref.unpin", "events.release", "events.proceed"].includes(env.notify?.method)) {
      if (env.notify.method === "xref.unpin") xrefRealm.unpin(env.notify.args ?? {});
      else if (env.notify.method === "events.proceed") lockstep.delete(env.notify.args?.emission);
      else busFor(this.owner?.group).release(env.notify.args ?? {});
      return;
    }
    if (env.type === "notify" && env.notify?.method === "loop_turn_taken") {
      if (env.notify.args?.turn === turnWait.turn) turnWait.turn = 0;
      return;
    }
    if (env.type === "notify" && env.notify?.method === "loop_turned") {
      // Another Node process's handler turned the event loop (armTurnWindow) and stays in the turn until this process takes it. Only a process that waits for the host's next step acts on it: the frames after it wait for the turn (holdAfterTurn), and it takes the turn once the immediates and the due timers it queued before have run. Any other process takes it at once.
      const turn = env.notify.args?.turn;
      if (hostStep.waiting) {
        if (!hostStep.arrived) {
          hostStep.arrived = true;
          holdAfterTurn();
        }
        setTimeout(() => this.takeTurn(turn), 0);
      } else this.takeTurn(turn);
      return;
    }
    // Pi runs an event's handlers inside the extension API call that emitted it (agent-session.ts setSessionName, setThinkingLevel: void runner.emit). The host admits such an event only once a handler starts, while its call lane still applies this process's earlier write, so an event that arrives during a synchronous call, after a write that has not settled, starts here, nested in the wait.
    if (env.type === "request" && env.request?.method === "event" && this.syncWaits > 0 && this.nestedEvent?.(env)) return;
    // The host asks every prepareLoadout hook while it refreshes the registry on a registerTool, before it answers it. While a
    // registerTool of any extension this process serves waits, or while it waits on any synchronous call after a setActiveTools the
    // host has not finished (a call it then makes runs on the same lane, behind it), the hook (synchronous in Pi, agent-session.ts
    // _applyToolLoadout from setActiveToolsByName and _refreshToolRegistry) starts nested in that wait, or the call and the refresh
    // wait on each other.
    if (env.type === "request" && env.request?.method === "tool_prepare_loadout" && (registerToolWaits > 0 || (setActiveToolsInFlight > 0 && isWaiting())) && this.nestedRequest?.(env)) return;
    if (env.type === "request" && ["provider_sync", "provider_object_callback_sync", "autocomplete.sync", "facet_sync", "tool_reaches_tools"].includes(env.request?.method)) {
      this.requestState(env.id, "started");
      try { this.respond(env.id, this.syncHandler(env.request)); }
      catch (error) { this.respond(env.id, null, error); }
      return;
    }
    // The host needs this process's event loop for any other request, and for shutdown: a wait for its own turn ends (awaitTurnTaken).
    if (env.type === "request" || env.type === "shutdown") turnWait.turn = 0;
    if (env.type === "cancel") {
      const requestId = env.cancel?.request_id || env.id || "";
      // A signal-only cancel (session_before_compact, session_before_tree: Pi's abort fires event.signal and nothing else) cancels no host call, and its signal aborts here, where the frame is read: a synchronous call of the handler settles in this reader at once, and the handler must find event.signal aborted when that call returns, as the cancel frame precedes the result on the wire.
      if (env.cancel?.signal_only) abortSignalOnly(this.owner?.activeRequests.get(requestId), env.cancel.reason || "cancelled");
      else {
        const controller = this.owner?.activeRequests.get(requestId);
        if (controller) controller.signalOnly = false;
        this.cancelParent(requestId, true);
      }
      refreshQuitDrain(drainFor(this.owner?.group));
    }
    if (env.type === "notify" && env.notify?.method === "model_stream_event" && env.notify.args?.started) {
      this.streamStarts.get(env.notify.args.streamId)?.();
      return;
    }
    // The loading factory's connection has no serve loop: a stream it started (a pi-ai call at module load) takes its events as they arrive.
    if (env.type === "notify" && env.notify?.method === "model_stream_event" && this.loading && this.loadingStreamEvent) {
      this.loadingStreamEvent(env.notify);
      return;
    }
    if (env.type === "call_result") {
      const pending = this.pending.get(env.id);
      // The loading factory's connection has no serve loop yet: its awaited calls settle as their results arrive.
      if (pending?.synchronous || pending?.appliedOnReceipt || (pending && this.loading)) {
        // The state the host pushed before this result is still queued, and the result settles at once: apply it first, so a read after the call is not older than the call (frame order).
        this.applyQueuedStateUpdates?.();
        this.resolveCall(env);
        return;
      }
      if (pending) pending.responseQueued = true;
    }
    noteHostStep(this, env);
    if (turnHold.immediate !== undefined) {
      this.held.push(env);
      turnHold.connections.add(this);
      return;
    }
    this.deliver(env);
  }

  // A frame handed to the waiting serve loop is read by the loop in a microtask, which a synchronous host call made before then cannot wait for: a handler that resumed from an await ahead of the loop is such a caller, and the frames its call reads (the state the host pushes before the call's result) reach the waiting loop, not the queue. handedOff keeps the frame where takeHandedOff finds it, until the loop reads it.
  deliver(env) {
    if (this.waiters.length > 0) {
      this.handedOff = env;
      this.waiters.shift()(env);
    } else this.queue.push(env);
  }

  // takeHandedOff returns the frame handed to the serve loop that the loop has not read, when accept takes it, and the caller applies it in the loop's place. The loop skips the frame it finds in takenFrame, and clears handedOff when it starts on one: its handler's synchronous run, a command request's first run among them, then finds nothing handed off.
  takeHandedOff(accept) {
    const env = this.handedOff;
    if (env === undefined || !accept(env)) return undefined;
    this.handedOff = undefined;
    this.takenFrame = env;
    return env;
  }

  releaseHeld() {
    for (const env of this.held.splice(0)) this.deliver(env);
  }

  resolveCall(env) {
    const pending = this.pending.get(env.id);
    if (!pending) return;
    this.pending.delete(env.id);
    this.touchRequest(pending.parentRequestId);
    resumeRequestWindows(drainFor(this.owner?.group));
    refreshQuitDrain(drainFor(this.owner?.group));
    if (env.call_result?.error) {
      const info = env.call_result.error;
      const error = new Error(info.code ? `${info.code}: ${info.message}` : info.message);
      error.code = info.code || "";
      hostRejections.add(error);
      pending.reject(error);
    } else pending.resolve(env.call_result?.result ?? null);
  }

  onDrain(handler) {
    this.socket.on("drain", handler);
    return () => this.socket.off("drain", handler);
  }

  // send writes the envelopes as consecutive frames in one socket write.
  send(...envs) {
    return this.socket.write(frameBytes(...envs));
  }

  next() {
    if (this.queue.length > 0) {
      // The frame is read by the loop's await a microtask later, as a delivered one is: a synchronous host call made before then applies it first (takeHandedOff), and the frames still queued are newer.
      const env = this.queue.shift();
      this.handedOff = env;
      return Promise.resolve(env);
    }
    if (this.closed) return Promise.resolve(null);
    return new Promise((resolve) => this.waiters.push(resolve));
  }

  touchRequest(requestId) {
    const epoch = this.callEpochs.get(requestId);
    if (epoch !== undefined) this.callEpochs.set(requestId, epoch + 1);
  }

  call(method, args = {}, parentRequestId = "") {
    if (this.closed) return Promise.reject(new Error("extension connection closed"));
    const id = uuid();
    // pig additive (D189): a call made by a timer's or an immediate's callback after its request's handler returned (the call has no parent) says so, and the host holds it until Pi's loop would have run the callback. A callback that runs while the handler still awaits is a turn of Pi's loop already.
    const kind = parentRequestId ? undefined : originKind();
    // Pi's loop turns while a sibling tool awaits real work, so a timer callback runs right after the tool that queued it ends, with its process.nextTick callbacks; the host releases a "tick" call there.
    const timer = kind !== undefined;
    const tick = kind === "tick" || (timer && siblingToolPending(this.owner?.group));
    // The host runs a tick call after the tool_execution_end of the tool call whose handler queued the callback, which this process cannot order against the call: it says which tool call that was.
    const originTool = tick ? originToolCallId() : undefined;
    return new Promise((resolve, reject) => {
      this.touchRequest(parentRequestId);
      this.pending.set(id, { resolve, reject, parentRequestId, method });
      refreshQuitDrain(drainFor(this.owner?.group));
      try {
        this.send({ type: "call", id, call: { method, args, ...(parentRequestId ? { parent_request_id: parentRequestId } : {}), ...(COMMAND_ONLY_CALLS.has(method) ? { command_context: true } : {}), ...(timer ? { timer: true } : {}), ...(tick ? { tick: true } : {}), ...(originTool !== undefined ? { origin_tool_call_id: originTool } : {}) } });
      } catch (error) {
        this.pending.delete(id);
        reject(error);
      }
    });
  }

  // An asynchronous call whose reply is applied when the frame arrives, for a connection nothing reads yet: a loading factory's.
  callAppliedOnReceipt(method, args = {}) {
    if (this.closed) return Promise.reject(new Error("extension connection closed"));
    const id = uuid();
    return new Promise((resolve, reject) => {
      this.pending.set(id, { resolve, reject, parentRequestId: "", method, appliedOnReceipt: true });
      try {
        this.send({ type: "call", id, call: { method, args } });
      } catch (error) {
        this.pending.delete(id);
        reject(error);
      }
    });
  }

  callSync(method, args = {}, parentRequestId = "") {
    const id = uuid();
    let done = false, value, error;
    this.touchRequest(parentRequestId);
    this.pending.set(id, {
      synchronous: true,
      parentRequestId,
      resolve: result => { value = result; done = true; },
      reject: cause => { error = cause; done = true; },
    });
    this.send({ type: "call", id, call: { method, args, parent_request_id: parentRequestId } });
    this.syncWaits = (this.syncWaits ?? 0) + 1;
    try { this.socket.waitUntil(() => done); }
    finally { this.pending.delete(id); this.syncWaits--; }
    if (error) throw error;
    return value;
  }

  callWithStreamStart(method, args, parentRequestId) {
    let started = false, startError;
    this.streamStarts.set(args.streamId, () => { started = true; });
    const id = uuid();
    this.touchRequest(parentRequestId);
    const promise = new Promise((resolve, reject) => {
      this.pending.set(id, {
        synchronous: true,
        parentRequestId,
        resolve: result => { if (!started) startError = new Error("Provider ended without starting its stream"); started = true; resolve(result); },
        reject: error => { if (!started) startError = error; started = true; reject(error); },
      });
    });
    // A synchronous start failure is thrown below; the rejected completion is still observed.
    void promise.catch(() => {});
    this.send({ type: "call", id, call: { method, args, parent_request_id: parentRequestId } });
    try { this.socket.waitUntil(() => started); }
    finally { this.streamStarts.delete(args.streamId); }
    if (startError) throw startError;
    return promise;
  }

  cancelParent(parentRequestId, synchronousOnly = false) {
    for (const [id, pending] of this.pending) {
      if (pending.parentRequestId !== parentRequestId || (synchronousOnly && !pending.synchronous)) continue;
      this.pending.delete(id);
      pending.reject(hostCancelled(`host call cancelled with parent request ${parentRequestId}`));
    }
  }

  notify(method, args = {}) {
    // Fire-and-forget Node→Go notification: no id, no pending entry.
    this.send({ type: "notify", notify: { method, args } });
  }

  // takeTurn tells the host that this connection took the forwarded loop_turned numbered turn.
  takeTurn(turn) {
    if (this.closed) return;
    try {
      this.notify("loop_turn_taken", { turn });
    } catch {
      // The connection closed meanwhile; the host counts it as taken.
    }
  }

  respond(id, result = null, error = null) {
    // The completed state and the response leave in one write: the host reads them in one batch.
    return this.send(
      { type: "request_state", request_state: { request_id: id, state: "completed" } },
      { type: "response", id, response: error ? { result, error: errorInfo(error) } : { result } },
    );
  }

  requestState(id, state, reason = undefined) {
    this.send({
      type: "request_state",
      request_state: { request_id: id, state, ...(reason ? { reason } : {}) },
    });
  }
}

// frameBytes is the envelopes as consecutive length-prefixed frames in one buffer. A frame above the limit throws before any is built.
function frameBytes(...envs) {
  const bodies = envs.map(env => Buffer.from(JSON.stringify(env)));
  let size = 0;
  for (const data of bodies) {
    if (data.length > MAX_FRAME_SIZE) {
      throw new Error(`frame too large: ${data.length} bytes exceeds ${MAX_FRAME_SIZE}`);
    }
    size += 4 + data.length;
  }
  const frames = Buffer.allocUnsafe(size);
  let offset = 0;
  for (const data of bodies) {
    offset = frames.writeUInt32BE(data.length, offset);
    offset += data.copy(frames, offset);
  }
  return frames;
}

// errorInfo is the wire form of a thrown error. The stack travels with it
// because upstream reports a handler's `err.stack` alongside its message.
// The message is upstream's `err instanceof Error ? err.message : String(err)`
// (agent-loop.ts createErrorToolResult callers, runner.ts emitError): an Error
// with an empty message stays empty, and a thrown object that only has a
// `message` property is "[object Object]".
export function errorInfo(error) {
  const info = { message: error instanceof Error ? error.message : String(error) };
  if (typeof error?.stack === "string" && error.stack !== "") info.stack = error.stack;
  return info;
}

// bindOwnMethods copies each prototype method onto the instance, bound to it.
// Upstream builds ExtensionContext (runner.ts createContext) and
// ExtensionUIContext (interactive-mode.ts createExtensionUIContext) as object
// literals of arrow functions, so a method still works when detached:
// pi-lens does `const setWidget = ui.setWidget; setWidget(...)`.
function bindOwnMethods(target) {
  const proto = Object.getPrototypeOf(target);
  for (const name of Object.getOwnPropertyNames(proto)) {
    if (name === "constructor") continue;
    const descriptor = Object.getOwnPropertyDescriptor(proto, name);
    if (typeof descriptor?.value === "function") target[name] = descriptor.value.bind(target);
  }
}

// requestSignal keys a request's own AbortSignal on its context. Pi's ctx.signal is the run's (runner.ts:917-920), so the request's cancellation travels under this key, which no extension can enumerate or collide with.
export const requestSignal = Symbol("pig.requestSignal");

// Pi's createContext (runner.ts:868-960) and createCommandContext (runner.ts:981-1016) guard every member with runner.assertActive(), so a context kept past a stale runtime throws the runner's message instead of answering. Here a member throws once extensionRuntime is stale; the runtime's own code reads the values it holds in runtime.contextValues, which no guard stands in front of.
class RuntimeContext {
  constructor(runtime) {
    bindOwnMethods(this);
    this.runtime = runtime;
    const active = () => runtime.extensionRuntime.assertActive();
    const guarded = (read) => ({ enumerable: true, get: () => { active(); return read(); } });
    // Pi defaults to print until the host binds a mode (runner.ts:357).
    const values = runtime.contextValues = {
      cwd: runtime.ready.cwd || process.cwd(),
      mode: runtime.ready.mode || "print",
      model: undefined,
      sessionManager: new RuntimeSessionManager(runtime),
      modelRegistry: new RuntimeModelRegistry(runtime),
    };
    Object.defineProperties(this, {
      scopedModels: guarded(() => runtime.state.scopedModels ?? []),
      ui: guarded(() => runtime.state.hasUI ? runtime.ui : runtime.noOpUI),
      hasUI: guarded(() => runtime.state.hasUI),
      cwd: guarded(() => values.cwd),
      mode: guarded(() => values.mode),
      sessionManager: guarded(() => values.sessionManager),
      modelRegistry: guarded(() => values.modelRegistry),
      model: guarded(() => values.model),
      thinkingLevel: guarded(() => runtime.state.thinkingLevel || undefined),
      // runner.ts:917-920: the signal of the run in progress, one object for the whole run, undefined while no run is active. The Host replicates it with run_signal frames (applyRunSignal).
      signal: guarded(() => runtime.runSignal?.controller.signal),
    });
    this.theme = runtime.ui.theme;
    values.model = normalizeModel(runtime.state.model);
  }

  // Live terminal geometry. Getters rather than snapshots so a resize is
  // visible without rebuilding the context. width mirrors the host's
  // width_change notification; height mirrors height_change.
  get width() { return Number(this.runtime.ready?.width || 0); }
  get height() { return Number(this.runtime.ready?.height || 0); }

  // pig additive (D19): the provenance the loader stamped on this extension (types.ts SourceInfo: path, source, scope, origin, baseDir), the value ExtensionRunner.getExtensionPaths reads; undefined when the host holds none.
  extensionSourceInfo() {
    this.runtime.extensionRuntime.assertActive();
    const info = this.runtime.ready?.sourceInfo;
    return info && typeof info === "object" ? { ...info } : undefined;
  }

  // Pi's runner.ts:createContext reads the Session live, including from I/O
  // callbacks after the last subscribed event's busy snapshot.
  isIdle() {
    this.runtime.extensionRuntime.assertActive();
    return this.runtime.callSync("isIdle")?.idle === true;
  }
  isProjectTrusted() { this.runtime.extensionRuntime.assertActive(); return this.runtime.state.projectTrusted; }
  abort() { this.runtime.extensionRuntime.assertActive(); this.runtime.abortRun(); }
  // Pi's hasPendingMessages is a live getter (agent-session.js:2728, `pendingMessageCount > 0`),
  // so a cached snapshot would hide a queue transition that happens while a handler is awaited.
  hasPendingMessages() {
    this.runtime.extensionRuntime.assertActive();
    const pending = this.runtime.callSync("hasPendingMessages");
    return pending?.pending === true;
  }
  // Pi's shutdown() stops the TUI only after the frame the current input
  // produced is painted (it drains input first), so a shutdown requested
  // from an editor's handleInput reaches the host after that frame.
  shutdown() { this.runtime.extensionRuntime.assertActive(); queueMicrotask(() => this.runtime.fireAndForget("shutdown", {})); }
  // Pi computes the usage live from the branch (agent-session.ts getContextUsage) and it moves with every message the Session commits, which no state push announces, so a read asks the host: a snapshot would be stale after waitForIdle, compact or navigateTree and for a timer between requests.
  getContextUsage() { this.runtime.extensionRuntime.assertActive(); return this.runtime.callSync("getContextUsage") ?? undefined; }
  // The host reads the options flat. Upstream starts compaction without
  // awaiting it and reports the outcome through onComplete/onError, so a call
  // with callbacks carries no parent request and outlives its handler
  // (agent-session.ts:3369-3378), while the handler that waits for them is
  // reported blocked so the events behind it are dispatched.
  compact(options = {}) {
    this.runtime.extensionRuntime.assertActive();
    const { onComplete, onError, ...rest } = options ?? {};
    if (typeof onComplete !== "function" && typeof onError !== "function") {
      this.runtime.fireAndForget("compact", rest);
      return;
    }
    void this.runtime.call("compact", { ...rest, awaitCompletion: true }, { detached: true }).then(
      (result) => { if (typeof onComplete === "function") onComplete(result); },
      (err) => { if (typeof onError === "function") onError(err instanceof Error ? err : new Error(String(err))); },
    );
  }
  // agent-session.ts:1474-1476, 3495-3496 read the Session. The replicated prompt state lags this extension's own writes to the loadout, so once it has made one a read asks the Host (see Runtime.promptWritten).
  getSystemPrompt() {
    this.runtime.extensionRuntime.assertActive();
    return this.runtime.promptWritten ? this.runtime.callSync("getSystemPrompt")?.prompt ?? "" : this.runtime.state.systemPrompt;
  }
  // PiG-only (D187): withFileMutationQueue for a handler that has its context. The Node runtime is Pi's one thread, so the registration order of Pi's own export
  // (core/tools/file-mutation-queue.ts) is the order Pi gives a batch's tools, and the runtime holds a tool's enter behind the edit and write calls that precede it
  // (tool_window_settled): the context form is that function, so the Node SDK offers the same call as the other SDKs with the same order.
  withFileMutationQueue(filePath, fn) {
    this.runtime.extensionRuntime.assertActive();
    return withFileMutationQueue(filePath, fn);
  }
  getSystemPromptOptions() {
    this.runtime.extensionRuntime.assertActive();
    return this.runtime.promptWritten ? this.runtime.callSync("getSystemPromptOptions") ?? {} : this.runtime.state.systemPromptOptions ?? {};
  }
}

// COMMAND_ONLY_CALLS are the host calls of the members addCommandContextMembers adds. Only a command context sends them, so the call frame says so (the host refuses them without it).
const COMMAND_ONLY_CALLS = new Set(["waitForIdle", "newSession", "fork", "navigateTree", "switchSession", "reload"]);

// addCommandContextMembers gives target the members only Pi's command context has (runner.ts createCommandContext:1004-1038): waitForIdle, newSession, fork, navigateTree, switchSession and reload. Pi's createContext() object, which every event, tool and shortcut handler receives, has none of them, so a call through it throws the TypeError of a missing function, and `typeof` says "undefined", whenever it is made. A request's context is a command context only for a command handler and a withSession callback (startRequest, createReplacedSessionContext); the other contexts never get the members, so a context an event handler kept cannot gain them later.
// pig divergence (D617): the Go, Python, Rust and Lisp SDKs have one static Context type with these methods on it and answer a call from another context with a not_a_command_context error; this runtime has Pi's dynamic shape and never sends one.
function addCommandContextMembers(target, context) {
  const members = {
    // runner.ts:993-1016: the command context's methods throw synchronously when stale, so none is async.
    waitForIdle() {
      this.runtime.extensionRuntime.assertActive();
      const operation = this.runtime.call("waitForIdle", {});
      // The command's acknowledgment waits for the call like any other host call of the handler, so a handler that goes on in microtasks once it returned is not taken for suspended (acknowledgeInvocation).
      const owner = this.runtime.activeRequest();
      if (owner) {
        const tracked = operation.then(() => {}, () => {});
        owner.pendingHostCalls.add(tracked);
        void tracked.then(() => owner.pendingHostCalls.delete(tracked));
      }
      return operation;
    },
    newSession(options = {}) {
      this.runtime.extensionRuntime.assertActive();
      const { withSession, setup, ...rest } = options ?? {};
      return this.runtime.callNewSession(rest, setup, withSession);
    },
    fork(entryId, options = {}) {
      this.runtime.extensionRuntime.assertActive();
      const { withSession, ...rest } = options ?? {};
      return this.runtime.callReplacement("fork", { ...rest, entryId }, withSession);
    },
    navigateTree(targetId, options = {}) { this.runtime.extensionRuntime.assertActive(); return this.runtime.call("navigateTree", { ...options, targetId }); },
    switchSession(sessionPath, options = {}) {
      this.runtime.extensionRuntime.assertActive();
      return this.runtime.callReplacement("switchSession", { sessionPath }, options?.withSession);
    },
    reload() {
      this.runtime.extensionRuntime.assertActive();
      // pig additive (D19): Pi's loop runs the reload and the continuation of the command that awaited it in one chain of microtasks (agent-session.ts:3815-3861), so the host reads no input until that command answers or awaits again. A command that awaits after the reload reports it at the loop's next turn (reportCommandYield).
      return this.runtime.call("reload", {}).finally(() => this.runtime.reportCommandYield());
    },
  };
  for (const [name, member] of Object.entries(members)) {
    Object.defineProperty(target, name, { value: member.bind(context), writable: true, enumerable: true, configurable: true });
  }
}

// Ports packages/coding-agent/src/core/extensions/runner.ts: noOpUIContext.
function createNoOpUI(ui) {
  return {
    select: async () => undefined,
    confirm: async () => false,
    input: async () => undefined,
    notify: () => {},
    onTerminalInput: () => () => {},
    setStatus: () => {},
    setWorkingMessage: () => {},
    setWorkingVisible: () => {},
    setWorkingIndicator: () => {},
    setHiddenThinkingLabel: () => {},
    setWidget: () => {},
    setFooter: () => {},
    setHeader: () => {},
    setTitle: () => {},
    custom: async () => undefined,
    pasteToEditor: () => {},
    setEditorText: () => {},
    getEditorText: () => "",
    editor: async () => undefined,
    addAutocompleteProvider: () => {},
    setEditorComponent: () => {},
    getEditorComponent: () => undefined,
    get theme() { return ui.theme; },
    getAllThemes: () => [],
    getTheme: () => undefined,
    setTheme: () => ({ success: false, error: "UI not available" }),
    getToolsExpanded: () => false,
    setToolsExpanded: () => {},
    // pig additive (D60): login validation remains owned by the host.
    setLogin: ui.setLogin,
    // pig divergence (D2): sprite validation remains owned by the host.
    registerSprite: ui.registerSprite,
    onWidthChange: ui.onWidthChange,
    onThemeChange: ui.onThemeChange,
    onToolsExpandedChange: ui.onToolsExpandedChange,
    bell: ui.bell,
    // pig additive (D614): plugin UI mounts go to the host, which answers by what the attached client draws.
    viewAbilities: ui.viewAbilities,
    mountView: ui.mountView,
    updateView: ui.updateView,
    hideView: ui.hideView,
    showView: ui.showView,
    finishView: ui.finishView,
    removeView: ui.removeView,
    viewState: ui.viewState,
    viewDiagnostics: ui.viewDiagnostics,
  };
}

// ownEntry and setOwnEntry read and write a table that is a plain object by its own entries. A name an extension, a file or the host supplies may be a
// member of Object.prototype (constructor, toString, __proto__): `table[name]` answers for it with the inherited member, and `table.__proto__ = value`
// sets the table's prototype and makes no entry. Pi keeps these tables in Maps (the theme's colors, the footer's statuses, the model runtime's providers).
function ownEntry(table, name) {
  return table !== null && table !== undefined && Object.hasOwn(table, name) ? table[name] : undefined;
}
function setOwnEntry(table, name, value) {
  Object.defineProperty(table, name, { value, writable: true, enumerable: true, configurable: true });
}

// withoutProtoMembers copies a JSON value the host sent, leaving out every member named `__proto__`.
function withoutProtoMembers(value) {
  if (Array.isArray(value)) return value.map(withoutProtoMembers);
  if (value === null || typeof value !== "object") return value;
  const copy = {};
  for (const [name, member] of Object.entries(value)) {
    if (name !== "__proto__") copy[name] = withoutProtoMembers(member);
  }
  return copy;
}

// viewArgs builds the argument of a ui.view.mount or ui.view.update call, leaving out the members the caller did not give.
function viewArgs(head, content) {
  const args = {};
  for (const [name, value] of Object.entries({ ...head, ...content })) if (value !== undefined) args[name] = value;
  return args;
}

class RuntimeUI {
  constructor(runtime) {
    bindOwnMethods(this);
    this.runtime = runtime;
    this.theme = new ThemeShim();
  }
  async select(title, options, opts = {}) {
    if (opts?.signal?.aborted) return undefined;
    this.runtime.blockForUser();
    const result = await this.runtime.dialogCall("ui.select", { title, options, opts });
    return result?.ok ? result.selected : undefined;
  }
  async confirm(title, message, opts = {}) {
    if (opts?.signal?.aborted) return false;
    this.runtime.blockForUser();
    const result = await this.runtime.dialogCall("ui.confirm", { title, message, opts });
    // Pi's RPC confirm resolves `"confirmed" in r ? r.confirmed : false`: whatever JSON the client sent, `null` and non-booleans included.
    return result && "confirmed" in result ? result.confirmed : false;
  }
  // An omitted placeholder stays omitted, and an empty one is sent: RPC writes the member for the second only (rpc-mode.ts input).
  async input(title, placeholder, opts = {}) {
    if (opts?.signal?.aborted) return undefined;
    this.runtime.blockForUser();
    const result = await this.runtime.dialogCall("ui.input", { title, placeholder, opts });
    return result?.ok ? result.text : undefined;
  }
  // ExtensionUIContext.notify has an optional type; an omitted one stays omitted (RPC writes no notifyType, rpc-mode.ts notify).
  notify(message, type) { this.runtime.fireAndForget("ui.notify", { message, level: type }); }
  onTerminalInput(handler) {
    if (typeof handler !== "function") {
      throw new TypeError("onTerminalInput requires a handler function");
    }
    // rpc-mode.ts onTerminalInput: raw terminal input is not supported in RPC mode; nothing is registered and no host call is made.
    if (this.runtime.contextValues.mode === "rpc") return () => {};
    return this.runtime.addTerminalInputHandler(handler);
  }
  // Upstream Pi installs headers and footers as component factories whose
  // render(width) runs every frame, so they follow a resize on their own. A pig
  // extension is a subprocess and sends static lines, so a footer keeps the
  // width it was built for until something re-pushes it. This is that trigger.
  // The handler runs after `width` is updated, so it observes the new value.
  onWidthChange(handler) {
    if (typeof handler !== "function") {
      throw new TypeError("onWidthChange requires a handler function");
    }
    return this.runtime.addWidthChangeHandler(handler);
  }
  // pig additive (D19): Pi calls a widget component's invalidate() on a theme change and the component reads ui.theme at its next render; a subprocess extension that pushes rows colored when it built them re-renders from this. The handler receives ui.theme after it took the new palette.
  onThemeChange(handler) {
    if (typeof handler !== "function") {
      throw new TypeError("onThemeChange requires a handler function");
    }
    return this.runtime.addChangeHandler(this.runtime.themeChangeHandlers, handler);
  }
  // pig additive (D19): the original of a widget reads ui.getToolsExpanded() at every frame and Pi redraws on its expand key; the handler receives the new state after getToolsExpanded() reports it.
  onToolsExpandedChange(handler) {
    if (typeof handler !== "function") {
      throw new TypeError("onToolsExpandedChange requires a handler function");
    }
    return this.runtime.addChangeHandler(this.runtime.toolsExpandedChangeHandlers, handler);
  }
  // pig additive (D19): a Pi extension rings the bell by writing BEL to process.stdout, which in this subprocess is not the terminal.
  bell() { this.runtime.fireAndForget("ui.bell", {}); }
  setStatus(key, text) {
    // Upstream mutates FooterDataProvider synchronously before requesting a
    // render. Keep the subprocess replica current before sending the host call
    // so a footer installed on the next statement sees this status exactly
    // once and an existing footer can republish from the new snapshot.
    const footerData = this.runtime.state.footerData ??= {
      gitBranch: "", extensionStatuses: {}, availableProviderCount: 0,
    };
    const statuses = footerData.extensionStatuses ??= {};
    if (text === undefined || text === "") delete statuses[key];
    else setOwnEntry(statuses, key, String(text));
    this.runtime.fireAndForget("ui.setStatus", { key, text });
    if (this.runtime.footerFactory) this.runtime.renderSpecialSurface("footer");
  }
  // rpc-mode.ts: working message, indicator, visibility and the hidden thinking label need the TUI loader and message rendering, so RPC mode makes no host call.
  setWorkingMessage(message) { if (this.runtime.contextValues.mode !== "rpc") this.runtime.fireAndForget("ui.setWorkingMessage", { message }); }
  setWorkingIndicator(options = {}) { if (this.runtime.contextValues.mode !== "rpc") this.runtime.fireAndForget("ui.setWorkingIndicator", options); }
  setWorkingVisible(visible) { if (this.runtime.contextValues.mode !== "rpc") this.runtime.fireAndForget("ui.setWorkingVisible", { visible }); }
  setHiddenThinkingLabel(label) { if (this.runtime.contextValues.mode !== "rpc") this.runtime.fireAndForget("ui.setHiddenThinkingLabel", { label }); }
  setWidget(key, content, options = {}) {
    if (content === undefined || content === null) {
      this.runtime.clearWidget(key);
      return;
    }
    // 0.3.0: replaced by Pi runner wiring
    if (Array.isArray(content)) {
      if (this.runtime.contextValues.mode !== "tui") {
        this.runtime.fireAndForget("ui.setWidget", { key, content, options });
        return;
      }
      this.runtime.setWidgetFactory(key, (_tui, theme) => stringWidget(content, theme), options);
      return;
    }
    if (typeof content === "function") {
      // Pi's RPC mode ignores a component factory without calling it (rpc-mode.ts setWidget); print and JSON have no UI.
      if (this.runtime.contextValues.mode !== "tui") return;
      this.runtime.setWidgetFactory(key, content, options);
      return;
    }
    throw new Error("setWidget content must be a component factory, string array, or undefined");
  }
  // rpc-mode.ts setFooter/setHeader: a custom footer or header needs the TUI, so RPC mode ignores the factory without calling or keeping it.
  setFooter(factory) {
    if (this.runtime.contextValues.mode === "rpc") return;
    this.runtime.specialSurfaceComponents.get("footer")?.component?.dispose?.();
    this.runtime.footerFactory = typeof factory === "function" ? factory : undefined;
    this.runtime.specialSurfaceComponents.delete("footer");
    if (this.runtime.footerFactory) this.runtime.renderSpecialSurface("footer", true);
    else this.runtime.fireAndForget("ui.setFooter", { clear: true });
  }
  setHeader(factory) {
    if (this.runtime.contextValues.mode === "rpc") return;
    this.runtime.specialSurfaceComponents.get("header")?.component?.dispose?.();
    this.runtime.headerFactory = typeof factory === "function" ? factory : undefined;
    this.runtime.specialSurfaceComponents.delete("header");
    if (this.runtime.headerFactory) this.runtime.renderSpecialSurface("header", true);
    else this.runtime.fireAndForget("ui.setHeader", { clear: true });
  }
  // pig additive (D60): Pig accepts typed login data across the subprocess wire.
  async setLogin(definition) { return this.runtime.call("ui.setLogin", definition); }
  // pig divergence (D2): an extension's sprite joins /sprite.
  async registerSprite(definition) { return this.runtime.call("ui.registerSprite", definition); }
  // pig additive (D614): plugin UI mounts. A view is the D107 wire view ({ root: { kind: "text", text } }); the host checks it
  // against what the attached client draws. A failed operation rejects with an Error whose code is invalid, unsupported,
  // limit, stale, terminal or not_found. The reply is { mount: { key, epoch, rev }, state, reason? }.
  viewAbilities() {
    const abilities = this.runtime.viewAbilities;
    return abilities ? structuredClone(abilities) : null;
  }
  // The amendment members ride beside the view: alternatives ([{ when, view, drawing? }], the first whose `when` holds for a
  // client's claims is what that client draws), drawing, a11y, focus and bindings ([{ key | gesture, intent, arg?, name? }],
  // keys and gestures a client turns into intents while the mount holds the focus). The host checks every bound and answers invalid.
  // title is the short text a client labels the mount with; an update replaces it like the rest of the content.
  mountView({ key, slot, target, title, view, intents, assets, fallback, alternatives, drawing, a11y, focus, bindings } = {}) {
    return this.runtime.call("ui.view.mount", viewArgs({ key, slot, target }, { title, view, intents, assets, fallback, alternatives, drawing, a11y, focus, bindings }));
  }
  updateView(mount, { title, view, intents, assets, fallback, alternatives, drawing, a11y, focus, bindings } = {}) {
    return this.runtime.call("ui.view.update", viewArgs({ mount }, { title, view, intents, assets, fallback, alternatives, drawing, a11y, focus, bindings }));
  }
  hideView(mount) { return this.runtime.call("ui.view.hide", { mount }); }
  showView(mount) { return this.runtime.call("ui.view.show", { mount }); }
  // A result (any JSON value, at most 65536 encoded bytes) is the extension's last word on the mount; the reply and
  // viewState carry it back as `result`.
  finishView(mount, result) { return this.runtime.call("ui.view.finish", result === undefined ? { mount } : { mount, result }); }
  removeView(mount) { return this.runtime.call("ui.view.remove", { mount }); }
  viewState(key) { return this.runtime.call("ui.view.state", { key }); }
  // The notices of a mount, oldest first: what the host rejected or ended and what a client could not draw.
  async viewDiagnostics(key) {
    const reply = await this.runtime.call("ui.view.diagnostics", { key });
    if (!reply || !Array.isArray(reply.notices)) throw new Error("ui.view.diagnostics: malformed reply");
    return reply.notices;
  }
  setTitle(title) { this.runtime.fireAndForget("ui.setTitle", { title }); }
  async custom(factory, options = {}) {
    // rpc-mode.ts custom(): RPC mode has no custom UI, so it resolves undefined and the factory never runs; the host call keeps the ui_prompt scope.
    if (this.runtime.contextValues.mode === "rpc") {
      this.runtime.customOverlaySeq += 1;
      await this.runtime.call("ui.custom", { key: `custom-${this.runtime.customOverlaySeq}` });
      return undefined;
    }
    this.runtime.blockForUser();
    return this.runtime.openCustomOverlay(factory, options);
  }
  pasteToEditor(text) { this.runtime.fireAndForget("ui.pasteToEditor", { text }); }
  setEditorText(text) { this.runtime.fireAndForget("ui.setEditorText", { text }); }
  getEditorText() { return this.runtime.state.editorText ?? ""; }
  // An omitted prefill stays omitted, and an empty one is sent: RPC writes the member for the second only (rpc-mode.ts editor).
  async editor(title, prefill) {
    this.runtime.blockForUser();
    const result = await this.runtime.call("ui.editor", { title, prefill });
    return result?.ok ? result.text : undefined;
  }
  addAutocompleteProvider(factory) { this.runtime.autocomplete.add(factory); }
  // 0.3.0: replaced by Pi runner wiring
  // Pi's setEditorComponent: the factory's editor replaces the host's editor
  // (editor-component.mjs); undefined restores it.
  // rpc-mode.ts: RPC mode has no custom editor, so setEditorComponent is a no-op and getEditorComponent answers undefined.
  setEditorComponent(factory) {
    if (this.runtime.contextValues.mode === "rpc") return;
    if (typeof factory !== "function") {
      this.runtime.editorFactory = undefined;
      this.runtime.editorHost.clear();
      return;
    }
    this.runtime.editorFactory = factory;
    this.runtime.editorHost.install(factory);
  }
  getEditorComponent() { return this.runtime.contextValues.mode === "rpc" ? undefined : this.runtime.editorFactory; }
  getAllThemes() { return this.runtime.state.allThemes ?? []; }
  getTheme(name) {
    return themeFromPalette(this.runtime.callSync("ui.getTheme", { name })?.theme);
  }
  setTheme(name) {
    // rpc-mode.ts setTheme: RPC mode cannot switch themes, for a name or a Theme object alike, and never throws.
    if (this.runtime.contextValues.mode === "rpc") return { success: false, error: "Theme switching not supported in RPC mode" };
    const result = this.runtime.callSync("ui.setTheme", { theme: name });
    const palette = this.runtime.callSync("ui.theme")?.theme;
    if (palette) this.runtime.applyThemePalette(palette);
    return result;
  }
  getToolsExpanded() { return this.runtime.state.toolsExpanded ?? false; }
  setToolsExpanded(expanded) { this.runtime.fireAndForget("ui.setToolsExpanded", { expanded }); }
}

// serializeOverlayOptions keeps the pi-tui OverlayOptions fields that can
// cross the process boundary (everything except the visible callback).
function serializeOverlayOptions(opts) {
  if (!opts || typeof opts !== "object") return undefined;
  const out = {};
  const size = (v) => (typeof v === "number" && Number.isFinite(v)) || typeof v === "string";
  for (const k of ["width", "maxHeight", "row", "col"]) if (size(opts[k])) out[k] = opts[k];
  for (const k of ["minWidth", "offsetX", "offsetY"]) {
    if (typeof opts[k] === "number" && Number.isFinite(opts[k])) out[k] = opts[k];
  }
  if (typeof opts.anchor === "string") out.anchor = opts.anchor;
  if (typeof opts.margin === "number" && Number.isFinite(opts.margin)) out.margin = opts.margin;
  else if (opts.margin && typeof opts.margin === "object") {
    const m = {};
    for (const k of ["top", "right", "bottom", "left"]) if (typeof opts.margin[k] === "number") m[k] = opts.margin[k];
    out.margin = m;
  }
  if (opts.nonCapturing) out.nonCapturing = true;
  return Object.keys(out).length ? out : undefined;
}

function parseOverlaySize(value, reference) {
  if (value === undefined) return undefined;
  if (typeof value === "number") return value;
  const match = String(value).match(/^(\d+(?:\.\d+)?)%$/);
  if (match) return Math.floor((reference * parseFloat(match[1])) / 100);
  return undefined;
}

// resolveOverlayWidth is upstream TUI.resolveOverlayLayout's width rule; the
// host compositor (tui.resolveOverlayLayout) resolves the same value.
function resolveOverlayWidth(opts, termWidth) {
  const margin = typeof opts.margin === "number"
    ? { top: opts.margin, right: opts.margin, bottom: opts.margin, left: opts.margin }
    : (opts.margin ?? {});
  const availWidth = Math.max(1, termWidth - Math.max(0, margin.left ?? 0) - Math.max(0, margin.right ?? 0));
  let width = parseOverlaySize(opts.width, termWidth) ?? Math.min(80, availWidth);
  if (opts.minWidth !== undefined) width = Math.max(width, opts.minWidth);
  return Math.trunc(Math.max(1, Math.min(width, availWidth)));
}

// OAuthBridgeCancelled aborts a value-returning login callback when the user
// dismissed the host prompt. It mirrors the Go/Rust/Python SDK cancel sentinels
// and carries Pi's "Login cancelled", the rejection of a cancelled login prompt
// (interactive-mode.ts:6243-6300 showAuthSelect, showAuthPrompt).
class OAuthBridgeCancelled extends Error {
  constructor() {
    super("Login cancelled");
    this.name = "OAuthBridgeCancelled";
  }
}

// Credentials are Pi's complete token objects: provider-owned keys and the exact expires value cross unchanged. A nullish result spreads to an empty object, as `{ ...result, type: "oauth" }` does in provider-composer.ts:289-292.
function oauthCredsToWire(creds) {
  return { ...creds };
}

function oauthCredsFromWire(wire) {
  return { ...wire };
}

// OAuthLoginCallbacks presents the upstream config.oauth callback surface to a
// provider's login() closure and forwards each call to the host over oauth.cb.*.
// Value-returning callbacks resolve the host reply; a host cancel rejects each of
// them with "Login cancelled", as Pi's adaptOAuth routes them to the login
// interaction's prompt (provider-composer.ts:361-364).
class OAuthLoginCallbacks {
  constructor(runtime, signal) {
    this.runtime = runtime;
    this.signal = signal;
  }
  onAuth(info) {
    info = info || {};
    this.runtime.fireAndForget("oauth.cb.onAuth", { url: info.url ?? "", instructions: info.instructions });
  }
  onDeviceCode(info) {
    info = info || {};
    this.runtime.fireAndForget("oauth.cb.onDeviceCode", {
      userCode: info.userCode ?? "",
      verificationUri: info.verificationUri ?? "",
      openBrowserOnConfirm: info.openBrowserOnConfirm,
      copyCodeOnConfirm: info.copyCodeOnConfirm,
      intervalSeconds: info.intervalSeconds,
      expiresInSeconds: info.expiresInSeconds,
    });
  }
  onProgress(message) {
    this.runtime.fireAndForget("oauth.cb.onProgress", { message: String(message ?? "") });
  }
  async onPrompt(prompt) {
    prompt = prompt || {};
    const result = await this.runtime.call("oauth.cb.onPrompt", {
      message: prompt.message ?? "",
      placeholder: prompt.placeholder,
      allowEmpty: prompt.allowEmpty,
    });
    if (result?.cancel) throw new OAuthBridgeCancelled();
    return result?.value ?? "";
  }
  async onSelect(prompt) {
    prompt = prompt || {};
    const result = await this.runtime.call("oauth.cb.onSelect", {
      message: prompt.message ?? "",
      options: (prompt.options ?? []).map((o) => ({ id: o.id, label: o.label })),
    });
    if (result?.cancel) throw new OAuthBridgeCancelled();
    return result?.value ?? "";
  }
  async onManualCodeInput() {
    const result = await this.runtime.call("oauth.cb.onManualCodeInput", {});
    if (result?.cancel) throw new OAuthBridgeCancelled();
    return result?.value ?? "";
  }
}

export class ModelEventStream {
  constructor() {
    this.queue = [];
    this.queueHead = 0;
    this.waiters = [];
    this.terminal = false;
    this.resultPromise = new Promise((resolve) => { this.resolveResult = resolve; });
  }
  push(event) {
    if (this.terminal) return;
    if (event?.type === "done" || event?.type === "error") {
      this.terminal = true;
      this.resolveResult(event.type === "done" ? event.message : event.error);
    }
    const waiter = this.waiters.shift();
    if (waiter) waiter({ value: event, done: false });
    else this.queue.push(event);
    if (this.terminal) {
      for (const pending of this.waiters.splice(0)) pending({ value: undefined, done: true });
    }
  }
  fail(error, model) {
    const message = {
      role: "assistant", content: [], api: model?.api || "", provider: providerIDFromModel(model),
      model: modelIDFromModel(model), usage: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0, totalTokens: 0, cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0, total: 0 } },
      stopReason: "error", errorMessage: error instanceof Error ? error.message : String(error), timestamp: Date.now(),
    };
    this.push({ type: "error", reason: "error", error: message });
  }
  result() { return this.resultPromise; }
  [Symbol.asyncIterator]() {
    return {
      next: () => {
        if (this.queueHead < this.queue.length) {
          const value = this.queue[this.queueHead];
          this.queue[this.queueHead++] = undefined;
          if (this.queueHead === this.queue.length) {
            this.queue = [];
            this.queueHead = 0;
          } else if (this.queueHead >= 1024 && this.queueHead * 2 >= this.queue.length) {
            this.queue = this.queue.slice(this.queueHead);
            this.queueHead = 0;
          }
          return Promise.resolve({ value, done: false });
        }
        if (this.terminal) return Promise.resolve({ value: undefined, done: true });
        return new Promise((resolve) => this.waiters.push(resolve));
      },
    };
  }
}

// Pi resolves terminal capabilities once per process and its extensions share that cache (terminal-image.ts getCapabilities). The host owns the terminal and has resolved them, so seed pi-tui's cache before Pi's theme reads it instead of probing the terminal again (under tmux, a synchronous subprocess). The seed belongs to PiG, not to the extension's environment.
function seedHostTerminalCapabilities() {
  const encoded = process.env.PIG_TERMINAL_CAPABILITIES;
  delete process.env.PIG_TERMINAL_CAPABILITIES;
  if (encoded) applyTerminalCapabilities(JSON.parse(encoded));
}

function applyTerminalCapabilities(caps) {
  if (!caps || typeof caps !== "object") return;
  setTerminalCapabilities({ images: caps.images || null, trueColor: caps.trueColor === true, hyperlinks: caps.hyperlinks === true });
}

// FooterDataProvider is upstream's ReadonlyFooterDataProvider (footer-data-provider.ts:103-163,387): the host's footer data, read from the replicated state.
class FooterDataProvider {
  constructor(runtime) {
    this.runtime = runtime;
  }
  getGitBranch() {
    return this.runtime.state.footerData.gitBranch;
  }
  getExtensionStatuses() {
    return new Map(Object.entries(this.runtime.state.footerData.extensionStatuses || {}));
  }
  getAvailableProviderCount() {
    return this.runtime.state.footerData.availableProviderCount || 0;
  }
  onBranchChange(callback) {
    if (typeof callback !== "function") return () => {};
    this.runtime.branchChangeCallbacks.add(callback);
    return () => this.runtime.branchChangeCallbacks.delete(callback);
  }
}

export class Runtime {
  constructor(entry, nativeProviderObjects = new Map(), providerConfigObjects = new Map(), { name, socket, group = "" } = {}) {
    seedHostTerminalCapabilities();
    // Pi initializes the process theme before loading extension factories.
    if (!globalThis[Symbol.for("@earendil-works/pi-coding-agent:theme")]) initTheme();
    this.entry = entry;
    this.name = name || process.env.PIG_EXT_NAME || basename(entry).replace(/\.[^.]+$/, "");
    this.socketPath = socket || process.env.PIG_EXT_SOCKET;
    // pig additive (D232): the group of the Host that admitted this generation, set before its factory runs and never changed by ready, so a factory-time listener stays on the bus it emits on; "" for a process one Host owns.
    this.group = group;
    this.version = "0.0.0";
    // Pi's per-extension API state (loader.ts createExtensionAPI): event-bus
    // subscriptions made while the factory runs are dropped if it throws.
    this.loadState = "loading";
    this.loadingUnsubscribers = [];
    this.extensionRuntime = createExtensionRuntime();
    this.extensionRuntime.reportError = (error, emitter) => this.reportError(error, emitter);
    this.hostReady = false;
    // readyStateApplied is set once the ready frame's state is applied: a state the host pushed after it is newer, and one applied before it would be overwritten by it.
    this.readyStateApplied = false;
    this.markdownTransformer = undefined;
    this.markdownMessageTypes = undefined;
    // PiG-only: whether this extension owns the thinking runs of assistant messages. Recorded during load, carried by the register frame; later calls go to the host.
    this.ownsThinkingRuns = false;
    this.requestContext = new AsyncLocalStorage();
    // withSession callbacks of replacement calls in flight, by the handle the call names.
    this.withSessionCallbacks = new Map();
    this.nextWithSessionHandle = 0;
    this.setupCallbacks = new Map();
    this.nextSetupHandle = 0;
    this.activeRequests = new Map();
    // requestRecords holds each outstanding host request's ownership record.
    this.requestRecords = new Map();
    // An OAuth refresh signal the extension may keep after its request settles: the request's caller can still abort it. The entry holds the signal weakly and reaches the controller through the signal, so it lives exactly as long as the extension's reference.
    this.retainedSignals = new Map();
    this.signalControllers = new WeakMap();
    this.signalRegistry = new FinalizationRegistry(id => this.releaseRetainedSignal(id));
    this.requestTasks = new Set();
    this.providerTransport = new AbortController();
    this.handlers = new Map();
    this.nextHandlerId = 1;
    this.tools = new Map();
    // Registrations made while the factory runs. Upstream queues them and applies them in order when the factory succeeds (loader.ts:259-262, 456-497), so a queued unregister removes an earlier queued registration. The Host applies them when it accepts this extension.
    this.mcpServersPending = new Map();
    this.virtualModelsPending = [];
    // The unregistrations the factory made, in call order. Pi filters the runtime-wide queue of models registered before the runner binds (loader.ts:228-232); the Host applies these to it.
    this.virtualModelUnregistrations = [];
    // The virtual models this extension registered, by provider and id. The declaration travels to the Host; the route stays here and runs when the Host routes a request (loader.ts:480-490).
    this.virtualModels = new Map();
    // ctx.executeTool calls in flight, by the id the Host knows them by.
    this.nestedCalls = new Map();
    // BashOperations objects a user_bash reply named by handle; the host releases one when it drops the object.
    this.bashOperations = new Map();
    this.bashOperationsSeq = 0;
    this.nextExecuteId = 1;
    this.nextExecId = 1;
    this.nextDialogId = 1;
    // Raw terminal-input handlers, consulted synchronously while the host
    // waits for a consume decision. Empty means the host never round-trips.
    this.terminalInputHandlers = [];
    this.widthChangeHandlers = [];
    // pig additive (D19): subscribers to the host's theme and tool-expansion changes, and the pi.onLoaded handlers. themeSignature and toolsExpandedKnown say the host has sent a first value, so a later different one is a change.
    this.themeChangeHandlers = [];
    this.toolsExpandedChangeHandlers = [];
    this.themeSignature = undefined;
    this.toolsExpandedKnown = false;
    this.loadedHandlers = [];
    this.viewIntentHandler = undefined;
    this.viewAbilities = null;
    // viewAbilitiesSignature is the JSON of the replicated abilities ("" for none) and viewAbilitiesKnown says the host sent a state, so a later different value is a change for the pi.onViewAbilities handlers.
    this.viewAbilitiesSignature = "";
    this.viewAbilitiesKnown = false;
    this.viewAbilitiesHandlers = [];
    this.viewAbilitiesDelivery = Promise.resolve();
    this.loadedPromise = undefined;
    this.commands = new Map();
    this.shortcuts = new Map();
    this.flags = new Map();
    this.flagRegistrations = [];
    this.flagValues = new Map();
    this.providers = new Map();
    this.oauthProviders = new Map();
    this.providerStreams = new Map();
    // The image and classifier implementations of each provider config (types.ts:1896-1903). They cannot cross the process boundary: the register frame names their APIs and the host calls back with provider_operation.
    this.providerOperations = new Map();
    // The refreshModels callback of each provider config (types.ts:1930): it cannot cross the process boundary, the register frame says it exists (refresh_models) and the host calls back with provider_operation.
    this.providerRefreshModels = new Map();
    // registeredProviderConfigs holds the provider configs this extension
    // registered, merged per upstream registerProvider, and nativeProviders
    // the provider objects it registered (upstream registerNativeProvider).
    this.registeredProviderConfigs = new Map();
    this.nativeProviders = new Map();
    this.nativeProviderKeys = new WeakMap();
    this.nativeProviderCallbacks = new Map();
    this.providerUpdates = new Map();
    this.providerObjectCallbacks = new Map();
    this.remoteProviderObjects = new Map();
    this.providerLeases = new FinalizationRegistry(reference => {
      if (!this.conn || this.conn.closed) return;
      this.conn.send({ type: "call", call: { method: "provider.release", args: reference } });
    });
    // pig additive (D19): members of one Node cell retain native Provider identity without serializing callbacks.
    this.nativeProviderObjects = nativeProviderObjects;
    // Pi keeps one effective registered configuration root per provider (model-runtime.ts:438-443,753-766). Members of one Node cell share that root and its original children, functions and descriptors.
    this.providerConfigObjects = providerConfigObjects;
    // Entries ctx.sessionManager.appendCustomEntry showed that the host's
    // replicated log does not hold yet and has not refused.
    this.pendingEntries = [];
    // The sequence the host numbered the message of each recent message entry by (SessionStatePayload.messageEntries), by entry id, so the entry gets the object its event carried (bindEntryMessage) whenever this process sees the entry, in a page or in the session file.
    this.entrySeqs = new Map();
    // After the register frame the host has this extension's providers, and
    // a registration applies immediately, as after upstream's bindCore.
    this.providersSent = false;
    // The host registry snapshot behind ctx.modelRegistry's reads.
    this.registryState = { providers: {}, registered: [] };
    this.registryProviders = new Map();
    this.renderers = new Map();
    this.entryRenderers = new Map();
    this.toolRendererResolvers = [];
    this.resolvedToolRenderers = new Map();
    this.resolvedToolRendererCount = 0;
    // Upstream ToolExecutionComponent keeps one renderer state per tool card,
    // shared by renderCall and renderResult, and each renderer's last
    // component. The host names the card and releases it when the card is gone.
    this.toolRenderCards = new Map();
    // A custom message or entry the host displays keeps its message object and the component its renderer last returned here, as Pi's does: the
    // renderer's WeakMap keys on the same object on every rebuild, and a click reaches the component that was drawn. The host names the message and
    // releases it when the transcript drops it.
    this.renderedComponents = new Map();
    this.modelStreams = new Map();
    this.modelStreamCallbacks = new Map();
    // ctx.modelRegistry's catalog and this extension's own copies of the models it has read (modelFor), every model once it has read them all.
    this.catalog = emptyCatalog;
    this.models = new Map();
    this.modelsComplete = true;
    // The registry the Host last published: its catalog and its provider, error and registration state. ctx.modelRegistry reads catalog and registryState, which are these until this process writes the registry (holdRegistryWrite).
    this.hostCatalog = emptyCatalog;
    this.hostRegistry = this.registryState;
    this.registryHolds = new Map();
    // The virtual-model registrations and removals this process made that the Host's snapshot does not show yet, by provider and id (holdVirtualWrite).
    this.virtualWrites = new Map();
    this.nextModelStreamId = 1;
    this.footerFactory = undefined;
    this.headerFactory = undefined;
    this.widgets = new Map();
    this.customOverlays = new Map();
    this.branchChangeCallbacks = new Set();
    this.specialSurfaceComponents = new Map();
    this.specialSurfaceSeq = 0;
    this.customOverlaySeq = 0;
    this.ready = { cwd: process.cwd(), width: 80, model: "" };
    this.runSignal = undefined;
    this.sessionLogRequested = false;
    this.sessionLogGeneration = 0;
    this.sessionLogSync = undefined;
    // Whether this extension has changed the active tools or registered a tool since it loaded. The Host pushes the system prompt and its options with the next event, after the handler that wrote them, so from the first write on a read asks the Host instead of the push (Pi's getters read the Session, agent-session.ts:1474-1476, 3495-3496).
    this.promptWritten = false;
    this.state = {
      commands: [],
      thinkingLevel: "",
      model: undefined,
      session: { sessionId: "", sessionName: "", sessionFile: "", leafId: "", entries: [] },
      isIdle: true,
      projectTrusted: true,
      hasPendingMessages: false,
      editorText: "",
      toolsExpanded: false,
      allThemes: [],
      systemPrompt: "",
      systemPromptOptions: {},
      flags: {},
      hasUI: false,
      // pig additive (D107): a D91 frontend draws the interactive mode (StatePayload.frontend); surfaces derive views only then.
      frontend: false,
      // Replicated by the Host: pi.getSettings() reads it (StatePayload.settings). The MCP server registry and ctx.tools are read from the Host when they are read.
      settings: undefined,
      footerData: { gitBranch: null, extensionStatuses: {}, availableProviderCount: 0 },
    };
    this.autocomplete = new AutocompleteRuntime(this);
    // pig additive (D107): image refs whose bytes this connection has sent; ui.view.evicted forgets them.
    this.viewImageRefs = new Set();
    this.ui = new RuntimeUI(this);
    // 0.3.0: replaced by Pi runner wiring
    this.editorHost = new EditorComponentHost(this);
    this.editorFactory = undefined;
    this.keybindingTable = undefined;
    this.noOpUI = createNoOpUI(this.ui);
    this.ctx = new RuntimeContext(this);
    this.api = this.buildAPI();
    setRuntime(this);
  }

  // Ports packages/coding-agent/src/core/extensions/loader.ts (factory API guards).
  buildAPI() {
    // Upstream createExtensionRuntime: action methods throw while the factory
    // runs, before the runtime is bound to the host.
    const action = (fn) => (...args) => {
      if (!this.conn || !this.hostReady) throw new Error("Extension runtime not initialized. Action methods cannot be called during extension loading.");
      return fn(...args);
    };
    const active = (fn) => (...args) => {
      // upstream: packages/coding-agent/src/core/extensions/loader.ts:createExtensionAPI
      if (this.loadState === "failed") throw new Error(`Extension "${this.entry}" failed to load and its API is no longer active.`);
      this.extensionRuntime.assertActive();
      return fn(...args);
    };
    const api = {
      on: (event, handler) => this.on(event, handler),
      registerTool: (definition) => this.registerTool(definition),
      registerCommand: (name, definition) => this.registerCommand(name, definition),
      registerShortcut: (key, definition) => this.registerShortcut(key, definition),
      registerFlag: (name, definition) => this.registerFlag(name, definition),
      // pig additive (D19): runs handler(ctx) once the runtime registered and has its state, before it serves a request.
      onLoaded: (handler) => {
        if (typeof handler !== "function") throw new TypeError("onLoaded requires a handler function");
        this.loadedHandlers.push(handler);
      },
      // pig additive (D614): answers the intents of this extension's mounts. handler({ mount, rev, nodeKey, intent, arg, ticket, signal }, ctx)
      // returns { outcome: "done" | "refused" | "failed", answer?, error? } (a bare value is the answer of a done outcome). signal aborts
      // when the host cancels a cancellable intent; an answer after that is dropped.
      onViewIntent: (handler) => {
        if (typeof handler !== "function") throw new TypeError("onViewIntent requires a handler function");
        this.viewIntentHandler = handler;
      },
      // pig additive (D614): handler(abilities, ctx) runs when what the attached client draws changed: the first client attached, the
      // abilities changed, or the last client left (abilities is null; a client that draws no slot is a record with no slots). ctx.ui.viewAbilities()
      // already reports the new value, so a mount made in the handler is checked against that client. The state the extension starts in is not a
      // change, and a session no client attaches to never runs the handler. Handlers run in registration order, one change at a time; the host
      // does not wait for them.
      onViewAbilities: (handler) => {
        if (typeof handler !== "function") throw new TypeError("onViewAbilities requires a handler function");
        this.viewAbilitiesHandlers.push(handler);
      },
      registerMessageRenderer: (customType, handler) => this.registerMessageRenderer(customType, handler),
      registerEntryRenderer: (customType, handler) => this.registerEntryRenderer(customType, handler),
      registerMarkdownTransformer: (transformer, options) => {
        this.markdownTransformer = transformer;
        // Pi eebd5d90: options?.messageTypes ?? the default transcript types.
        this.markdownMessageTypes = options?.messageTypes ? [...options.messageTypes] : undefined;
      },
      // pig additive (D214): the extension owns the thinking runs of assistant messages; recorded while loading, a host call afterwards.
      ownThinkingRuns: (enabled = true) => {
        if (typeof enabled !== "boolean") throw new TypeError("ownThinkingRuns requires a boolean");
        this.ownsThinkingRuns = enabled;
        if (this.providersSent) this.fireAndForget("ownThinkingRuns", { enabled });
      },
      registerToolRenderer: (resolver) => this.registerToolRenderer(resolver),
      registerProvider: (name, config) => this.registerProvider(name, config),
      unregisterProvider: (name) => this.unregisterProvider(name),
      // agent-session.ts sendCustomMessage appends an idle, non-triggering message to the in-process log before pi.sendMessage returns, so a read in the same handler sees it; a triggering or nextTurn message stays fire-and-forget.
      sendMessage: action((message, options = {}) => {
        this.reportCommandYield();
        if (options?.deliverAs === "nextTurn") return this.fireAndForget("sendMessage", { message, options });
        // A triggering message marks the Session busy before pi.sendMessage returns (agent-session.ts sendCustomMessage awaits _startRun, which sets _isAgentRunActive before its first await), and Pi's loop runs nothing else until the code that sent it, a handler or a timer's or an I/O callback, awaits or returns. The host holds its isIdle answer busy, for every extension, from the send until this code yields (Host.syncRuns): the send carries a token and the first microtask checkpoint reports it (reportHandlerYield), whichever code sent. The Session holds back a message sent while the agent_settled handlers run (agent-session.ts:2344-2349) and stays idle: there the answer is the Host's and nothing is held.
        if (options?.triggerTurn) {
          const idle = this.state.isIdle;
          const token = uuid("y");
          try { this.writeSync("sendMessage", { message, options, yield_token: token }); }
          catch (err) {
            if (!isHostCancellation(err)) {
              try { diagnose(`pig: host call sendMessage failed: ${err && err.message ? err.message : String(err)}\n`); } catch {}
            }
            return;
          }
          if (this.activeRequest()?.event === "agent_settled") this.state.isIdle = this.callSync("isIdle")?.idle === true;
          else {
            if (idle) this.state.isIdle = false;
            this.reportHandlerYield(token);
          }
          return;
        }
        try { this.writeSync("sendMessage", { message, options }); }
        catch (err) {
          if (!isHostCancellation(err)) {
            try { diagnose(`pig: host call sendMessage failed: ${err && err.message ? err.message : String(err)}\n`); } catch {}
          }
          return;
        }
        this.adoptHostLeafEntry((candidate) => candidate.type === "custom_message" && candidate.customType === message?.customType);
      }),
      sendUserMessage: action((content, options = {}) => {
        this.reportCommandYield();
        // Pi reports a refused pi.sendUserMessage from a catch callback, after the run of the code that sent it (agent-session.ts:3552-3555). Only a message that names no delivery can be refused (:2240-2244), so only that send carries the token whose yield tells the host the run ended (Host.syncReports).
        if (options?.deliverAs) return this.fireAndForget("sendUserMessage", { content, options });
        const token = uuid("y");
        this.fireAndForget("sendUserMessage", { content, options, yield_token: token });
        this.reportHandlerYield(token);
      }),
      // Upstream appends to the in-process log at once (agent-session.ts:3406-3411), so a read in the same handler sees the entry.
      appendEntry: action((customType, data) => { this.contextValues.sessionManager.appendCustomEntry(customType, data, true); }),
      appendUsage: action((record) => { this.fireAndForget("appendUsage", record ?? {}); }),
      messageRole: (data) => Runtime.messageRole(data),
      messageText: (data) => Runtime.messageText(data),
      getSessionName: action(() => this.state.session?.sessionName || undefined),
      // Upstream appends the session_info and label entries to the in-process log at once (agent-session.ts setSessionName, session-manager.ts appendLabelChange, which throws to the caller for an unknown entry), so the host's answer is awaited and its entry adopted. setSessionName's session_info_changed starts nested in the wait, as upstream runs it inside the call.
      setSessionName: action((name) => {
        this.writeSync("setSessionName", { name });
        const entry = this.adoptHostLeafEntry((candidate) => candidate.type === "session_info");
        if (entry) this.state.session.sessionName = entry.name ?? "";
      }),
      setLabel: action((entryId, label) => {
        this.writeSync("setLabel", { entryId, label });
        this.adoptHostLeafEntry((candidate) => candidate.type === "label" && candidate.targetId === entryId);
      }),
      exec: (command, args = [], options = undefined) => this.exec({ command, args, options }),
      getFlag: (name) => {
        if (!this.flags.has(name)) return undefined;
        return (Object.hasOwn(this.state.flags, name) ? this.state.flags[name] : undefined) ?? this.flagValues.get(name);
      },
      getActiveTools: action(() => this.callSync("getActiveTools")?.tools || []),
      // Tool registries can change in another extension while this handler is running.
      // The host call also carries PiG's legacy per-tool "source" for the Go,
      // Rust and Python SDKs; Pi's ToolInfo has only sourceInfo, so drop it.
      // A function cannot cross the wire, so the host marks a tool whose definition has reachesTools (agent-session.ts:1507), and
      // the mark becomes a function, in the mark's member position, that runs the hook through the host.
      getAllTools: action(() => (this.callSync("getAllTools")?.tools || []).map(({ source: _legacySource, ...tool }) => (tool.reachesTools === true ? { ...tool, reachesTools: (input) => this.callSync("tool.reachesTools", { tool: tool.name, input }) } : tool))),
      // loader.ts:411-414: a copy of the effective settings, from the state the Host replicated.
      getSettings: action(() => {
        if (this.state.settings === undefined) throw new Error("settings are not available: the host has not sent them");
        return structuredClone(this.state.settings);
      }),
      registerMcpServer: (name, config) => this.registerMcpServer(name, config),
      unregisterMcpServer: (name) => this.unregisterMcpServer(name),
      getMcpServers: () => this.getMcpServers(),
      registerVirtualModel: (model) => this.registerVirtualModel(model),
      unregisterVirtualModel: (provider, id) => this.unregisterVirtualModel(provider, id),
      getCommands: action(() => structuredClone(this.state.commands || [])),
      getThinkingLevel: action(() => this.state.thinkingLevel || ""),
      setThinkingLevel: action((level) => {
        this.state.thinkingLevel = effectiveThinkingLevel(this.state.model, level);
        this.fireAndForget("setThinkingLevel", { level });
      }),
      setActiveTools: action((tools) => {
        const operation = this.fireAndForget("setActiveTools", { tools });
        if (operation) {
          setActiveToolsInFlight++;
          operation.finally(() => { setActiveToolsInFlight--; });
        }
        this.promptWritten = true;
      }),
      setModel: async (model) => {
        if (!this.conn || !this.hostReady) throw new Error("Extension runtime not initialized");
        // The Session takes the object as given (agent-session.ts setModel: `this.agent.state.model = model`), so the whole object crosses, with the members the extension left on it.
        const result = await this.call("setModel", { model });
        if (result?.error) throw new Error(result.error);
        return result?.success === true;
      },
      // loader.ts createExtensionAPI events: the shared bus, with on()
      // returning the unsubscribe function.
      events: {
        emit: active((channel, data) => {
          // pig divergence (D83): listeners in other realms reach the original payload through xref proxies; independent tasks across realms are ordered by timing.
          busFor(this.group).emit(this, channel, data);
        }),
        on: active((channel, handler) => {
          // loader.ts:537-551: a throwing handler is reported like other extension errors. The event bus would print it with console.error, which draws over the interactive TUI (Pi #11264).
          const bus = busFor(this.group);
          const reportingHandler = async (data) => {
            // pig additive (D19): on the in-heap bus this wrapper runs inside the emit of the runtime that emitted, and Pi reports its error there, before that emit and the command around it return. The emitter is read here, in the synchronous part, so a rejection that comes after an await reports through the same runtime (Runtime.reportError).
            const emitter = bus.emitting;
            try {
              await handler(data);
            } catch (error) {
              this.extensionRuntime.reportError({
                extensionPath: this.entry,
                event: `events:${channel}`,
                error: error instanceof Error ? error.message : String(error),
                stack: error instanceof Error ? error.stack : undefined,
              }, emitter);
            }
          };
          const unsubscribe = this.extensionRuntime.trackEventBusSubscription(bus.on(this, channel, reportingHandler));
          if (this.loadState === "loading") this.loadingUnsubscribers.push(unsubscribe);
          return unsubscribe;
        }),
      },
    };
    // Guard before invoking even async methods so a failed API throws synchronously, as Pi does.
    for (const [name, method] of Object.entries(api)) {
      if (typeof method === "function" && name !== "messageRole" && name !== "messageText") api[name] = active(method);
    }
    return api;
  }

  // commitLoad and discardLoad end the factory's loading state as Pi's
  // loader does on success and on a throw.
  commitLoad() {
    if (this.loadState !== "loading") return;
    this.loadState = "active";
    this.loadingUnsubscribers = [];
    for (const [id, config] of this.registeredProviderConfigs) this.transferProviderOwnership(id, config);
    for (const provider of this.nativeProviders.values()) {
      this.transferProviderOwnership(provider.id, undefined);
      this.nativeProviderObjects.set(provider.id, { owner: this, provider });
    }
  }

  // registeredProviderConfig returns the effective configuration root this process retains for a provider: the cell's shared root once this member is active, else its own loading-time root.
  registeredProviderConfig(name) {
    return this.loadState === "active" ? this.providerConfigObjects.get(name)?.config : this.registeredProviderConfigs.get(name);
  }

  // A registration or unregister by another member of the cell replaces this member's local ownership of the provider without a host call.
  forgetProviderOwnership(name) {
    this.registryProviders.delete(name);
    this.providers.delete(name);
    this.providerStreams.delete(name);
    this.providerOperations.delete(name);
    this.providerRefreshModels.delete(name);
    this.oauthProviders.delete(name);
    this.registeredProviderConfigs.delete(name);
    this.nativeProviders.delete(name);
  }

  // providerConfigRef encodes an effective root for the Host, which lends it to readers in other processes (model-runtime.ts:438-443).
  providerConfigRef(root) {
    this.ensureXrefHello();
    return xrefRealm.encode(root);
  }

  // Registrations made while loading reach the Host in the handshake; their roots follow once it is complete.
  publishProviderConfigRefs() {
    if (this.providerConfigRefsPublished) return;
    this.providerConfigRefsPublished = true;
    for (const [name, root] of this.registeredProviderConfigs) {
      if (this.providers.has(name)) this.fireAndForget("provider.configRef", { name, configRef: this.providerConfigRef(root) });
    }
  }

  // A registration in this process merges over another process's effective root only through its xref; a native SDK author's snapshot is not merged.
  foreignProviderConfigForMerge(name) {
    return this.registryState.registered?.some((entry) => entry.name === name && entry.config) ? this.foreignProviderConfig(name) : undefined;
  }

  // foreignProviderConfig returns another process's effective root through its xref, or undefined when the Host holds none for the provider.
  foreignProviderConfig(name) {
    if (!this.connection()) return undefined;
    const result = this.xrefCall("provider.config", { name });
    return result?.ref ? xrefRealm.decode(result.ref) : undefined;
  }

  // transferProviderOwnership records this member as the cell's owner of a provider root.
  transferProviderOwnership(name, config) {
    const previous = this.providerConfigObjects.get(name)?.owner ?? this.nativeProviderObjects.get(name)?.owner;
    if (previous && previous !== this) previous.forgetProviderOwnership(name);
    this.nativeProviderObjects.delete(name);
    if (config) this.providerConfigObjects.set(name, { owner: this, config });
    else this.providerConfigObjects.delete(name);
  }

  discardLoad() {
    if (this.loadState !== "loading") return;
    this.loadState = "failed";
    for (const unsubscribe of this.loadingUnsubscribers.splice(0)) unsubscribe();
  }

  // Retain callable identities for host-owned dispatch snapshots; removal changes the host's next snapshot, not an already admitted invocation.
  on(event, handler) {
    const bucket = this.handlers.get(event) ?? [];
    const entry = { id: this.nextHandlerId++, handler, removed: false };
    bucket.push(entry);
    this.handlers.set(event, bucket);
    if (this.conn) this.fireAndForget("event.subscribe", { event, handlerId: entry.id });
    return () => {
      if (entry.removed) return;
      entry.removed = true;
      if (this.conn) this.fireAndForget("event.unsubscribe", { event, handlerId: entry.id });
      this.loadHighlightLanguagesAfterStartup();
    };
  }

  // Starts the highlight.js load once no startup event this extension handles is still to come: finished is the event whose handling just
  // ended, and an event the extension no longer has a handler for is not awaited.
  loadHighlightLanguagesAfterStartup(finished) {
    if (!this.highlightAfter) return;
    this.highlightAfter.delete(finished);
    for (const event of this.highlightAfter) {
      if (!this.handlers.get(event)?.some((entry) => !entry.removed)) this.highlightAfter.delete(event);
    }
    if (this.highlightAfter.size > 0) return;
    this.highlightAfter = undefined;
    void loadAllHighlightLanguages(() => highlightLoadGate.wait());
  }

  registerTool(definition) {
    if (typeof definition.parameters !== "object" || definition.parameters === null || Array.isArray(definition.parameters)) {
      throw new Error(`Tool "${definition.name}" registered by extension "${this.entry}" must define an object parameter schema.`);
    }
    this.tools.set(definition.name, definition);
    if (this.conn) {
      registerToolWaits++;
      try { this.callSync("registerTool", this.toolDeclaration(definition)); }
      finally { registerToolWaits--; }
      this.promptWritten = true;
    }
  }

  // A host call the factory may make before the extension registers: it opens the connection a loading factory needs, as the shared event bus does.
  factoryCall(method, args) {
    if (this.conn) return this.callSync(method, args);
    this.ensureConnectionSync();
    return this.earlyConn.callSync(method, args, "");
  }

  // loader.ts:411-414: pi.exec spawns the child whenever it is called. A callback the factory scheduled can call it after the factory returned and before the registered connection exists, while connect() opens it. That call waits for the register frame and runs as the loader's exec; opening a second connection would leave the call or the registration on a socket the Host does not read.
  //
  // core/exec.ts:46-52 kills the child when options.signal aborts, and the call has no other signal. An AbortSignal cannot cross the process boundary: the call names itself by an exec id and carries ownSignal, which detaches it from the calling request, and the abort reaches the Host as exec.cancel.
  exec(request) {
    // core/exec.ts rejects an invalid maxBuffer before it spawns. NaN and the infinities would reach the Host as null, which means undefined, so the check runs here with the runtime's own limit.
    const maxBuffer = request.options?.maxBuffer;
    if (maxBuffer != null && (!Number.isInteger(maxBuffer) || maxBuffer < 0 || maxBuffer > bufferConstants.MAX_STRING_LENGTH)) {
      return Promise.reject(new RangeError(`maxBuffer must be an integer between 0 and ${bufferConstants.MAX_STRING_LENGTH} bytes`));
    }
    const signal = request.options?.signal;
    if (!signal || typeof signal.addEventListener !== "function") return this.execCall(request, false, () => {});
    const { signal: _signal, ...options } = request.options;
    const execId = `x${this.nextExecId++}`;
    let stopListening;
    // After the call is sent: the Host applies a cancel only after the call it names started the child, so a signal that aborted already still spawns the child and then kills it, as exec.ts does.
    const sent = () => {
      const cancel = () => { this.cancelExec(execId); };
      if (signal.aborted) cancel();
      else {
        signal.addEventListener("abort", cancel, { once: true });
        stopListening = () => signal.removeEventListener("abort", cancel);
      }
    };
    return this.execCall({ ...request, options, execId, ownSignal: true }, true, sent).finally(() => stopListening?.());
  }

  execCall(request, detached, sent) {
    if (this.conn) { const result = this.call("exec", request, { detached }); sent(); return result; }
    if (this.loadState === "loading") { const result = this.loadingExec(request); sent(); return result; }
    if (this.connecting) return this.connecting.then(() => { const result = this.call("exec.loading", request, { detached }); sent(); return result; });
    const result = this.call("exec", request, { detached });
    sent();
    return result;
  }

  // The abort of an exec call's signal. It has no failure path, as exec.ts's abort listener has none: a call that ended or a connection that closed leaves nothing to cancel.
  cancelExec(execId) {
    const connection = this.conn ?? this.earlyConn;
    if (!connection || connection.closed) return;
    const cancelled = connection === this.conn ? connection.call("exec.cancel", { execId }, "") : connection.callAppliedOnReceipt("exec.cancel", { execId });
    cancelled.catch(() => {});
  }

  // loader.ts:411-414 gives a loading factory an exec that spawns the child itself, with no session bound. The Host runs it in the loader's working directory over the connection the factory opened. The Host's reply is applied when it arrives: nothing reads this connection's queue before the register frame, and the factory awaits the call.
  loadingExec(args) {
    this.ensureConnectionSync();
    return this.earlyConn.callAppliedOnReceipt("exec.loading", args);
  }

  // pig additive (D19): a file mutation queue call (shims/file-mutation-queue-bridge.mjs). Pi's queue is a module-level map every extension shares, so a factory may use it while it loads: like exec, the call opens the loading connection and is applied when its reply arrives. The call is detached from the request that makes it: an aborted request does not end the wait for the file or the release of its turn, as Pi's queue does not.
  fileMutation(method, args) {
    const owner = method === "fileMutation.enter" ? this.activeRequest() : undefined;
    if (owner?.windowSettled) {
      const settled = owner.windowSettled;
      owner.windowSettled = undefined;
      return settled.then(() => this.fileMutation(method, args));
    }
    if (this.conn) return this.call(method, args, { detached: true });
    if (this.loadState === "loading") {
      this.ensureConnectionSync();
      return this.earlyConn.callAppliedOnReceipt(method, args);
    }
    if (this.connecting) return this.connecting.then(() => this.call(method, args, { detached: true }));
    return this.call(method, args, { detached: true });
  }

  // loader.ts:456-468. The Host validates the config with Pi's own rules and refuses a name another extension owns, and Pi does both when the call is made: the throw reaches the factory, which may catch it. A registration the factory makes is queued once it passed, and reaches the Host in the register frame, as Pi commits it when the factory returns; later ones apply at once.
  registerMcpServer(name, config) {
    const declaration = { name, config: structuredClone(config) };
    // A replaced name keeps its position, as the registry's Map does (mcp-servers.ts:212-215).
    if (!this.conn) {
      this.factoryCall("mcpServers.check", declaration);
      this.mcpServersPending.set(name, declaration.config);
      return;
    }
    this.callSync("registerMcpServer", declaration);
  }

  // loader.ts:472-475. A server another extension registered is left alone by the Host.
  unregisterMcpServer(name) {
    if (!this.conn) {
      this.mcpServersPending.delete(name);
      return;
    }
    this.callSync("unregisterMcpServer", { name });
  }

  // loader.ts:475-478. The live registry: the servers earlier-loaded extensions committed, and not the ones this factory has only queued.
  getMcpServers() {
    return this.factoryCall("getMcpServers", {})?.servers ?? [];
  }

  // loader.ts:480-490. The declaration carries the VirtualModelDefinition fields but route (virtual-models.ts:84-102); the Host calls the route with virtual_model_route. Pi ignores any other property of the object, so none travels: the Host rejects unknown register-frame fields.
  registerVirtualModel(model) {
    const declaration = {
      provider: model.provider,
      id: model.id,
      name: model.name,
      thinkingLevels: model.thinkingLevels,
      contextWindow: model.contextWindow,
      maxTokens: model.maxTokens,
      input: model.input,
    };
    const key = JSON.stringify([model.provider, model.id]);
    const previous = this.virtualModels.get(key);
    this.virtualModels.set(key, model);
    if (!this.conn) {
      this.virtualModelsPending.push(declaration);
      return;
    }
    try {
      this.callSync("registerVirtualModel", declaration);
    } catch (error) {
      if (previous === undefined) this.virtualModels.delete(key);
      else this.virtualModels.set(key, previous);
      throw error;
    }
    this.holdVirtualWrite(declaration.provider, declaration.id, declaration);
  }

  // loader.ts:492-495.
  unregisterVirtualModel(provider, id) {
    const key = JSON.stringify([provider, id]);
    if (!this.conn) {
      this.virtualModelsPending = this.virtualModelsPending.filter((declaration) => declaration.provider !== provider || declaration.id !== id);
      this.virtualModelUnregistrations.push({ provider, id });
    } else {
      this.callSync("unregisterVirtualModel", { provider, id });
      this.holdVirtualWrite(provider, id, undefined);
    }
    this.virtualModels.delete(key);
  }

  // runner.ts:952-985 (createToolContext). The context of a tool call also lists the tools executeTool can call and runs one. An explicit signal replaces the calling tool's, so the call is not tied to the calling request; without one the Host cancels the call with the request.
  addToolContext(ctx, toolCallId, toolCallIndex, params) {
    const runtime = this;
    return Object.defineProperties(ctx, {
      // pig additive (D19): the call's position among the tool calls of the assistant message that issued it (its batch); undefined for a call no assistant message issued, such as a nested executeTool call.
      toolCallIndex: { value: typeof toolCallIndex === "number" ? toolCallIndex : undefined, enumerable: true },
      // pig additive (D19): the JSON text of the call's arguments, members in the order the model wrote them. Pi's execute params is that object; this is its JSON.stringify.
      toolInput: { value: JSON.stringify(params), enumerable: true },
      tools: {
        get() {
          runtime.extensionRuntime.assertActive();
          return runtime.callSync("getCallableTools")?.tools ?? [];
        },
      },
      executeTool: {
        value: async (name, args, options = {}) => {
          runtime.extensionRuntime.assertActive();
          return runtime.executeTool(toolCallId, name, args, options ?? {});
        },
      },
    });
  }

  async executeTool(toolCallId, name, args, options) {
    const executeId = `e${this.nextExecuteId++}`;
    // runner.ts:979-981 (`options.signal ?? signal`): a null or undefined signal leaves the call with the calling tool's.
    const signal = options.signal ?? undefined;
    const nested = { onUpdate: typeof options.onUpdate === "function" ? options.onUpdate : undefined, signal, hasFailure: false, failure: undefined };
    this.nestedCalls.set(executeId, nested);
    const payload = { callerId: toolCallId, name, args, executeId, ...(nested.onUpdate ? { wantsUpdates: true } : {}), ...(signal !== undefined ? { ownSignal: true } : {}) };
    let stopListening;
    try {
      const outcome = this.call("executeTool", payload, { detached: signal !== undefined });
      if (signal !== undefined) {
        // After the call is sent: the Host applies a cancel only after the call it names started.
        const cancel = () => { this.conn?.call("executeTool.cancel", { executeId }, "").catch(() => {}); };
        if (signal.aborted) cancel();
        else {
          signal.addEventListener("abort", cancel, { once: true });
          stopListening = () => signal.removeEventListener("abort", cancel);
        }
      }
      // The Host rejects a call whose onUpdate threw, after the tool returned (nested-tool-calls.ts:219-248); the call rejects with the error the callback threw, as Pi's rejection carries that object.
      try { return await outcome; }
      catch (error) { throw nested.hasFailure ? nested.failure : error; }
    } finally {
      stopListening?.();
      this.nestedCalls.delete(executeId);
    }
  }

  // types.ts:621 reachesTools: the hook is synchronous and answers "all" or the words of the input that may name the tools a call
  // reaches. The connection runs it on receipt, as it runs the other synchronous hooks, because getAllTools hands the hook to every
  // extension (types.ts:2122-2130): one that runs its own tool's hook, or a packed neighbor's, waits for this answer in a
  // synchronous host call.
  toolReachesTools(request) {
    const tool = this.tools.get(request.tool);
    if (typeof tool?.reachesTools !== "function") throw new Error(`tool ${request.tool} has no reachesTools`);
    return tool.reachesTools(request.args || {});
  }

  toolDeclaration(tool) {
    return {
      name: tool.name,
      label: tool.label,
      description: tool.description || "",
      parameters: tool.parameters,
      constrained_sampling: tool.constrainedSampling,
      execution_mode: tool.executionMode,
      prompt_snippet: tool.promptSnippet,
      prompt_guidelines: tool.promptGuidelines,
      annotations: tool.annotations,
      output_schema: tool.outputSchema,
      exposure: tool.exposure,
      namespace: tool.namespace,
      default_active: tool.defaultActive,
      prepares_loadout: typeof tool.prepareLoadout === "function" || undefined,
      prepares_arguments: typeof tool.prepareArguments === "function" || undefined,
      reaches_tools: typeof tool.reachesTools === "function" || undefined,
      source: tool.source,
      render_shell: tool.renderShell === "self" ? "self" : undefined,
      renders_call: (typeof tool.renderCall === "function" && !tool.renderCall[builtInToolRenderer]) || undefined,
      renders_result: (typeof tool.renderResult === "function" && !tool.renderResult[builtInToolRenderer]) || undefined,
      builtin_renderers: tool.renderCall?.[builtInToolRenderer] ?? tool.renderResult?.[builtInToolRenderer],
    };
  }

  registerCommand(name, definition) {
    // upstream: packages/coding-agent/src/core/extensions/loader.ts:302-311 (#10054)
    if (typeof name !== "string" || name.length === 0) {
      throw new Error(`Command registered by extension "${this.entry}" must have a non-empty string name. Use pi.registerCommand("name", { description, handler }).`);
    }
    if (typeof definition?.handler !== "function") {
      throw new Error(`Command "/${name}" registered by extension "${this.entry}" must define handler().`);
    }
    const command = { name, ...definition };
    this.commands.set(name, command);
    this.registerLate({ commands: [this.commandDeclaration(command)] });
  }

  // A registration made after the register frame went out reaches the host as registerDeclaration: loader.ts writes it into the extension's own Map, which the runner reads live (loader.ts:303-318).
  // getCommands answers from the list the host replicates, and the host pushes it with its next state, so a command registered here is read back before the call returns, as agent-session.ts:3391-3414 reads the runner's Map at the moment of the call.
  registerLate(declarations) {
    if (!this.conn) return;
    this.callSync("registerDeclaration", declarations);
    if (declarations.commands !== undefined) this.state.commands = this.callSync("getCommands")?.commands ?? [];
  }

  commandDeclaration(cmd) {
    return {
      name: cmd.name,
      description: cmd.description || "",
      argument_completions: typeof cmd.getArgumentCompletions === "function" || undefined,
    };
  }

  registerShortcut(key, definition) {
    const shortcut = { key, ...definition };
    this.shortcuts.set(key, shortcut);
    this.registerLate({ shortcuts: [{ key, description: shortcut.description || "" }] });
  }

  registerFlag(name, definition) {
    if (definition.default !== undefined && typeof definition.default !== definition.type) {
      throw new Error(`Invalid default for flag "${name}": expected ${definition.type}, got ${typeof definition.default}`);
    }
    const flag = { name, ...definition };
    this.flags.set(name, flag);
    this.flagRegistrations.push(flag);
    this.registerLate({ flags: [{ name, description: flag.description || "", type: flag.type || "string", default: flag.default }] });
    if (definition.default !== undefined && !this.flagValues.has(name)) {
      this.flagValues.set(name, definition.default);
    }
  }

  registerMessageRenderer(customType, handler) {
    this.renderers.set(customType, handler);
    this.registerLate({ message_renderers: [{ custom_type: customType }] });
  }

  registerEntryRenderer(customType, handler) {
    this.entryRenderers.set(customType, handler);
    this.registerLate({ entry_renderers: [{ custom_type: customType }] });
  }

  // pi.registerToolRenderer: resolvers run in registration order; a registration after loading reports the count.
  registerToolRenderer(resolver) {
    this.toolRendererResolvers.push(resolver);
    if (this.conn) this.notify("tool_renderers", { count: this.toolRendererResolvers.length });
  }

  // resolve_tool_renderers: the host evaluated next() and sends what it draws. pig divergence (D89): next() returns a
  // marker the host recognizes, so a resolver can keep next()'s renderers but not call them.
  resolveToolRenderers(payload) {
    const marker = payload?.next ? { renderShell: payload.next.render_shell || undefined } : undefined;
    const resolvers = [...this.toolRendererResolvers];
    const resolve = (index) => index < resolvers.length ? resolvers[index](payload.tool, () => resolve(index + 1)) : marker;
    const got = resolve(0);
    if (got === undefined || got === null) return { use: "none" };
    // A marker given render functions is the resolver's own renderers.
    if (got === marker && typeof got.renderCall !== "function" && typeof got.renderResult !== "function") return { use: "next" };
    const id = `r${++this.resolvedToolRendererCount}`;
    this.resolvedToolRenderers.set(id, got);
    return {
      use: "own",
      render_shell: got.renderShell === "self" ? "self" : undefined,
      renders_call: typeof got.renderCall === "function" || undefined,
      renders_result: typeof got.renderResult === "function" || undefined,
      renderers: id,
    };
  }

  // A factory that uses the shared bus while loading needs its connection before it registers. The IO worker's readiness is awaited synchronously, as any synchronous host call waits.
  // The registered connection, or the connection a loading factory opened for the shared bus.
  connection() {
    return this.conn ?? this.earlyConn;
  }

  ensureConnectionSync() {
    if (this.connection()) return;
    const sockPath = this.socketPath;
    if (!sockPath) throw new Error("PIG_EXT_SOCKET not set");
    const socket = new ProviderSocket(sockPath);
    let failure;
    socket.once("error", error => { failure ??= error; });
    socket.waitUntil(() => socket.highWaterMark !== undefined || failure !== undefined);
    if (failure) throw failure;
    this.earlyConn = this.attachConnection(socket);
    this.earlyConn.loading = true;
  }

  ensureXrefHello() {
    this.ensureConnectionSync();
    const connection = this.connection();
    if (connection.xrefRealm) return;
    connection.callSync("xref.hello", { realm: xrefRealm.id }, "");
    connection.xrefRealm = xrefRealm.id;
  }

  xrefCall(method, args) {
    this.ensureXrefHello();
    // Before registration no host request is active, so the call has no parent.
    if (!this.conn) return this.earlyConn.callSync(method, args, "");
    return this.callSync(method, args);
  }

  busCall(method, args) {
    return this.xrefCall(method, args);
  }

  // Serves one restricted xref/bus request in its own request scope, so host calls it makes use a fresh ordering lane and end with it.
  serveXref(conn, env) {
    const request = { id: env.id, controller: new AbortController(), connection: conn, pendingHostCalls: new Set(), settled: false, responded: false, cancelled: false };
    let result = null;
    let failure = null;
    let emission;
    try {
      conn.requestState(env.id, "started");
      runWithRuntime(this, () => this.requestContext.run(request, outsideTimer(() => {
        try {
          const args = env.request.args ?? {};
          if (env.request.method === "xref.op") result = xrefRealm.serve(args);
          else if (env.request.method === "events.dispatch") {
            busFor(this.group).dispatch(args);
            emission = args.emission;
          }
          else result = { realm: xrefRealm.id, listeners: busFor(this.group).migrate().map(({ channel, handlerId, runtime }) => ({ channel, handlerId, extension: runtime.name })) };
        } catch (error) {
          failure = error;
        }
      })));
    } finally {
      request.settled = true;
    }
    // The emitter's settle waits until the microtasks this prefix queued have run. A prefix reached while this process already waits in a synchronous call cannot run them first, so it reports at once rather than wait on its own waiter.
    // pig divergence (D83): only the first post-await generation is ordered with the emitter's microtasks.
    const quiesce = () => { if (!conn.closed) conn.notify("events.quiesce", { emission }); };
    const waitForEmitter = emission !== undefined && failure === null && !isWaiting();
    if (waitForEmitter) lockstep.add(emission);
    // A prefix that reports at once writes its report before the response: the Host reads one connection's frames in order, so the emit that the response releases finds the emission settled and returns without an events.settle round trip. Written after the response, the report raced the Host's next read and a varying share of the emits paid that round trip.
    if (emission !== undefined && failure === null && !waitForEmitter) quiesce();
    try { conn.respond(env.id, result, failure); }
    catch (error) { try { conn.respond(env.id, null, error); } catch {} }
    if (emission === undefined || failure !== null) return;
    if (!waitForEmitter) return;
    try { conn.socket.waitUntil(() => !lockstep.has(emission) || conn.closed); }
    catch {}
    finally { lockstep.delete(emission); }
    setImmediate(quiesce);
  }

  async reportLoadFailureOnConnection(failure) {
    const conn = this.earlyConn;
    if (conn.closed) return;
    const closed = new Promise(resolve => conn.socket.once("close", resolve));
    conn.notify("load_failed", failure);
    await closed;
    drainFor(this.group).runtimes.delete(this);
    busFor(this.group).disposeRuntime(this);
    liveRuntimes.delete(this);
    releaseGroup(this.group);
  }

  // Applies the notifications and call results the serve loop has not read yet and that arrived before the first request among them:
  // the frame its waiter holds, then the queue, in order. That request and what follows it stay for the loop, which starts them once
  // the wait ends, as Pi's later handlers run after the call that made the process wait.
  applyUnreadPrefix(conn) {
    const applied = [];
    const handedOff = conn.takeHandedOff((frame) => frame.type === "call_result" || frame.type === "notify");
    if (handedOff !== undefined) applied.push(handedOff);
    // A request the loop was handed and has not started waits ahead of everything queued.
    if (conn.handedOff === undefined) {
      while (conn.queue.length > 0 && (conn.queue[0].type === "call_result" || conn.queue[0].type === "notify")) applied.push(conn.queue.shift());
    }
    for (const frame of applied) {
      if (frame.type === "call_result") conn.resolveCall(frame);
      else if (frame.notify) this.handleNotify(frame.notify);
    }
  }

  attachConnection(socket) {
    const conn = new Connection(socket);
    conn.nestedEvent = (env) => {
      if (!((conn.nestedWrites ?? 0) > 0 || this.activeRequest()?.pendingHostCalls.size > 0) || conn.queue.some((queued) => queued.type !== "notify" && queued.type !== "call_result")) return false;
      // The host sent these notifications, such as a state push, and the results of earlier asynchronous calls, such as an appendEntry, before the event: they apply first, as the serve loop would, the one it was handed and has not read before the ones queued. A request it holds is left to the loop, as it was before the loop's frames were visible here: the setter's event starts in the setter, as the host waits for it to start before it answers the setter.
      const ahead = conn.takeHandedOff((held) => held.type === "notify" || held.type === "call_result");
      for (const queued of ahead === undefined ? conn.queue.splice(0) : [ahead, ...conn.queue.splice(0)]) {
        if (queued.type === "call_result") conn.resolveCall(queued);
        else if (queued.notify) this.handleNotify(queued.notify);
      }
      this.startRequest(env);
      // The handler's synchronous prefix has run; the rest waits for the synchronous call that emitted the event to return, as Pi's handler suspends inside that call (agent-session.ts sendCustomMessage, setSessionName). The host hears the suspension it waits for before it answers the call (Session.dispatchUnawaitedEvent, the RPC run preparation), unless the handler reported it already.
      const request = this.requestRecords.get(env.id);
      if (request && !request.settled && !request.suspensionReported) conn.requestState(env.id, "blocked", "host_call");
      return true;
    };
    // A request whose handler runs synchronously starts nested in a synchronous call: left to the serve loop it would wait behind
    // the very call that waits for it. The notifications the host sent before it and the results of earlier calls apply first, as the
    // serve loop would apply them, up to a request that waits unstarted: that request and the frames behind it stay for the loop, as
    // Pi's handlers that have not started yet run after the call. The handler runs as its own request, so a host call it makes is
    // filed under that request and not behind the call being waited on.
    conn.nestedRequest = (env) => {
      // They apply once the request is active, so a host call a notification's handler makes is filed under it, not behind the
      // call being waited on.
      this.startRequest(env, { nested: true, before: () => this.applyUnreadPrefix(conn) });
      return true;
    };
    conn.applyQueuedStateUpdates = () => {
      // A synchronous call made while the ready frame is handled settles before the ready state is applied: leave the queued states to the loop, which applies them after it, in frame order.
      if (!this.readyStateApplied) return;
      // The state the serve loop was handed and has not read is older than any queued.
      const handedOff = conn.takeHandedOff((env) => env.type === "notify" && env.notify?.method === "state_update");
      if (handedOff !== undefined) this.handleNotify(handedOff.notify);
      for (let i = 0; i < conn.queue.length; i++) {
        const queued = conn.queue[i];
        if (queued.type !== "notify" || queued.notify?.method !== "state_update") continue;
        conn.queue.splice(i--, 1);
        this.handleNotify(queued.notify);
      }
    };
    liveRuntimes.add(this);
    this.xrefTransport = {
      call: (method, args) => this.xrefCall(method, args),
      notify: (method, args) => {
        this.ensureXrefHello();
        this.connection().notify(method, args);
      },
    };
    conn.xrefHandler = env => this.serveXref(conn, env);
    conn.loadingStreamEvent = notify => this.handleNotify(notify);
    drainFor(this.group).runtimes.add(this);
    conn.owner = this;
    conn.syncHandler = request => request.method === "facet_sync" ? dispatchFacetSync(this, request) : request.method === "autocomplete.sync" ? this.autocomplete.sync(request.args) : request.method === "tool_reaches_tools" ? this.toolReachesTools(request) : dispatchProviderObjectSync(this, request);
    this.removeDrainListener = conn.onDrain(() => {
      for (const [key, widget] of this.widgets) {
        if (widget.renderRequested) this.requestWidgetRender(key);
      }
      for (const overlay of this.customOverlays.values()) {
        if (overlay.renderRequested) overlay.renderFrame();
      }
    });
    return conn;
  }

  async connect() {
    if (!this.conn) {
      if (this.earlyConn) {
        this.conn = this.earlyConn;
        this.conn.loading = false;
      } else {
        const sockPath = this.socketPath;
        if (!sockPath) throw new Error("PIG_EXT_SOCKET not set");
        this.conn = this.attachConnection(await ProviderSocket.connect(sockPath));
      }
      this.earlyConn = undefined;
    }
    this.conn.send({
      type: "register",
      register: {
        name: this.name,
        version: this.version,
        tools: [...this.tools.values()].map((tool) => this.toolDeclaration(tool)),
        commands: [...this.commands.values()].map((cmd) => this.commandDeclaration(cmd)),
        shortcuts: [...this.shortcuts.values()].map((s) => ({ key: s.key, description: s.description || "" })),
        handlers: [...this.handlers.entries()].flatMap(([event, handlers]) =>
          handlers.filter(({ removed }) => !removed).map(({ id }) => ({ event, handler_id: id })),
        ),
        flags: this.flagRegistrations.map((f) => ({ name: f.name, description: f.description || "", type: f.type || "string", default: f.default })),
        providers: [...this.providers.entries()].map(([name, config]) => this.providerDeclaration(name, config)).concat([...this.nativeProviders.values()].map(provider=>({name:provider.id,config:{},native:nativeDeclaration(provider, this.nativeProviderKeys.get(provider))}))),
        message_renderers: [...this.renderers.keys()].map((customType) => ({ custom_type: customType })),
        entry_renderers: [...this.entryRenderers.keys()].map((customType) => ({ custom_type: customType })),
        markdown_transformer: typeof this.markdownTransformer === "function" || undefined,
        markdown_message_types: typeof this.markdownTransformer === "function" ? (this.markdownMessageTypes ?? ["user", "assistant", "assistant-thinking"]) : undefined,
        owns_thinking_runs: this.ownsThinkingRuns || undefined,
        tool_renderers: this.toolRendererResolvers.length || undefined,
        mcp_servers: this.mcpServersPending.size > 0 ? [...this.mcpServersPending].map(([name, config]) => ({ name, config })) : undefined,
        virtual_models: this.virtualModelsPending.length > 0 ? this.virtualModelsPending : undefined,
        unregister_virtual_models: this.virtualModelUnregistrations.length > 0 ? this.virtualModelUnregistrations : undefined,
        // The host sends no session log until an extension asks for it, so the
        // majority which never inspect the session do not each hold a full copy
        // of it resident. The Go, Rust and Python SDKs ask on the first read,
        // which they can do because a read there may block on the host. This
        // runtime exposes getEntries/getBranch synchronously over asynchronous
        // IPC and so has no such moment; it asks here instead, and the host
        // enrols it before building the ready state. Same interface, same
        // answers, different means.
        wants_session_log: true,
        // ctx.modelRegistry's getAll/find/getAvailable answer synchronously
        // from the snapshot the host pushes (ready.models and
        // model_registry_update). The Go, Rust and Python SDKs read
        // getModelRegistryState when asked, so the host builds and sends the
        // catalog only to a runtime that asks for it here.
        wants_model_registry: true,
      },
    });
    this.providersSent = true;
  }

  // The host retires a generation by waiting for its connection to close after teardown, because the process outlives the generation.
  async run() {
    try {
      await this.serve();
    } finally {
      this.conn?.socket?.destroy?.();
    }
  }

  // startRequest starts a host request's handler; it runs synchronously until the handler's first await.
  startRequest(env, { nested = false, before = undefined } = {}) {
    // The delta of an event stream applies where the frame is read, in arrival order (event-stream.mjs).
    if (env.request?.stream) (this.eventReplicas ??= new EventReplicas()).apply(env.request);
    this.conn.requestState(env.id, "started");
    const controller = new AbortController();
    // A session_before_compact or session_before_tree handler dispatched after the event's signal aborted starts with event.signal aborted (runner.ts emit awaits it so): the signal is that of the request, as a cancel frame queued ahead of the request would leave it.
    if (env.request?.signal_aborted) abortSignalOnly(controller, "context canceled");
    this.activeRequests.set(env.id, controller);
    // Pi's context getters are enumerable own properties. Forward reads to the live context instead of snapshotting values or hiding them on a prototype; extensions can spread a context and retain ui/session/model access.
    const requestCtx = Object.create(Object.getPrototypeOf(this.ctx));
    for (const key of Object.keys(this.ctx)) {
      // The descriptor decides, so a guarded getter is not read until the extension reads it (runner.ts:982-988).
      const descriptor = typeof Object.getOwnPropertyDescriptor(this.ctx, key).value === "function" ? { value: this.ctx[key], writable: true } : { get: () => this.ctx[key] };
      Object.defineProperty(requestCtx, key, { enumerable: true, configurable: true, ...descriptor });
    }
    // The request's own cancellation is not ctx.signal, which is the run's. The runtime's internals read it through this key, which no extension can enumerate or collide with.
    Object.defineProperty(requestCtx, requestSignal, { value: controller.signal });
    // Only a command handler's and a withSession callback's context has the session-replacing members (addCommandContextMembers); an event, tool or shortcut context, kept or not, has none.
    if (env.request?.method === "command" || env.request?.method === "with_session") addCommandContextMembers(requestCtx, this.ctx);
    // Dispatch concurrently so long-running interactive calls
    // (e.g. ui.custom blocking on done()) don't starve incoming
    // notifications such as ui.custom.input. The handler will
    // serialize its response back through the connection on its
    // own when it resolves.
    const quitting = env.request?.method === "event" && env.request.event === "session_shutdown" && env.request.args?.reason === "quit";
    const quitTail = drainFor(this.group).active && env.request?.method === "event" && ["turn_end", "agent_settled"].includes(env.request.event);
    const request = { id: env.id, nested, toolCall: env.request?.method === "tool_call", toolCallId: env.request?.method === "tool_call" ? env.request.tool_call_id : undefined, controller, connection: this.conn, pendingHostCalls: new Set(), settled: false, responded: false, cancelled: false, quit: quitting, quitTail, command: env.request?.method === "command", authorHeld: AUTHOR_HELD_REQUESTS.has(env.request?.method), event: env.request?.method === "event" ? env.request.event : undefined };
    this.requestRecords.set(env.id, request);
    this.conn?.callEpochs?.set(env.id, 0);
    if (quitting) enterQuitDrain(drainFor(this.group));
    refreshQuitDrain(drainFor(this.group));
    if (PROMPT_END_MODES.has(this.ready?.mode) && this.runSignal === undefined) armTurnWindow(request);
    const task = this.requestContext.run(request, outsideTimer(async () => {
      try {
        before?.();
        // A request nested in a synchronous wait does not wait for the onLoaded handlers: it may be asked from inside one.
        if (this.loadedPromise && env.request?.method !== "events.dispatch" && !nested) await this.loadedPromise;
        await this.handleRequest(env.id, env.request || {}, requestCtx);
      } finally {
        if (env.request?.method === "event") this.loadHighlightLanguagesAfterStartup(env.request.event);
        request.cancelled ||= !request.settled && cancelsHostCalls(controller);
        request.settled = true;
        this.activeRequests.delete(env.id);
        this.requestRecords.delete(env.id);
        request.connection?.callEpochs?.delete(env.id);
        refreshQuitDrain(drainFor(this.group));
        highlightLoadGate.requestAnswered();
      }
      if (request.responded && endsPrompt(env.request, this.ready?.mode, this.runSignal !== undefined)) awaitHostStep(request.connection);
    }));
    this.requestTasks.add(task);
    void task.then(
      () => this.requestTasks.delete(task),
      () => this.requestTasks.delete(task),
    );
  }

  async serve() {
    try {
      this.connecting = this.connect();
      await this.connecting;
      while (true) {
        const env = await this.conn.next();
        if (!env) return;
        if (env === this.conn.takenFrame) {
          this.conn.takenFrame = undefined;
          continue;
        }
        this.conn.handedOff = undefined;
        if (env.type === "call_result") {
          // Apply earlier state and stream notifications before an awaited call resumes its handler.
          this.conn.resolveCall(env);
          continue;
        }
        if (env.type === "ready") {
          this.publishProviderConfigRefs();
          this.hostReady = true;
          this.ready = env.ready || this.ready;
          syncTerminalGeometry(this.ready);
          this.replaceModels(this.ready.models);
          this.contextValues.cwd = this.ready.cwd || this.contextValues.cwd;
          this.contextValues.mode = this.ready.mode || this.contextValues.mode;
          if (env.ready?.state) {
            // StatePayload is whole here, so an absent frontend is false and an absent uiAbilities is no client.
            this.setFrontend(env.ready.state.frontend === true);
            this.setViewAbilities(env.ready.state.uiAbilities);
            this.applyState(env.ready.state);
          }
          this.readyStateApplied = true;
          // Pi's interactive mode loads every highlight.js language once startup has emitted session_start and resources_discover
          // (interactive-mode.ts:1100-1122); print, JSON and RPC mode keep the eager set. The load evaluates every grammar on this thread,
          // so it starts when this extension's handling of those startup events ends, not while its handlers wait behind it.
          if (this.contextValues.mode === "tui") {
            this.highlightAfter = new Set(["session_start", "resources_discover"]);
            this.loadHighlightLanguagesAfterStartup();
          }
          if (this.loadedHandlers.length > 0) this.loadedPromise = this.runLoadedHandlers();
          continue;
        }
        if (env.type === "ping") {
          this.conn.send({ type: "pong", pong: { nonce: env.ping?.nonce || "" } });
          continue;
        }
        if (env.type === "notify" && env.notify) {
          this.handleNotify(env.notify);
          continue;
        }
        if (env.type === "shutdown") return;
        if (env.type === "cancel") {
          const requestId = env.cancel?.request_id || env.id || "";
          const controller = this.activeRequests.get(requestId) ?? this.retainedController(requestId);
          // A signal-only cancel aborts the request's signal alone: the handler's host calls, pending and later, are answered and its reply is delivered. An ordinary cancel ends the request's host calls, also after a signal-only one.
          if (env.cancel?.signal_only) abortSignalOnly(controller, env.cancel?.reason || "cancelled");
          else {
            if (controller) controller.signalOnly = false;
            controller?.abort(env.cancel?.reason || "cancelled");
            this.conn.cancelParent(requestId);
          }
          refreshQuitDrain(drainFor(this.group));
          continue;
        }
        if (env.type === "request") this.startRequest(env);
      }
    } finally {
      drainFor(this.group).runtimes.delete(this);
      // The connection is gone, so its shared-bus listeners leave the Host registry before invalidation unsubscribes them.
      busFor(this.group).disposeRuntime(this);
      this.extensionRuntime.invalidate();
      this.hostReady = false;
      this.readyStateApplied = false;
      liveRuntimes.delete(this);
      releaseGroup(this.group);
      this.providerTransport.abort(new Error("Provider connection closed"));
      this.autocomplete.dispose();
      for (const [id, entry] of this.nativeProviderObjects) {
        if (entry.owner === this) this.nativeProviderObjects.delete(id);
      }
      for (const [id, entry] of this.providerConfigObjects) {
        if (entry.owner === this) this.providerConfigObjects.delete(id);
      }
      this.nativeProviders.clear();
      this.nativeProviderCallbacks.clear();
      this.remoteProviderObjects.clear();
      this.providerObjectCallbacks.clear();
      this.providerUpdates.clear();
      this.removeDrainListener?.();
      for (const [requestId, controller] of this.activeRequests) {
        controller.abort("shutdown");
        this.conn.cancelParent(requestId);
      }
      for (const overlay of this.customOverlays.values()) {
        overlay.active = false;
        if (overlay.renderTimer !== undefined) clearTimeout(overlay.renderTimer);
        try { overlay.dispose?.(); } catch {}
      }
      this.customOverlays.clear();
      for (const widget of this.widgets.values()) {
        widget.active = false;
        if (widget.renderTimer !== undefined) clearTimeout(widget.renderTimer);
        try { widget.component?.dispose?.(); } catch {}
      }
      this.widgets.clear();
      // No dispatcher remains to apply model notifications after this point.
      // End streams before joining child agents so their abort can settle.
      for (const [streamId, stream] of this.modelStreams) {
        stream.fail(new Error("Extension connection closed"), this.modelStreamCallbacks.get(streamId)?.model);
      }
      await Promise.all([...this.modelStreamCallbacks.values()].map(callbacks => callbacks.disposeFetch?.()));
      await disposeIndependentSessions(this);
      if (this.requestTasks.size > 0) {
        let timer;
        const drained = await Promise.race([
          Promise.allSettled([...this.requestTasks]).then(() => true),
          new Promise((resolve) => { timer = setTimeout(() => resolve(false), 1000); }),
        ]);
        if (timer !== undefined) clearTimeout(timer);
        if (!drained) throw new Error("extension handlers did not stop before the shutdown deadline");
      }
    }
  }

  clearWidget(key) {
    const previous = this.widgets.get(key);
    if (previous) {
      previous.active = false;
      if (previous.renderTimer !== undefined) clearTimeout(previous.renderTimer);
      try { previous.component?.dispose?.(); } catch {}
      this.widgets.delete(key);
    }
    this.fireAndForget("ui.setWidget", { key, content: null });
  }

  setWidgetFactory(key, factory, options = {}) {
    if (this.widgets.has(key)) this.clearWidget(key);
    let requestFrame = () => {};
    const tuiShim = this.factoryTui(() => requestFrame());
    const thisRuntime = this;
    const component = factory(tuiShim, this.ui.theme);
    if (!component || typeof component.render !== "function") {
      throw new Error("setWidget factory must return a renderable component");
    }
    const widget = {
      component,
      options,
      lastLines: [],
      active: true,
      renderRequested: false,
      renderTimer: undefined,
      lastRenderAt: Number.NEGATIVE_INFINITY,
    };
    this.widgets.set(key, widget);
    requestFrame = () => this.requestWidgetRender(key);
    widget.lastRenderAt = performance.now();
    this.renderWidget(key);
  }

  requestWidgetRender(key) {
    const widget = this.widgets.get(key);
    if (!widget?.active) return;
    widget.renderRequested = true;
    if (widget.renderTimer !== undefined || this.conn?.socket?.writableNeedDrain) return;
    const elapsed = performance.now() - widget.lastRenderAt;
    const delay = Math.max(0, REMOTE_RENDER_INTERVAL_MS - elapsed);
    widget.renderTimer = setTimeout(() => {
      widget.renderTimer = undefined;
      if (!widget.active || !widget.renderRequested) return;
      if (this.conn?.socket?.writableNeedDrain) return;
      widget.renderRequested = false;
      widget.lastRenderAt = performance.now();
      this.renderWidget(key);
      if (widget.renderRequested) this.requestWidgetRender(key);
    }, delay);
  }

  renderWidget(key) {
    const widget = this.widgets.get(key);
    if (!widget?.active) return;
    if (this.conn?.socket?.writableNeedDrain) {
      widget.renderRequested = true;
      return;
    }
    const width = Number(this.ready?.width || 80);
    const { lines, derived } = this.withSurfaceTheme(widget.component, () => {
      const rendered = widget.component.render(width);
      const lines = Array.isArray(rendered) ? rendered.map((line) => String(line)) : [];
      return { lines, derived: this.state.frontend ? this.surfaceView(widget.component, lines, width) : undefined };
    });
    if (width === widget.lastWidth && derived?.key === widget.lastViewKey && lines.length === widget.lastLines.length && lines.every((line, index) => line === widget.lastLines[index])) return;
    widget.lastLines = lines;
    widget.lastWidth = width;
    widget.lastViewKey = derived?.key;
    widget.viewRefs = derived?.images;
    const args = { key, content: lines, options: widget.options, width };
    if (derived) args.view = this.viewWithImages(derived);
    this.fireAndForget("ui.setWidget", args);
  }

  // withSurfaceTheme runs fn, which renders the surface whose root is
  // component, with the root's viewTheme overriding the theme (D107 §13.3),
  // in every mode. An invalid viewTheme is applied nowhere. Components read
  // the runtime's theme or coding-agent's shared one (getSelectListTheme),
  // which another runtime of this process may have installed: both apply it.
  withSurfaceTheme(component, fn) {
    const colors = surfaceTheme(component)?.colors;
    if (!colors) return fn();
    const shared = globalThis[Symbol.for("@earendil-works/pi-coding-agent:theme")];
    const run = shared !== this.ui.theme && shared instanceof ThemeShim ? () => shared.withTokenColors(colors, fn) : fn;
    return this.ui.theme.withTokenColors(colors, run);
  }

  // surfaceView derives the view of component, which just rendered lines at
  // width (D107). key is the encoded view, which dedup compares with the
  // lines; images are the image bytes by ref, sent once per connection.
  surfaceView(component, lines, width, focusRoot = false) {
    let derived;
    try {
      derived = deriveView(component, lines, width, this.ui.theme, { focusRoot, viewTheme: surfaceTheme(component)?.theme });
    } catch {
      return undefined;
    }
    if (!derived) return undefined;
    return { view: derived.view, key: JSON.stringify(derived.view), images: derived.images };
  }

  // viewWithImages is the view to send: the bytes of every image the
  // connection has not sent yet ride along, and count as sent.
  viewWithImages(derived) {
    if (derived.images.size === 0) return derived.view;
    const images = [];
    for (const [ref, image] of derived.images) {
      if (this.viewImageRefs.has(ref)) continue;
      this.viewImageRefs.add(ref);
      images.push({ ref, mimeType: image.mimeType, data: image.data });
    }
    return images.length > 0 ? { ...derived.view, images } : derived.view;
  }

  // renderTranscriptComponent answers a render_message or render_entry request as Pi draws a custom message or entry. Pi runs the renderer when it
  // builds the component (rerender: the first draw, a new expansion or padding, an invalidation) and draws the component it returned on every other
  // frame, so a resize or a click reaches the component the last run returned. The renderer receives the same message object on every run, which is
  // what its WeakMap keys on. The host names the message (payload.key) and leaves it empty for a renderer call that is not for a displayed one, which
  // keeps nothing.
  async renderTranscriptComponent(handler, payload, subjectKey) {
    const key = payload.key;
    let kept = key ? this.renderedComponents.get(key) : undefined;
    if (kept === undefined) {
      kept = { subject: payload[subjectKey], component: undefined };
      if (key) this.renderedComponents.set(key, kept);
    }
    // The host's events are the clicks its view took: Pi's dispatchMouseEvent hands each to the component that was drawn.
    if (kept.component !== undefined) {
      for (const event of payload.events || []) {
        if (event?.type === "mouse" && event.mouse) dispatchComponentMouse(kept.component, event.mouse);
      }
    }
    let component = kept.component;
    if (payload.rerender || component === undefined || !key) {
      const { keyText, keyHint } = piKeybindingHints();
      component = await handler(kept.subject, { ...payload.options, keyText, keyHint }, this.ui.theme);
      kept.component = component;
    }
    return this.withSurfaceTheme(component, () => {
      const lines = Array.isArray(component) ? component : component?.render?.(payload.width);
      const result = this.rendererResult(component, Array.isArray(lines) ? lines : [], payload.width);
      if (key && takesMouse(component)) {
        // The host hit-tests the rectangles of the component's MouseRegions as Pi's dispatch would; the click outside them is left to selection.
        const regions = mouseRegions(component, Number(payload.width) || 0, Array.isArray(lines) ? lines.length : 0);
        if (regions === undefined) {
          // pig divergence (D277): a component that handles the mouse itself answers for itself, which the host cannot ask before it answers the terminal, so it gets the clicks inside it and no other event.
          result.mouse = true;
        } else if (regions.length > 0) {
          result.regions = regions;
        }
      }
      return result;
    });
  }

  // rendererResult is a render_* result: the lines, and the component's view
  // while a frontend draws (D107).
  rendererResult(component, lines, width) {
    const result = { lines };
    if (!this.state.frontend || !component || Array.isArray(component) || typeof component.render !== "function") return result;
    const derived = this.surfaceView(component, lines, Number(width) || 0);
    if (derived) result.view = this.viewWithImages(derived);
    return result;
  }

  // setFrontend applies StatePayload.frontend. A change re-renders the
  // dedup'd surfaces, so a frontend gets their structure without waiting for
  // their next change; header and footer re-render with every state.
  setFrontend(frontend) {
    if (this.state.frontend === frontend) return;
    this.state.frontend = frontend;
    for (const key of this.widgets.keys()) this.requestWidgetRender(key);
    for (const overlay of this.customOverlays?.values() || []) overlay.renderFrame();
  }

  // evictViewImages forgets refs whose bytes the host dropped
  // (ui.view.evicted), and sends again every surface whose last view named
  // one, now with the data.
  evictViewImages(refs) {
    if (!Array.isArray(refs)) return;
    const evicted = new Set(refs.filter((ref) => this.viewImageRefs.delete(ref)));
    if (evicted.size === 0) return;
    const named = (images) => images !== undefined && [...images.keys()].some((ref) => evicted.has(ref));
    for (const [key, widget] of this.widgets) {
      if (!named(widget.viewRefs)) continue;
      widget.lastViewKey = undefined;
      this.requestWidgetRender(key);
    }
    for (const overlay of this.customOverlays?.values() || []) {
      if (named(overlay.viewRefs)) overlay.resendFrame();
    }
    for (const kind of ["header", "footer"]) {
      if (named(this.specialSurfaceComponents.get(kind)?.viewRefs)) this.renderSpecialSurface(kind);
    }
  }

  applyState(snapshot) {
    if (!snapshot || typeof snapshot !== "object") return;
    for (const key of ["commands", "allThemes"]) {
      if (Object.hasOwn(snapshot, key)) this.state[key] = [...(snapshot[key] ?? [])];
    }
    if (typeof snapshot.thinkingLevel === "string") this.state.thinkingLevel = snapshot.thinkingLevel;
    if (Array.isArray(snapshot.scopedModels)) this.state.scopedModels = snapshot.scopedModels;
    if (Object.hasOwn(snapshot, "model")) this.state.model = normalizeModel(snapshot.model);
    if (snapshot.session && typeof snapshot.session === "object") {
      // 0.3.0: replaced by Pi runner wiring
      // A cursor belongs to one session. Even an empty replacement must drop
      // the outgoing log before folding pages from the destination.
      if (snapshot.session.sessionId && snapshot.session.sessionId !== this.state.session.sessionId) {
        if (snapshot.session.sessionId !== messageObjectsSession) {
          // The first id the process sees is no switch: events may have numbered messages before the first state arrived.
          if (messageObjectsSession) messageObjects.clear();
          messageObjectsSession = snapshot.session.sessionId;
        }
        this.pendingEntries = [];
        this.contextValues.sessionManager._cachedIndex = undefined;
        this.dropBranchCache();
        this.state.session = { entries: [] };
        this.sessionLogRequested = false;
        this.sessionLogGeneration++;
      }
      const persistedSession = (snapshot.session.sessionFile ?? this.state.session.sessionFile) !== "";
      if ((Array.isArray(snapshot.session.entriesAppended) && snapshot.session.entriesAppended.length > 0) ||
          (!persistedSession && typeof snapshot.session.entryCount === "number")) {
        this.sessionLogRequested = true;
      }
      const previousEntries = this.state.session.entries;
      this.state.session = {
        ...this.state.session,
        sessionId: snapshot.session.sessionId ?? this.state.session.sessionId,
        sessionName: snapshot.session.sessionName ?? this.state.session.sessionName,
        sessionFile: snapshot.session.sessionFile ?? this.state.session.sessionFile,
        leafId: snapshot.session.leafId ?? this.state.session.leafId,
        info: snapshot.session.info ?? this.state.session.info,
        entries: this.applyEntryAppend(snapshot.session),
      };
      // The branch cache and its index belong to one log array, which an append extends in place; a replaced log releases them.
      if (this.state.session.entries !== previousEntries) this.dropBranchCache();
      this.noteMessageEntries(snapshot.session.messageEntries);
    }
    if (typeof snapshot.isIdle === "boolean") this.state.isIdle = snapshot.isIdle;
    if (typeof snapshot.projectTrusted === "boolean") this.state.projectTrusted = snapshot.projectTrusted;
    if (snapshot.footerData && typeof snapshot.footerData === "object") {
      const previousBranch = this.state.footerData.gitBranch;
      this.state.footerData = {
        gitBranch: snapshot.footerData.gitBranch || null,
        extensionStatuses: snapshot.footerData.extensionStatuses ?? {},
        availableProviderCount: snapshot.footerData.availableProviderCount ?? 0,
      };
      if (this.state.footerData.gitBranch !== previousBranch) this.notifyBranchChange();
    }
    if (typeof snapshot.hasPendingMessages === "boolean") this.state.hasPendingMessages = snapshot.hasPendingMessages;
    if (typeof snapshot.editorText === "string") this.state.editorText = snapshot.editorText;
    if (typeof snapshot.toolsExpanded === "boolean") {
      const changed = this.toolsExpandedKnown && this.state.toolsExpanded !== snapshot.toolsExpanded;
      this.state.toolsExpanded = snapshot.toolsExpanded;
      this.toolsExpandedKnown = true;
      if (changed) this.fireChangeHandlers(this.toolsExpandedChangeHandlers, snapshot.toolsExpanded);
    }
    if (snapshot.systemPromptOptions && typeof snapshot.systemPromptOptions === "object") {
      this.state.systemPromptOptions = snapshot.systemPromptOptions;
    }
    if (typeof snapshot.systemPrompt === "string") {
      this.state.systemPrompt = snapshot.systemPrompt;
    }
    if (Object.hasOwn(snapshot, "flags")) this.state.flags = { ...snapshot.flags };
    // Settings are absent until the Host has some (StatePayload).
    // pig divergence (D645): the settings an extension reads with pi.getSettings() hold no `__proto__` member at any depth. PiG keeps such a key of a settings file as one more unknown key, and after JSON.parse it would be an own key here; Pi's merge of the project settings sets a prototype with it instead.
    if (Object.hasOwn(snapshot, "settings")) this.state.settings = withoutProtoMembers(snapshot.settings);
    // Pi's TUI and its extensions share one capability cache; here the host
    // owns the terminal, so its resolved capabilities seed the cache pi-tui's
    // Markdown reads.
    // The host's active theme colors ctx.ui.theme and the pi-coding-agent
    // theme helpers, as Pi's global theme does in its own process.
    if (snapshot.theme && typeof snapshot.theme === "object") this.applyThemePalette(snapshot.theme);
    applyTerminalCapabilities(snapshot.terminalCapabilities);
    if (snapshot.keybindings && typeof snapshot.keybindings === "object") this.applyKeybindings(snapshot.keybindings);
    if (typeof snapshot.hasUI === "boolean") this.state.hasUI = snapshot.hasUI;
    this.contextValues.model = normalizeModel(this.state.model);
    this.renderSpecialSurface("header");
    this.renderSpecialSurface("footer");
  }

  // keybindings is Pi's keybindings manager, which Pi hands editor and
  // custom-component factories.
  keybindings() {
    return getKeybindings();
  }

  // applyKeybindings installs the host's keybinding table (every tui.* and
  // app.* definition with the user's overrides) as pi-tui's keybindings, as
  // Pi installs its manager with setKeybindings at startup.
  applyKeybindings(table) {
    if (!table || typeof table !== "object" || !table.definitions) return;
    const encoded = JSON.stringify(table);
    if (encoded === this.keybindingTable) return;
    this.keybindingTable = encoded;
    setKeybindings(new KeybindingsManager(table.definitions, table.userBindings || {}));
  }

  readSessionFile() {
    const path = this.state.session?.sessionFile;
    if (!path) return [];
    const entries = [];
    const decoder = new TextDecoder();
    const buffer = Buffer.allocUnsafe(1024 * 1024);
    let pending = "";
    let fd;
    try {
      fd = openSync(path, "r");
      for (;;) {
        const count = readSync(fd, buffer, 0, buffer.length, null);
        if (count === 0) break;
        pending += decoder.decode(buffer.subarray(0, count), { stream: true });
        if (Buffer.byteLength(pending, "utf-8") > MAX_FRAME_SIZE && !pending.includes("\n")) {
          throw new Error("session entry exceeds the extension frame limit");
        }
        let newline;
        while ((newline = pending.indexOf("\n")) !== -1) {
          const line = pending.slice(0, newline);
          pending = pending.slice(newline + 1);
          if (!line) continue;
          const entry = JSON.parse(line);
          if (entry?.type !== "session") entries.push(entry);
        }
      }
      pending += decoder.decode();
      if (pending.trim()) {
        const entry = JSON.parse(pending);
        if (entry?.type !== "session") entries.push(entry);
      }
      return entries;
    } catch {
      return [];
    } finally {
      if (fd !== undefined) closeSync(fd);
    }
  }

  ensureSessionLog() {
    if (this.sessionLogRequested) return;
    this.sessionLogRequested = true;
    const entries = this.readSessionFile();
    this.bindEntryMessages(entries);
    this.state.session.entries = entries;
    this.dropBranchCache();
    const owner = this.activeRequest();
    let operation;
    operation = this.syncSessionLog(entries.length, this.sessionLogGeneration).catch((error) => {
      try { diagnose(`pig: session synchronization failed: ${error?.message || String(error)}\n`); } catch {}
    }).finally(() => {
      owner?.pendingHostCalls.delete(operation);
    });
    owner?.pendingHostCalls.add(operation);
    this.sessionLogSync = operation;
  }

  async syncSessionLog(startCursor, generation = this.sessionLogGeneration) {
    let cursor = startCursor;
    let complete = false;
    for (;;) {
      const result = await this.call("watchSessionLog", { cursor, complete });
      if (generation !== this.sessionLogGeneration) return;
      const entries = Array.isArray(result?.entries) ? result.entries : [];
      const next = Number(result?.entryCount ?? cursor);
      this.applyState({ session: {
        leafId: result?.leafId ?? this.state.session.leafId,
        entriesAppended: entries,
        entryCount: next,
      }});
      cursor = next;
      if (!result?.hasMore) {
        if (complete && entries.length === 0) return;
        complete = true;
      }
    }
  }

  // bindEntryMessage gives the message entry the object its message_end event carried, as in Pi, where the entry holds the event's own message: the object takes the value the entry holds (a handler's replacement, which Pi writes into the original object in place), so every handler that held it sees the stored message. An entry the host did not name, or whose event this process did not see, is left as it is.
  bindEntryMessage(entry) {
    if (entry?.type !== "message" || !entry.message || typeof entry.message !== "object") return;
    const seq = this.entrySeqs.get(entry.id);
    if (seq === undefined) return;
    const held = messageObjects.get(seq);
    if (held === undefined || held.object === entry.message) return;
    // An entry that shows the value the host last sent is that message, with whatever edits a handler made to the object since.
    applyHostValue(held, entry.message);
    entry.message = held.object;
  }

  bindEntryMessages(entries) {
    if (this.entrySeqs.size === 0) return;
    for (const entry of entries) this.bindEntryMessage(entry);
  }

  // noteMessageEntries records the entries the host says message_end persisted, and binds those this process already holds: the newest entries of the log are the candidates.
  noteMessageEntries(pairs) {
    if (!Array.isArray(pairs) || pairs.length === 0) return;
    for (const pair of pairs) {
      if (typeof pair?.id !== "string" || !Number.isSafeInteger(pair.seq)) continue;
      this.entrySeqs.delete(pair.id);
      this.entrySeqs.set(pair.id, pair.seq);
      if (this.entrySeqs.size > MESSAGE_ENTRY_LIMIT) this.entrySeqs.delete(this.entrySeqs.keys().next().value);
    }
    const entries = this.state.session.entries;
    if (!Array.isArray(entries)) return;
    for (let i = entries.length - 1, scanned = 0; i >= 0 && scanned < MESSAGE_ENTRY_LIMIT; i--, scanned++) this.bindEntryMessage(entries[i]);
  }

  // applyEntryAppend folds a bounded ordered session page into the local log.
  // entryCount is the cursor after that page; a cursor mismatch means the
  // session changed and the local copy must be replaced.
  applyEntryAppend(session) {
    const local = this.state.session.entries || [];
    const appended = Array.isArray(session.entriesAppended) ? session.entriesAppended : [];
    this.bindEntryMessages(appended);
    const total = typeof session.entryCount === "number" ? session.entryCount : undefined;
    if (total === undefined) return local;
    // No entries and a zero count is the shape sent to an extension that has
    // not subscribed to the log. It says nothing about the log's contents, and
    // treating it as an empty session would discard what a concurrent
    // subscribe had just installed.
    if (total === 0 && appended.length === 0) return local;
    if (total < local.length || total === appended.length) return appended;
    if (appended.length === 0) return local;
    // The log only grows while it stays the same array, so the id index and the branch cache extend with the new entries instead of being rebuilt.
    for (const entry of appended) local.push(entry);
    return local;
  }

  dropBranchCache() {
    this.branchCache = undefined;
    this.branchIndex = undefined;
  }

  // branchById is the id → entry map of the replicated log, extended with the entries appended since it was last read. It is
  // dropped whenever the log array is replaced or an entry in it is swapped (dropBranchCache). repeated marks a log in which
  // one id occurs twice: the later entry wins, so nothing cached over the earlier one is valid.
  branchById(entries) {
    let index = this.branchIndex;
    if (!index || index.entries !== entries || index.count > entries.length) {
      index = { entries, count: 0, byId: new Map(), repeated: false };
      this.branchIndex = index;
    }
    for (; index.count < entries.length; index.count++) {
      const entry = entries[index.count];
      if (!entry || entry.id === undefined) continue;
      if (index.byId.has(entry.id)) index.repeated = true;
      index.byId.set(entry.id, entry);
    }
    return index;
  }

  // branchFromEntries walks parent links back from the leaf, the same path
  // upstream derives in process. The path is cached per log array and leaf. An
  // append below the cached leaf extends it with the new entries only; a leaf
  // anywhere else (fork, rewind, a different log) rebuilds it.
  branchFromEntries() {
    const session = this.state.session;
    const entries = session.entries || [];
    const leafId = session.leafId || undefined;
    const index = this.branchById(entries);
    const cache = this.branchCache;
    if (cache && cache.entries === entries && !index.repeated) {
      // A leaf named before its entry arrived has an empty path that a later page can fill, so only a non-empty path outlives growth.
      if (cache.leafId === leafId && (cache.path.length > 0 || cache.scanned === entries.length)) {
        cache.scanned = entries.length;
        return [...cache.path];
      }
      const tail = cache.path.at(-1);
      if (tail !== undefined && leafId !== undefined) {
        // The new entries are the only ones that can lie between the leaf and the cached tail.
        const budget = entries.length - cache.scanned;
        const fresh = [];
        let current = index.byId.get(leafId);
        while (current && current !== tail && fresh.length < budget) {
          fresh.push(current);
          current = current.parentId === undefined || current.parentId === null ? undefined : index.byId.get(current.parentId);
        }
        if (current === tail) {
          for (let i = fresh.length - 1; i >= 0; i--) cache.path.push(fresh[i]);
          cache.leafId = leafId;
          cache.scanned = entries.length;
          return [...cache.path];
        }
      }
    }
    const path = [];
    const seen = new Set();
    let current = leafId === undefined ? undefined : index.byId.get(leafId);
    while (current && !seen.has(current.id)) {
      seen.add(current.id);
      path.push(current);
      current = current.parentId === undefined || current.parentId === null
        ? undefined
        : index.byId.get(current.parentId);
    }
    path.reverse();
    this.branchCache = index.repeated ? undefined : { entries, leafId, path, scanned: entries.length };
    return [...path];
  }

  // factoryTui is the TUI a component factory receives. Pi hands every one the TUI itself: setWidget's (interactive-mode.ts:2432),
  // setFooter's (2537), setHeader's (2568) and ui.custom's (3008). requestRender draws the whole TUI again, so it renders the
  // factory's own surface (requestOwn) and every component this extension shows; showOverlay, hideOverlay and setFocus act on the
  // host's TUI (tui.ts:598-842).
  factoryTui(requestOwn = () => {}) {
    const self = this;
    return {
      requestRender: () => {
        requestOwn();
        self.requestOverlayFrames();
      },
      showOverlay: (child, childOptions) => self.showChildOverlay(child, childOptions),
      hideOverlay: () => self.hideTopOverlay(),
      setFocus: target => self.setTuiFocus(target),
      get width()  { return self.ready?.width || 80; },
      get height() { return self.ready?.height || 24; },
      terminal: {
        get columns() { return self.ready?.width || 80; },
        get rows()    { return self.ready?.height || 24; },
      },
    };
  }

  // specialSurfaceTui is the TUI handed to a footer/header factory.
  specialSurfaceTui(kind) {
    return this.factoryTui(() => this.renderSpecialSurface(kind));
  }

  // footerDataProvider mirrors upstream's ReadonlyFooterDataProvider
  // (footer-data-provider.ts:387), the third argument a ui.setFooter factory
  // receives. Upstream hands over an object with methods, not a data bag, and
  // footers call onBranchChange to subscribe.
  footerDataProvider() {
    return new FooterDataProvider(this);
  }

  notifyBranchChange() {
    for (const callback of [...this.branchChangeCallbacks]) {
      try {
        callback();
      } catch (err) {
        this.fireAndForget("ui.notify", {
          message: `footer branch subscriber failed: ${err?.message || String(err)}`,
          level: "error",
        });
      }
    }
  }

  renderSpecialSurface(kind, replace = false) {
    if (!this.conn) return;
    const factory = kind === "footer" ? this.footerFactory : this.headerFactory;
    if (!factory) return;
    try {
      // Reuse the component so renders do not repeat factory side effects or subscriptions.
      let surface = this.specialSurfaceComponents.get(kind);
      if (!surface) {
        const tuiShim = this.specialSurfaceTui(kind);
        const component = kind === "footer"
          ? factory(tuiShim, this.ui.theme, this.footerDataProvider())
          : factory(tuiShim, this.ui.theme);
        surface = { component, id: ++this.specialSurfaceSeq };
        this.specialSurfaceComponents.set(kind, surface);
      }
      const width = this.ready.width || 80;
      const { lines, derived } = this.withSurfaceTheme(surface.component, () => {
        const rendered = surface.component?.render?.(width);
        const lines = Array.isArray(rendered) ? rendered.map((v) => String(v)) : [];
        return { lines, derived: this.state.frontend ? this.surfaceView(surface.component, lines, width) : undefined };
      });
      const args = {
        clear: false,
        lines,
        width,
        surfaceId: surface.id,
        updateOnly: !replace,
      };
      surface.viewRefs = derived?.images;
      if (derived) args.view = this.viewWithImages(derived);
      this.fireAndForget(kind === "footer" ? "ui.setFooter" : "ui.setHeader", args);
    } catch (err) {
      this.fireAndForget("ui.notify", {
        message: `${kind} render failed: ${err?.message || String(err)}`,
        level: "error",
      });
    }
  }

  // attachOverlayFrames gives a mounted component its frame pipeline: renderFrame (throttled), renderImmediate and resendFrame send
  // "ui.custom.render" frames under overlay.key while the overlay is active, registered and open() holds. fail receives a render
  // or send error. renderWidth maps the terminal width to the width the component draws at.
  attachOverlayFrames(overlay, renderWidth, open, fail) {
    const key = overlay.key;
    const component = overlay.component;
    const live = () => overlay.active && open() && this.customOverlays.get(key) === overlay;
    let lastLines = [];
    let lastWidth;
    let lastViewKey;
    let lastMouse = false;
    let lastCaptures = false;
    // ui.view.evicted: the next frame goes out with the image data again.
    overlay.resendFrame = () => {
      lastViewKey = undefined;
      overlay.renderFrame();
    };
    const renderNow = () => {
      if (!live()) return;
      // termWidth tags the frame's terminal geometry so the host can drop
      // frames laid out for a stale terminal width; the component itself is
      // rendered at the resolved overlay width.
      const termWidth = this.ready.width || 80;
      const width = renderWidth(termWidth);
      let out;
      let derived;
      try {
        ({ out, derived } = this.withSurfaceTheme(component, () => {
          const lines = component.render?.(width);
          const out = Array.isArray(lines) ? lines.map((value) => String(value)) : [];
          return { out, derived: this.state.frontend ? this.surfaceView(component, out, width, true) : undefined };
        }));
      } catch (err) {
        fail(new Error(`ui.custom render failed: ${err?.message || String(err)}`));
        return;
      }
      // The frame says whether the component takes the
      // mouse, so the host hands it fullscreen mouse events.
      const mouse = takesMouse(component);
      // Component.capturesViewportInput is read as Pi reads it, when the frame is drawn: the host keeps the viewport keys from the transcript while it is true.
      const captures = component.capturesViewportInput === true;
      if (termWidth === lastWidth && mouse === lastMouse && captures === lastCaptures && derived?.key === lastViewKey && out.length === lastLines.length && out.every((value, index) => value === lastLines[index])) return;
      lastLines = out;
      lastWidth = termWidth;
      lastViewKey = derived?.key;
      lastMouse = mouse;
      lastCaptures = captures;
      overlay.viewRefs = derived?.images;
      overlay.seq += 1;
      try {
        const args = { key, lines: out, width: termWidth, seq: overlay.seq };
        if (derived) args.view = this.viewWithImages(derived);
        if (mouse) args.mouse = true;
        if (captures) args.capturesViewportInput = true;
        this.notify("ui.custom.render", args);
      } catch (err) {
        fail(err);
      }
    };
    const flushFrame = () => {
      overlay.renderTimer = undefined;
      if (!overlay.active || !open() || !overlay.renderRequested) return;
      if (this.conn?.socket?.writableNeedDrain) return;
      overlay.renderRequested = false;
      overlay.lastRenderAt = performance.now();
      renderNow();
      if (overlay.renderRequested) requestFrame();
    };
    const requestFrame = () => {
      if (!live()) return;
      overlay.renderRequested = true;
      if (overlay.renderTimer !== undefined || this.conn?.socket?.writableNeedDrain) return;
      const elapsed = performance.now() - overlay.lastRenderAt;
      const delay = Math.max(0, REMOTE_RENDER_INTERVAL_MS - elapsed);
      overlay.renderTimer = setTimeout(flushFrame, delay);
    };
    overlay.renderFrame = requestFrame;
    overlay.renderImmediate = () => {
      if (!live()) return;
      if (overlay.renderTimer !== undefined) {
        clearTimeout(overlay.renderTimer);
        overlay.renderTimer = undefined;
      }
      overlay.renderRequested = false;
      overlay.lastRenderAt = performance.now();
      renderNow();
    };
  }

  // requestOverlayFrames is Pi's TUI.requestRender for a factory's tui: the whole TUI draws again, so every mounted component of
  // this extension renders.
  requestOverlayFrames() {
    for (const overlay of this.customOverlays.values()) overlay.renderFrame();
  }

  // syncOverlayFocus applies the host's answer to a call that moved TUI focus: the component under focusedKey has it and every other
  // one of this extension does not, as Pi's setFocus clears the focused flag of the component that loses focus (tui.ts:602-665).
  // except is the overlay whose own state the answer already carries.
  syncOverlayFocus(focusedKey, except = undefined) {
    if (typeof focusedKey !== "string") return;
    for (const overlay of this.customOverlays.values()) {
      if (overlay.key !== except) overlay.setFocused?.(overlay.key === focusedKey);
    }
  }

  // showChildOverlay is Pi's TUI.showOverlay (tui.ts:729-826) on the tui a ui.custom factory receives. The host mounts the component
  // as a raw overlay before this returns, so the handle works at once, inside the factory, before the ui.custom component itself is
  // shown; the component's frames, input and focus use the ui.custom messages under its own key. No ui.custom call waits on it:
  // the handle's hide ends it. Without a TUI (the host answers ok: false) the handle controls nothing, as no overlay was shown.
  showChildOverlay(component, options) {
    this.customOverlaySeq += 1;
    const key = `custom-${this.customOverlaySeq}`;
    const layout = serializeOverlayOptions(options) ?? {};
    const overlay = {
      key,
      component,
      child: true,
      renderFrame: () => {},
      renderImmediate: () => {},
      resendFrame: () => {},
      seq: 0,
      active: true,
      renderRequested: false,
      renderTimer: undefined,
      lastRenderAt: Number.NEGATIVE_INFINITY,
      // Pi's TUI never disposes an overlay component; its owner does.
      dispose: () => {},
    };
    const retire = () => {
      overlay.active = false;
      clearTimeout(overlay.renderTimer);
      if (this.customOverlays.get(key) === overlay) this.customOverlays.delete(key);
    };
    this.customOverlays.set(key, overlay);
    let shown;
    try {
      shown = this.callSync("ui.custom.showOverlay", { key, overlayOptions: layout });
    } catch (error) {
      retire();
      throw error;
    }
    if (shown?.ok !== true) {
      retire();
      return mountedOverlayHandle(this, overlay, { hidden: false, focused: false, visible: false });
    }
    this.attachOverlayFrames(overlay, termWidth => resolveOverlayWidth(layout, termWidth), () => true, error => {
      // pig divergence (D73): Pi's TUI throws a component's render or input error out of its render loop; here the overlay leaves
      // the screen and the error is reported, since the component cannot draw or take keys any more.
      this.fireAndForget("ui.notify", { message: error?.message || String(error), level: "error" });
      overlay.handle?.hide();
    });
    overlay.reject = error => {
      this.fireAndForget("ui.notify", { message: error?.message || String(error), level: "error" });
      overlay.handle?.hide();
    };
    const { ok: _ok, focusedKey, ...state } = shown;
    overlay.handle = mountedOverlayHandle(this, overlay, state, { onHide: retire });
    this.syncOverlayFocus(focusedKey, key);
    overlay.renderImmediate();
    return overlay.handle;
  }

  // hideTopOverlay is Pi's TUI.hideOverlay (tui.ts:829-841) on a factory's tui: the host pops its topmost overlay, whichever
  // component it shows.
  hideTopOverlay() {
    this.syncOverlayFocus(this.callSync("ui.custom.hideOverlay", {})?.focusedKey);
  }

  // setTuiFocus is Pi's TUI.setFocus (tui.ts:598-600) on a factory's tui.
  setTuiFocus(component) {
    const target = overlayFocusTarget(this, component, "tui.setFocus(component)");
    this.syncOverlayFocus(this.callSync("ui.custom.setFocus", { target })?.focusedKey);
  }

  // openCustomOverlay implements ctx.ui.custom(factory) over the
  // subprocess bridge. The factory is invoked locally to construct
  // the component; the host opens an overlay shell, the runtime
  // pushes rendered frames via "ui.custom.render" notifications, and
  // each input chunk arrives as a "ui.custom.input" notification.
  // When the component invokes done(value), the runtime sends a
  // "ui.custom.close" notification with the value and resolves the
  // original "ui.custom" host-call promise that the host returns
  // once it tears down the overlay.
  async openCustomOverlay(factory, options = {}) {
    if (typeof factory !== "function") {
      throw new Error("ui.custom requires a factory function");
    }
    this.customOverlaySeq += 1;
    const key = `custom-${this.customOverlaySeq}`;
    const overlay = {
      key,
      component: undefined,
      renderFrame: () => {},
      renderImmediate: () => {},
      resendFrame: () => {},
      reject: undefined,
      seq: 0,
      active: true,
      renderRequested: false,
      renderTimer: undefined,
      lastRenderAt: Number.NEGATIVE_INFINITY,
      disposed: false,
      dispose: () => {},
    };
    this.customOverlays.set(key, overlay);

    let doneCalled = false;
    let resolveValue;
    const valueP = new Promise((resolve) => { resolveValue = resolve; });
    let hostCallStarted = false;
    const closeHost = (args) => {
      if (hostCallStarted) this.notify("ui.custom.close", { key, ...args });
    };
    const done = (value) => {
      if (doneCalled) return;
      doneCalled = true;
      try {
        JSON.stringify(value === undefined ? null : value);
        closeHost({ result: value === undefined ? null : value });
        resolveValue({ value });
      } catch (err) {
        const error = new Error(`encode focused result: ${err?.message || String(err)}`);
        try { closeHost({ error: error.message }); } catch {}
        resolveValue({ error });
      }
    };
    const closeWithError = (reason) => {
      if (doneCalled) return;
      doneCalled = true;
      const error = reason instanceof Error ? reason : new Error(String(reason));
      try { closeHost({ error: error.message }); } catch {}
      resolveValue({ error });
    };
    overlay.reject = closeWithError;

    const sizing = options && typeof options === "object" ? options : {};
    const isOverlay = Boolean(sizing.overlay);
    let overlayOpts;

    const tuiShim = this.factoryTui();

    let component;
    overlay.dispose = () => {
      if (overlay.disposed) return;
      overlay.disposed = true;
      try { component?.dispose?.(); } catch {}
    };
    try {
      const themeShim = this.ui?.theme;
      // Pi hands factories its keybindings manager; the extension process
      // has pi-tui's (D73: the user's keybindings.json stays in the host).
      const built = factory(tuiShim, themeShim, getKeybindings(), done);
      component = built && typeof built.then === "function" ? await built : built;
      // showExtensionCustom resolves options only after the factory completes.
      if (!doneCalled) {
        overlayOpts = typeof sizing.overlayOptions === "function"
          ? (isOverlay ? sizing.overlayOptions() : undefined)
          : sizing.overlayOptions;
      }
    } catch (err) {
      this.customOverlays.delete(key);
      throw err instanceof Error ? err : new Error(String(err));
    }
    if (doneCalled) {
      this.customOverlays.delete(key);
      overlay.dispose();
      const outcome = await valueP;
      if (outcome.error) throw outcome.error;
      return outcome.value;
    }
    if (!component) {
      this.customOverlays.delete(key);
      throw new Error("ui.custom factory returned null component");
    }

    overlay.component = component;
    // Pi focuses the component it shows (TUI.setFocus), unless it is a
    // non-capturing overlay, so focusable components such as Input and
    // Editor render their cursor marker.
    const focusable = requireModule("./shims/pi-dist/pi-tui/tui.js").isFocusable(component);
    if (focusable && !(isOverlay && overlayOpts?.nonCapturing)) component.focused = true;
    const openArgs = {
      key,
      title: String(overlayOpts?.title || ""),
      widthFraction: Number(overlayOpts?.widthFraction || 0) || 0,
      heightFraction: Number(overlayOpts?.heightFraction || 0) || 0,
      overlay: isOverlay,
      hasHandle: isOverlay && typeof sizing.onHandle === "function",
    };
    // Pi's showExtensionCustom hands options.blocked to pushExtensionDialog for an inline component; the host ignores it for an overlay.
    if (sizing.blocked !== undefined) openArgs.blocked = sizing.blocked;
    // Upstream showOverlay(component, overlayOptions ?? { width: component.width })
    // renders the component at the resolved overlay width, not the terminal
    // width. Serialise the same options so the host resolves the same frame.
    let layoutOpts;
    if (isOverlay) {
      layoutOpts = serializeOverlayOptions(overlayOpts);
      if (!layoutOpts && !sizing.overlayOptions) {
        const w = component?.width;
        if (w) layoutOpts = { width: w };
      }
      if (layoutOpts || !(openArgs.title || openArgs.widthFraction || openArgs.heightFraction)) {
        openArgs.overlayOptions = layoutOpts || {};
      }
    }
    const renderWidth = (termWidth) => {
      if (!openArgs.overlayOptions) return termWidth;
      return resolveOverlayWidth(openArgs.overlayOptions, termWidth);
    };
    this.attachOverlayFrames(overlay, renderWidth, () => !doneCalled, closeWithError);

    overlay.onMounted = state => {
      if (!overlay.active || overlay.handle) return;
      overlay.handle = mountedOverlayHandle(this, overlay, state);
      try { sizing.onHandle?.(overlay.handle); } catch (error) { closeWithError(error); }
    };
    // ui.custom.focus: the host moved TUI focus to or from the mounted component, as when another custom component opens over it or
    // closes; Pi's setFocus clears and sets the focused flag. A mounted handle replaces this to keep isFocused() in step.
    overlay.focused = !(isOverlay && overlayOpts?.nonCapturing);
    overlay.applyFocus = focused => {
      if (!overlay.active) return;
      overlay.focused = focused;
      if (focusable) component.focused = focused;
      overlay.renderFrame();
    };
    overlay.setFocused = focused => {
      if (overlay.focused !== focused) overlay.applyFocus(focused);
    };
    // Pi's showOverlay focuses a capturing overlay, and an editor-slot component takes focus (tui.ts:739-741,
    // interactive-mode.ts:3033), so every other component of this extension loses its focused flag before this one draws.
    if (overlay.focused) this.syncOverlayFocus(key);
    hostCallStarted = true;
    const hostCallP = this.call("ui.custom", openArgs);
    overlay.renderImmediate();

    let hostError;
    try {
      await hostCallP;
    } catch (err) {
      hostError = err instanceof Error ? err : new Error(String(err));
    } finally {
      overlay.active = false;
      overlay.releaseHandle?.();
      if (overlay.renderTimer !== undefined) clearTimeout(overlay.renderTimer);
      this.customOverlays.delete(key);
      overlay.dispose();
    }
    if (!doneCalled) resolveValue({ value: undefined });
    const outcome = await valueP;
    if (hostError) throw hostError;
    if (outcome.error) throw outcome.error;
    return outcome.value;
  }

  getModel(provider, modelId) {
    return this.modelFor(modelRegistryKey(provider, modelId));
  }

  // modelFor returns this extension's copy of a catalog model, made the first time it reads that model.
  modelFor(key) {
    let model = this.models.get(key);
    if (model !== undefined || this.modelsComplete) return model;
    const template = this.catalog.get(key);
    if (template === undefined) return undefined;
    model = structuredClone(template);
    this.models.set(key, model);
    return model;
  }

  // allModels returns this extension's copies of every catalog model, in catalog order, keeping each copy it has already read.
  allModels() {
    if (!this.modelsComplete) {
      const models = new Map();
      for (const [key, template] of this.catalog) models.set(key, this.models.get(key) ?? structuredClone(template));
      this.models = models;
      this.modelsComplete = true;
    }
    return this.models;
  }

  hasModelsOf(provider) {
    for (const model of this.modelsComplete ? this.models.values() : this.catalog.values()) {
      if (model.provider === provider) return true;
    }
    return false;
  }

  // applyModelRegistryState installs a host registry snapshot: the catalog
  // and the provider, error and registration state ctx.modelRegistry reads.
  // The members of a cell share the decoded snapshot, so each takes its own
  // copy of what an extension can reach. A write this process made that the Host has not answered yet stays on the snapshot.
  applyModelRegistryState(state) {
    if (!state || typeof state !== "object") return;
    if (Array.isArray(state.models)) this.replaceModels(state.models);
    this.registryProviders.clear();
    this.hostRegistry = {
      typedModels: Array.isArray(state.typedModels) ? state.typedModels.map((model) => ({ ...structuredClone(model) })) : [],
      providers: state.providers && typeof state.providers === "object" ? structuredClone(state.providers) : {},
      registered: Array.isArray(state.registered) ? structuredClone(state.registered) : [],
      error: typeof state.error === "string" && state.error !== "" ? state.error : undefined,
    };
    this.registryState = this.hostRegistry;
    for (const [key, write] of this.virtualWrites) if (this.hostShowsVirtualWrite(write)) this.virtualWrites.delete(key);
    for (const name of this.overlayNames()) this.overlayProvider(name);
  }

  // Pi's registerProvider and unregisterProvider recompose the provider and rewrite the model snapshot before they return, so the next read of ctx.modelRegistry holds the write (model-runtime.ts:928-957, model-registry.ts:64-74). The Host's registry reaches this process later, and a publication that predates the write would undo it, so the view keeps the write over the snapshot until the Host answers it. The Host publishes the registry with the write, ahead of its answer on the connection's one ordered stream: by the answer the snapshot holds the write, and it stands alone again. Every member of a packed process holds the write, as every extension holds one registry. answered is the Host call's settled operation, or undefined when no call was made, which no answer ends.
  holdRegistryWrite(name, answered) {
    // pig additive (D232): only the runtimes of this group hold the registry write.
    const members = new Set([this, ...[...liveRuntimes].filter((member) => member.group === this.group)]);
    for (const runtime of members) {
      runtime.registryHolds.set(name, (runtime.registryHolds.get(name) ?? 0) + 1);
      runtime.overlayProvider(name);
    }
    if (answered === undefined) return;
    void answered.then(() => {
      for (const runtime of members) runtime.releaseRegistryHold(name);
    });
  }

  releaseRegistryHold(name) {
    const held = (this.registryHolds.get(name) ?? 1) - 1;
    if (held > 0) {
      this.registryHolds.set(name, held);
      return;
    }
    this.registryHolds.delete(name);
    this.setCatalog(this.hostCatalog);
    this.registryProviders.clear();
    this.registryState = this.hostRegistry;
    for (const other of this.overlayNames()) this.overlayProvider(other);
  }

  // holdVirtualWrite records a virtual-model registration (model) or removal (undefined) this process made, and rewrites the provider's view from it. Pi's registerVirtualModel and unregisterVirtualModel update the model snapshot before they return (model-runtime.ts:964-992). The Host registers the model before it answers, but publishes the registry later, from its refresh, so the write stays on the view until a Host snapshot shows it (hostShowsVirtualWrite): a publication that predates the write cannot undo it. Every member of a packed process holds the write, as every extension holds one registry.
  holdVirtualWrite(provider, id, model) {
    const written = model === undefined ? undefined : normalizeModel(piVirtualModels().createVirtualModel(model));
    // pig additive (D232): only the runtimes of the emitting group hold the write.
    for (const runtime of new Set([this, ...[...liveRuntimes].filter((member) => member.group === this.group)])) {
      runtime.virtualWrites.set(modelRegistryKey(provider, id), { provider, id, model: written });
      runtime.overlayProvider(provider);
    }
  }

  // hostShowsVirtualWrite is whether the Host's snapshot already holds the write: the registered definition, or the model gone.
  hostShowsVirtualWrite(write) {
    const shown = this.hostCatalog.get(modelRegistryKey(write.provider, write.id));
    const virtual = shown?.api === VIRTUAL_MODEL_API;
    if (write.model === undefined) return !virtual;
    return virtual && shown.name === write.model.name && shown.contextWindow === write.model.contextWindow && shown.maxTokens === write.model.maxTokens;
  }

  virtualModelsOf(name) {
    let virtual = [...this.hostCatalog.values()].filter((model) => model.provider === name && model.api === VIRTUAL_MODEL_API);
    for (const write of this.virtualWrites.values()) {
      if (write.provider !== name) continue;
      const at = virtual.findIndex((model) => model.id === write.id);
      if (write.model === undefined) virtual = virtual.filter((model) => model.id !== write.id);
      else if (at >= 0) virtual[at] = write.model;
      else virtual.push(write.model);
    }
    return virtual;
  }

  // overlayNames are the providers whose view this process rewrites: the ones it registered, the ones it registered virtual models of, and the keyless virtual providers.
  overlayNames() {
    const names = new Set(this.registryHolds.keys());
    for (const write of this.virtualWrites.values()) names.add(write.provider);
    for (const model of this.hostCatalog.values()) {
      if (model.api === VIRTUAL_MODEL_API && this.keylessVirtualProvider(model.provider)) names.add(model.provider);
    }
    return names;
  }

  // keylessVirtualProvider is whether name is a provider of only virtual models that the Host's state does not report configured. withVirtualModels lists such a provider keyless (virtual-models.ts:187-199), so Pi has it configured and available as soon as a virtual model is registered (model-runtime.ts:974-982), and keeps it so. The Host's provider state lists only the providers a registration, a models.json entry or a credential defines, so it has none for this one.
  keylessVirtualProvider(name) {
    const state = ownEntry(this.hostRegistry.providers, name);
    return state?.configured !== true && state?.modelsConfig === undefined && piBuiltinProvider(name) === undefined && !(this.hostRegistry.registered ?? []).some((entry) => entry.name === name) && this.nativeProviderObjects.get(name) === undefined && this.nativeProviders.get(name) === undefined;
  }

  // overlayProvider rewrites one provider of the view from this process's own registration of it, as Pi's recompose and snapshot update do (model-runtime.ts:298-340, 910-957): its models, whether it is configured and what its auth status reports, and for a provider with no registration left, the registration layer the snapshot still lists.
  overlayProvider(name) {
    const hostState = ownEntry(this.hostRegistry.providers, name);
    const native = this.nativeProviderObjects.get(name)?.provider ?? this.nativeProviders.get(name);
    const extension = native === undefined ? this.registeredProviderConfig(name) : undefined;
    const registered = native !== undefined || extension !== undefined;

    // composeProvider (model-runtime.ts:316-336): the registration over the built-in provider and the models.json layer; a composition that fails leaves the built-in provider.
    let provider = native;
    if (provider === undefined) {
      provider = piBuiltinProvider(name);
      if (extension !== undefined || hostState?.modelsConfig !== undefined) {
        try {
          provider = piProviderComposer().composeModelProvider(name, provider, { getProvider: () => hostState?.modelsConfig }, extension);
        } catch {
          // The built-in provider stands, as in Pi's composeProvider.
        }
      }
    }
    const listed = provider === undefined ? [] : (provider.getAllModels?.() ?? provider.getModels());
    const chat = [];
    const typed = [];
    for (const model of listed) ((model.type ?? "chat") === "chat" ? chat : typed).push(model);
    // withVirtualModels (virtual-models.ts:201-234): the provider's virtual models stay, and hide a physical chat model of the same id.
    // The Host's virtual models of the provider, with the registrations and removals this process made that the Host's snapshot does not show yet.
    const virtual = this.virtualModelsOf(name);
    const hidden = new Set(virtual.map((model) => model.id));
    const physical = chat.filter((model) => !hidden.has(model.id)).map(normalizeModel).filter(Boolean);
    this.setCatalog(replaceProviderEntries(this.catalog, name, [...physical, ...virtual]));

    const providers = { ...this.hostRegistry.providers };
    let listedRegistration = this.hostRegistry.registered;
    if (registered) {
      // markProvisionallyConfigured (model-runtime.ts:910-925): a provider with a stored credential or a configured key is configured at once, and an existing check result is never replaced. getProviderAuthStatus (model-runtime.ts:645-660) reads the registration live after the runtime key and the stored credential.
      const status = piProviderComposer().configuredRequestAuthStatus(hostState?.modelsConfig, extension);
      const stored = hostState?.authStatus?.source === "stored";
      const marked = hostState?.configured !== true && (stored || status?.configured === true);
      const oauthOnly = native ? Boolean(native.auth?.oauth && !native.auth?.apiKey) : Boolean(extension.oauth && !extension.apiKey);
      const checked = hostState?.configured === true;
      let authStatus = hostState?.authStatus;
      if (hostState?.authStatus?.source !== "runtime" && !stored) {
        authStatus = status ?? (checked ? hostState.authStatus : marked ? { configured: true, source: "environment", label: "configured provider" } : { configured: false });
      }
      setOwnEntry(providers, name, { ...hostState, configured: checked || marked, usingOAuth: hostState?.usingOAuth === true || (marked && oauthOnly), authStatus });
    } else {
      // unregisterProvider (model-runtime.ts:951-957) recomposes without the registration layer and rewrites the models; its configured mark and check result stay until the next availability pass.
      listedRegistration = listedRegistration.filter((entry) => entry.name !== name);
      if (hostState !== undefined) {
        const { extensionConfig: _dropped, ...rest } = hostState;
        const status = piProviderComposer().configuredRequestAuthStatus(hostState.modelsConfig, undefined);
        let authStatus = hostState.authStatus;
        if (hostState.authStatus?.source !== "runtime" && hostState.authStatus?.source !== "stored") {
          authStatus = status ?? (hostState.configured === true ? (hostState.authStatus?.source === "environment" ? hostState.authStatus : { configured: true, source: "environment", label: "configured provider" }) : { configured: false });
        }
        setOwnEntry(providers, name, { ...rest, composed: rest.modelsConfig !== undefined, authStatus });
      }
    }
    // A provider of only virtual models needs no credentials: withVirtualModels lists it keyless (virtual-models.ts:187-199), and registerVirtualModel marks it configured at once, before its refresh lands (model-runtime.ts:974-982).
    if (provider === undefined && virtual.length > 0) {
      const state = ownEntry(providers, name);
      setOwnEntry(providers, name, { ...state, configured: true, usingOAuth: state?.usingOAuth === true, authStatus: state?.authStatus?.configured === true ? state.authStatus : { configured: true, source: "environment", label: "virtual" } });
    }
    // Availability follows the provider's auth (virtual-models.ts withVirtualModels): a virtual model this process registered is available when its provider is configured, and one it removed is not.
    const available = ownEntry(providers, name)?.availableModelIds;
    if (Array.isArray(available)) {
      const ids = new Set(available);
      for (const write of this.virtualWrites.values()) {
        if (write.provider !== name) continue;
        if (write.model === undefined) ids.delete(write.id);
        else if (ownEntry(providers, name).configured === true) ids.add(write.id);
      }
      setOwnEntry(providers, name, { ...ownEntry(providers, name), availableModelIds: [...ids] });
    }
    this.registryProviders.delete(name);
    this.registryState = {
      ...this.hostRegistry,
      typedModels: replaceProviderEntries(this.hostRegistry.typedModels ?? [], name, typed.map((model) => ({ ...structuredClone(model) }))),
      providers,
      registered: listedRegistration,
    };
  }

  // setCatalog installs a catalog and keeps this extension's copies of the models that did not change.
  setCatalog(next) {
    if (next === this.catalog) return;
    const copies = new Map();
    for (const [key, copy] of this.models) {
      if (next.get(key) === this.catalog.get(key)) copies.set(key, copy);
    }
    if (this.modelsComplete) {
      for (const [key, template] of next) {
        if (!copies.has(key)) copies.set(key, structuredClone(template));
      }
    }
    this.catalog = next;
    this.models = copies;
  }

  // Compose the same built-in, models.json and extension layers as Pi. Auth
  // methods receive the caller's AuthContext; they do not capture host secrets.
  getRegistryProvider(id) {
    const native = this.contextValues.modelRegistry.getRegisteredNativeProvider(id);
    if (native) return native;
    const state = ownEntry(this.registryState.providers, id);
    const hasModels = this.hasModelsOf(id);
    const config = this.registeredProviderConfig(id) ?? this.registryState.registered?.find(entry => entry.name === id)?.config ?? state?.extensionConfig;
    // A registration held here is a provider even when the snapshot and the model list have none yet.
    if (!state && !hasModels && config === undefined) return undefined;
    // The snapshot predates a registration this process made since, and Pi recomposes inside registerProvider (model-runtime.ts:919-940), so a registration held here makes the provider composed whatever the snapshot says.
    if (!state?.composed && config === undefined) {
      const builtin = piBuiltinProvider(id);
      if (builtin) return builtin;
    }
    // A cell member's re-registration replaces the shared root; Pi recomposes on registration, so a composition is reused only for the root it was built from.
    const cached = this.registryProviders.get(id);
    if (cached && cached.config === config) return cached.provider;
    const provider = piProviderComposer().composeModelProvider(id, piBuiltinProvider(id), { getProvider: () => state?.modelsConfig }, config);
    this.registryProviders.set(id, { config, provider });
    return provider;
  }

  replaceModels(models) {
    this.hostCatalog = catalogOf(models);
    this.catalog = this.hostCatalog;
    this.models = new Map();
    this.modelsComplete = this.catalog.size === 0;
  }

  // The signal of a tool's execute(). Pi hands every tool the run's signal, which is also ctx.signal (agent-loop.ts, runner.ts:917-920), except a nested call whose caller passed options.signal: that call runs with it (runner.ts:979-981), which this runtime holds when the caller is one of its own extensions (the call's executeId) and otherwise sees as the request's own cancellation. Without a run, as when a host executes a tool outside one, the request's cancellation is all there is.
  toolSignal(request, ctx) {
    if (request.own_signal) return this.nestedCalls.get(request.execute_id)?.signal ?? ctx[requestSignal];
    return this.runSignal ? this.runSignal.controller.signal : ctx[requestSignal];
  }

  // The Host's run_signal frame (run_signal.go): a run in progress has one AbortSignal for its whole life, aborted with the run, and none exists while no run is active (runner.ts:917-920, agent.ts:336-338).
  applyRunSignal({ run, active, aborted }) {
    if (!active) {
      this.runSignal = undefined;
      return;
    }
    if (this.runSignal?.id !== run) this.runSignal = { id: run, controller: new AbortController() };
    if (aborted) this.runSignal.controller.abort();
  }

  // ctx.abort(). Pi's abort is synchronous up to agent.abort(), which aborts the active run's controller before it returns (agent-session.ts:2464-2474, 3472-3478; agent.ts:340-342), so a handler that aborts and reads ctx.signal, or the signal its tool received, in the same turn sees it aborted. The host's abort and its run_signal frame follow; the frame finds the controller aborted. Every member of a packed process holds the same run, as every extension holds one agent.
  abortRun() {
    this.runSignal?.controller.abort();
    // pig additive (D232): ctx.abort() aborts only the runs of this group.
    for (const runtime of liveRuntimes) if (runtime.group === this.group) runtime.runSignal?.controller.abort();
    this.fireAndForget("abort", {});
  }

  handleNotify(notify) {
    if (notify.method?.startsWith("ui.editor.")) {
      let args = notify.args;
      try {
        if (typeof args === "string") args = JSON.parse(args);
      } catch {
        return;
      }
      this.editorHost.handleNotify(notify.method, args ?? {});
      return;
    }
    switch (notify.method) {
      case "tool_window_settled": {
        let args = notify.args;
        try {
          if (typeof args === "string") args = JSON.parse(args);
        } catch {
          return;
        }
        this.requestRecords.get(args?.request_id)?.settleWindow?.();
        return;
      }
      case "bash_operations_release": {
        let args = notify.args;
        try {
          if (typeof args === "string") args = JSON.parse(args);
        } catch {
          return;
        }
        this.bashOperations.delete(args?.handle);
        return;
      }
      case "timer_defer": {
        let args = notify.args;
        try {
          if (typeof args === "string") args = JSON.parse(args);
        } catch {
          return;
        }
        setTimerDefer(args?.on === true);
        // The host waits for this ack before it dispatches the command's first event (Turns.Arm): every call this runtime made before the hold is on the wire ahead of it.
        this.conn?.notify("timer_defer_ack", { seq: args?.seq ?? 0 });
        return;
      }
      case "run_signal": {
        let args = notify.args;
        try {
          if (typeof args === "string") args = JSON.parse(args);
        } catch {
          return;
        }
        this.applyRunSignal(args ?? {});
        // The run's abort or end is what a held handler's report waited for (quitDrainState): the transports reportQuitExit referenced stop keeping this process alive, so its loop can drain again and report.
        refreshQuitDrain(drainFor(this.group));
        return;
      }
      case "invalidate": {
        // runner.ts:679-690: the outgoing Session's runner is invalidated, so a captured pi or ctx throws its stale message.
        let args = notify.args;
        try {
          if (typeof args === "string") args = JSON.parse(args);
        } catch {
          args = {};
        }
        this.extensionRuntime.invalidate(args?.message || undefined);
        // pig additive (D19): Pi's runner.invalidate() is synchronous, so the old ctx is stale before reload() goes on (agent-session.ts:3825-3826). The host's reload waits at that point for this acknowledgement (Host.supersedeGenerations): the members this runtime answers locally throw from here on, and every call it made before is on the wire ahead of the acknowledgement.
        if (args?.ack) this.conn?.notify("invalidate_ack", { seq: args.ack });
        return;
      }
      case "runtime_input_end":
        drainFor(this.group).inputEnded = true;
        releaseCommandSuspensions(drainFor(this.group));
        listenForQuitDrain(drainFor(this.group));
        refreshQuitDrain(drainFor(this.group));
        return;
      case "tool_render_release": {
        let args = notify.args;
        try {
          if (typeof args === "string") args = JSON.parse(args);
        } catch {
          return;
        }
        this.toolRenderCards.delete(args?.card);
        return;
      }
      case "render_release": {
        let args = notify.args;
        try {
          if (typeof args === "string") args = JSON.parse(args);
        } catch {
          return;
        }
        this.renderedComponents.delete(args?.key);
        return;
      }
      case "autocomplete.release":
        this.autocomplete.release(notify.args?.id);
        return;
      case "ui.surface_retired": {
        const args = typeof notify.args === "string" ? JSON.parse(notify.args) : notify.args;
        const surface = this.specialSurfaceComponents.get(args?.kind);
        if (!surface || surface.id !== args?.surfaceId) return;
        this.specialSurfaceComponents.delete(args.kind);
        if (args.kind === "footer") this.footerFactory = undefined;
        else this.headerFactory = undefined;
        try {
          surface.component?.dispose?.();
        } catch (err) {
          this.fireAndForget("ui.notify", { message: `${args.kind} dispose failed: ${err?.message || String(err)}`, level: "error" });
        }
        return;
      }
      case "provider_release": {
        this.nativeProviderCallbacks.delete(notify.args?.key);
        return;
      }
      case "provider_superseded": {
        // Another process registered this provider after this member; Pi keeps only the latest effective root.
        const name = (typeof notify.args === "string" ? JSON.parse(notify.args) : notify.args)?.name;
        if (typeof name !== "string") return;
        this.forgetProviderOwnership(name);
        for (const table of [this.providerConfigObjects, this.nativeProviderObjects]) {
          if (table.get(name)?.owner === this) table.delete(name);
        }
        return;
      }
      case "model_registry_update": {
        let args = notify.args;
        if (typeof args === "string") args = JSON.parse(args);
        this.applyModelRegistryState(args);
        return;
      }
      case "model_stream_event": {
        let args = notify.args;
        if (typeof args === "string") args = JSON.parse(args);
        this.modelStreams.get(args?.streamId)?.push(args?.event);
        return;
      }
      case "state_update":
        try {
          const args = typeof notify.args === "string" ? JSON.parse(notify.args) : notify.args;
          const state = args?.state ?? args;
          if (state && typeof state === "object") {
            this.setFrontend(state.frontend === true);
            this.setViewAbilities(state.uiAbilities);
          }
          this.applyState(state);
        } catch {}
        return;
      case "width_change": {
        let args = notify.args;
        try {
          if (typeof args === "string") args = JSON.parse(args);
        } catch {
          args = {};
        }
        const width = Number(args?.width || 0);
        if (width > 0) {
          this.ready.width = width;
          syncTerminalGeometry(this.ready);
          // After the assignment, so a handler reading ctx.width sees the new value.
          for (const handler of [...this.widthChangeHandlers]) {
            try {
              handler(width);
            } catch {}
          }
          for (const key of this.widgets.keys()) this.renderWidget(key);
          for (const overlay of this.customOverlays?.values() || []) {
            overlay.renderFrame();
          }
          this.renderSpecialSurface("header");
          this.renderSpecialSurface("footer");
          this.editorHost.refresh();
        }
        return;
      }
      case "height_change": {
        let args = notify.args;
        try {
          if (typeof args === "string") args = JSON.parse(args);
        } catch {
          args = {};
        }
        const height = Number(args?.height || 0);
        if (height > 0) {
          this.ready.height = height;
          syncTerminalGeometry(this.ready);
          for (const key of this.widgets.keys()) this.renderWidget(key);
          for (const overlay of this.customOverlays?.values() || []) {
            overlay.renderFrame();
          }
          this.renderSpecialSurface("header");
          this.renderSpecialSurface("footer");
          this.editorHost.refresh();
        }
        return;
      }
      case "theme_change": {
        let args = notify.args;
        try {
          if (typeof args === "string") args = JSON.parse(args);
        } catch {
          args = {};
        }
        this.applyThemePalette(args || {});
        for (const key of this.widgets.keys()) this.renderWidget(key);
        for (const overlay of this.customOverlays?.values() || []) overlay.renderFrame();
        this.renderSpecialSurface("header");
        this.renderSpecialSurface("footer");
        this.editorHost.refresh();
        return;
      }
      case "ui.custom.opened": {
        const args = typeof notify.args === "string" ? JSON.parse(notify.args) : notify.args;
        this.customOverlays.get(args?.key)?.onMounted?.(args);
        return;
      }
      case "ui.custom.invalidate": {
        // The host's TUI was invalidated: Pi's TUI.invalidate calls invalidate() on every mounted root and every overlay's component
        // (tui.ts:951-954), and the next frame draws what the component builds then. A theme_change with the new palette precedes
        // this on the connection when the palette changed. count is how many invalidations the host counted since the last notify.
        const args = typeof notify.args === "string" ? JSON.parse(notify.args) : notify.args;
        const overlay = this.customOverlays.get(args?.key);
        const count = Number.isInteger(args?.count) ? args.count : 0;
        if (!overlay?.active || !overlay.component || count < 1) return;
        try {
          for (let i = 0; i < count; i++) overlay.component.invalidate?.();
          overlay.renderFrame();
        } catch (err) {
          overlay.reject?.(err instanceof Error ? err : new Error(String(err)));
        }
        return;
      }
      case "ui.custom.focus": {
        const args = typeof notify.args === "string" ? JSON.parse(notify.args) : notify.args;
        const overlay = this.customOverlays.get(args?.key);
        if (!overlay?.applyFocus) return;
        overlay.applyFocus(Boolean(args?.focused));
        // Pi draws the whole TUI after a focus change, so a component that shows another's focus draws it too.
        this.requestOverlayFrames();
        return;
      }
      case "ui.custom.input": {
        let args = notify.args;
        try {
          if (typeof args === "string") args = JSON.parse(args);
        } catch {
          args = {};
        }
        const overlay = this.customOverlays?.get(args?.key);
        if (!overlay) return;
        if (args.state) overlay.applyHandleState?.(args.state);
        try {
          overlay.component?.handleInput?.(String(args?.data ?? ""));
          overlay.renderImmediate();
        } catch (err) {
          overlay.reject?.(err instanceof Error ? err : new Error(String(err)));
        }
        return;
      }
      case "ui.custom.mouse": {
        // A fullscreen mouse event inside the
        // component's bounds, as Pi's renderer hands it to handleMouse.
        let args = notify.args;
        try {
          if (typeof args === "string") args = JSON.parse(args);
        } catch {
          args = {};
        }
        const overlay = this.customOverlays?.get(args?.key);
        if (!overlay?.component || !args?.event) return;
        try {
          const result = dispatchOverlayMouse(overlay, args.event);
          // Pi's renderer draws again as the result asks, by default after
          // press, click, drag and wheel (applyMouseDispatchResult).
          if (result?.render ?? !["move", "release"].includes(args.event.type)) overlay.renderImmediate();
        } catch (err) {
          overlay.reject?.(err instanceof Error ? err : new Error(String(err)));
        }
        return;
      }
      case "ui.view.evicted": {
        // pig additive (D107): the host dropped these image bytes.
        try {
          const args = typeof notify.args === "string" ? JSON.parse(notify.args) : notify.args;
          this.evictViewImages(args?.refs);
        } catch {}
        return;
      }
      default:
        return;
    }
  }

  // registerProvider stores a provider config. When it carries an upstream
  // config.oauth, the login/refreshToken/getApiKey closures are stripped into
  // oauthProviders (they cannot cross the process boundary) and replaced with a
  // serializable capability descriptor the host uses to build its OAuth proxy.
  registerProvider(name, config) {
    if (typeof name !== "string") {
      this.registerNativeProvider(name);
      return;
    }
    if (!config) throw new Error("Provider config is required when registering by name");
    // A registration made while the extension loads is queued, as Pi's loader queues it (loader.ts:217-218); the model runtime that applies the queue validates it and reports the rejection as a diagnostic, and the extension stays loaded. After the load Pi's registerProvider validates the incoming registration on its own, before it touches the stored configuration, then merges its defined values over the previous effective root (model-runtime.ts:753-766).
    if (this.loadState === "active") piProviderComposer().validateExtensionProvider(name, piBuiltinProvider(name), ownEntry(this.registryState.providers, name)?.modelsConfig, config);
    // A loading member merges over its own queued root, else over the cell's active root, as Pi's flush merges over the effective registration.
    const merged = { ...(this.loadState === "active" ? this.registeredProviderConfig(name) ?? this.foreignProviderConfigForMerge(name) : this.registeredProviderConfigs.get(name) ?? this.providerConfigObjects.get(name)?.config) };
    for (const [key, value] of Object.entries(config)) {
      if (value !== undefined) merged[key] = value;
    }
    this.registryProviders.delete(name);
    this.registeredProviderConfigs.set(name, merged);
    this.nativeProviders.delete(name);
    if (this.loadState === "active") this.transferProviderOwnership(name, merged);
    config = merged;
    if (typeof config.streamSimple === "function") {
      this.providerStreams.set(name, config.streamSimple);
      const {streamSimple, ...serializable} = config;
      config = serializable;
    }
    if (typeof config.refreshModels === "function") {
      this.providerRefreshModels.set(name, config.refreshModels);
      const {refreshModels, ...serializable} = config;
      config = serializable;
    } else this.providerRefreshModels.delete(name);
    // Pi merges the defined values of a re-registration over the previous root (model-runtime.ts:753-766), so a registration that defines neither keeps the implementations of the root it merged over.
    if (config.images !== undefined || config.classifiers !== undefined) {
      this.providerOperations.set(name, { images: config.images, classifiers: config.classifiers });
      const {images, classifiers, ...serializable} = config;
      config = serializable;
    } else this.providerOperations.delete(name);
    const oauth = config.oauth;
    if (oauth && typeof oauth === "object") {
      this.oauthProviders.set(name, oauth);
      config = {
        ...config,
        oauth: {
          name: oauth.name || name,
          isSubscription: oauth.isSubscription === true,
          // types.ts:2026: deprecated and ignored by Pi's auth flows; the host carries the value and never runs a callback server for it.
          ...(oauth.usesCallbackServer === true ? { usesCallbackServer: true } : {}),
          has_login: typeof oauth.login === "function",
          has_refresh: typeof oauth.refreshToken === "function",
          has_get_api_key: typeof oauth.getApiKey === "function",
          ...(typeof oauth.modifyModels === "function" ? { has_modify_models: true } : {}),
        },
      };
    }
    this.providers.set(name, config);
    if (this.providersSent) this.holdRegistryWrite(name, this.fireAndForget("registerProvider", { ...this.providerDeclaration(name, config), configRef: this.providerConfigRef(merged) }));
    this.refreshCurrentModelFromRegistry();
  }

  // agent-session.ts _refreshCurrentModelFromRegistry: registerProvider, registerNativeProvider and unregisterProvider replace the Session's model with the registry's object for the same provider and id before they return. The write is held over this process's registry view, which the Host's answer and its state push confirm later.
  refreshCurrentModelFromRegistry() {
    const current = this.state.model;
    if (!current) return;
    const refreshed = this.contextValues.modelRegistry?.find?.(current.provider, current.id);
    if (!refreshed) return;
    this.state.model = normalizeModel(refreshed);
    this.contextValues.model = normalizeModel(this.state.model);
  }

  // The declaration of a provider config, as the register frame and a registration after the factory carry it: the config without its callbacks, and the operations that run in this process.
  providerDeclaration(name, config) {
    return { name, config, ...(this.providerStreams.has(name) ? { stream_simple: true } : {}), ...(this.providerRefreshModels.has(name) ? { refresh_models: true } : {}), ...this.providerOperationAPIs(name) };
  }

  // types.ts:1930 ProviderConfig.refreshModels: the callback runs here with the refresh context the host sent and a publish whose calls reach the host's refresh while this request is in flight (provider.callback calls of the request); a publication's update runs here by token (provider_sync "update"). Pi's composer calls it with the effective registered root as its receiver and publishes the models it returns itself, so the models are the answer.
  async runProviderRefreshModels(id, name, context, signal) {
    const refresh = this.providerRefreshModels.get(name);
    if (typeof refresh !== "function") throw new Error(`Provider ${name} has no refreshModels`);
    const input = refreshModelsContext(context, async publication => {
      const { update, ...value } = publication;
      const token = randomUUID();
      if (update) this.providerUpdates.set(token, update);
      try { return await this.call("provider.callback", { provider: name, method: "publish", params: { publication: value, token: update ? token : undefined } }, { parent: id }); }
      finally { this.providerUpdates.delete(token); }
    }, signal);
    return (await refresh.call(this.registeredProviderConfig(name), input)) ?? null;
  }

  // The APIs a provider config implements, as the register frame names them.
  providerOperationAPIs(name) {
    const operations = this.providerOperations.get(name);
    const apis = (implementations, method) => Object.entries(implementations ?? {}).filter(([, implementation]) => typeof implementation?.[method] === "function").map(([api]) => api).sort();
    const images = apis(operations?.images, "generateImages");
    const classifiers = apis(operations?.classifiers, "classify");
    return { ...(images.length > 0 ? { image_apis: images } : {}), ...(classifiers.length > 0 ? { classifier_apis: classifiers } : {}) };
  }

  // Native callbacks remain in their owning process; the host installs reverse-call proxies.
  registerNativeProvider(provider) {
    if (!provider || typeof provider.id !== "string" || !provider.id.trim()) throw new Error("Provider id must not be empty.");
    let key = uuid();
    const previous = this.nativeProviders.get(provider.id);
    if (previous && !this.providersSent) this.nativeProviderCallbacks.delete(this.nativeProviderKeys.get(previous));
    this.nativeProviderKeys.set(provider, key);
    this.nativeProviderCallbacks.set(key, provider);
    const declaration=nativeDeclaration(provider, key);
    this.registeredProviderConfigs.delete(provider.id);
    this.providerStreams.delete(provider.id);
    this.providerOperations.delete(provider.id);
    this.providerRefreshModels.delete(provider.id);
    this.providers.delete(provider.id);
    this.nativeProviders.set(provider.id, provider);
    if (this.loadState === "active") {
      this.transferProviderOwnership(provider.id, undefined);
      this.nativeProviderObjects.set(provider.id, { owner: this, provider });
    }
    if (this.providersSent) {
      this.holdRegistryWrite(provider.id, this.fireAndForget("registerProvider", { name: provider.id, config: {}, native: declaration }));
    } else {
      const models = this.allModels();
      for(const [key,model] of models) if(model.provider===provider.id)models.delete(key);
      for(const model of declaration.models) models.set(modelRegistryKey(provider.id,model.id),normalizeModel(model));
    }
    this.refreshCurrentModelFromRegistry();
  }

  unregisterProvider(name) {
    this.registryProviders.delete(name);
    this.providers.delete(name);
    this.providerStreams.delete(name);
    this.providerOperations.delete(name);
    this.providerRefreshModels.delete(name);
    this.oauthProviders.delete(name);
    this.registeredProviderConfigs.delete(name);
    this.nativeProviders.delete(name);
    if (this.loadState === "active") this.transferProviderOwnership(name, undefined);
    if (this.providersSent) this.holdRegistryWrite(name, this.fireAndForget("unregisterProvider", { name }));
    this.refreshCurrentModelFromRegistry();
  }

  // The Host forwards its caller's abort to a request that already settled while the extension still holds refreshSignal, until releaseRetainedSignal reports that it does not.
  retainSignal(id, source, refreshSignal) {
    const controller = this.activeRequests.get(id);
    if (!controller || controller.signal !== source) return;
    this.signalControllers.set(source, controller);
    this.retainedSignals.set(id, { source: new WeakRef(source) });
    this.signalRegistry.register(refreshSignal, id);
  }

  retainedController(id) {
    const source = this.retainedSignals.get(id)?.source.deref();
    return source && this.signalControllers.get(source);
  }

  releaseRetainedSignal(id) {
    if (!this.retainedSignals.delete(id)) return;
    this.notify("oauth.signal_release", { request_id: id });
  }

  // dispatchOAuth answers an oauth_* request. The provider is keyed by
  // request.tool because oauth_* frames carry no provider field of their own.
  // signal is the host request's abort signal. Pi passes refreshToken the caller's signal, composed with AbortSignal.timeout(15_000) only by resolveStoredOAuth (auth/resolve.ts:149-153, models.ts:474), and login the interaction's signal (provider-composer.ts:281-292); an extension may retain either after the callback returns, and it stays live and unaborted until its own source fires.
  async dispatchOAuth(id, request, signal) {
    const provider = this.oauthProviders.get(request.tool);
    if (!provider) throw new Error(`unknown oauth provider: ${request.tool}`);
    switch (request.method) {
      case "oauth_login": {
        if (typeof provider.login !== "function") throw new Error("provider does not support login");
        const creds = await provider.login(new OAuthLoginCallbacks(this, signal));
        await this.respond(id, oauthCredsToWire(creds));
        return;
      }
      case "oauth_refresh": {
        if (typeof provider.refreshToken !== "function") throw new Error("provider does not support refresh");
        // The Host sends signal_timeout_ms for a stored-credential refresh, whose signal is AbortSignal.timeout alone (the Host never cancels it for the caller); any other refresh gets the request's cancellation.
        const refreshSignal = typeof request.signal_timeout_ms === "number" ? AbortSignal.any([signal, AbortSignal.timeout(request.signal_timeout_ms)]) : signal;
        this.retainSignal(id, signal, refreshSignal);
        const creds = await provider.refreshToken(oauthCredsFromWire(request.args), refreshSignal);
        await this.respond(id, oauthCredsToWire(creds));
        return;
      }
      case "oauth_get_api_key": {
        const key = typeof provider.getApiKey === "function"
          ? provider.getApiKey(oauthCredsFromWire(request.args))
          : (request.args?.access ?? "");
        await this.respond(id, { apiKey: String(key ?? "") });
        return;
      }
      case "oauth_modify_models": {
        // types.ts:2034: the legacy synchronous projection of the registered models by the stored credential; the host sends the chat models and the stored credential.
        if (typeof provider.modifyModels !== "function") throw new Error("provider does not support modifyModels");
        // provider-composer.ts:564-569 spreads the result into the model list, so a result that is not iterable is the TypeError of that spread, V8's own text.
        const models = [...provider.modifyModels(request.args?.models ?? [], oauthCredsFromWire(request.args?.credentials))];
        await this.respond(id, { models });
        return;
      }
      default:
        throw new Error(`unknown oauth method: ${request.method}`);
    }
  }

  async handleRequest(id, request, ctx) {
    try {
      switch (request.method) {
        case "event_loop_turn": {
          // pig additive (D19): the host's tool ran outside this event loop. One turn runs the immediates the process queued, and the notify reaches the host behind every call they sent, before the response.
          await new Promise(resolve => setImmediate(resolve));
          this.notify("event_loop_turned", { turn: request.args?.turn ?? 0 });
          await this.respond(id, {});
          return;
        }
        case "facet": {
          await this.respond(id, await dispatchFacet(this, request, { signal: ctx[requestSignal] }));
          return;
        }
        case "provider_object_callback": {
          const result = await dispatchProviderObjectCallback(this, request);
          await this.respond(id, result);
          return;
        }
        case "provider_call":
        case "provider_stream": {
          const result=await dispatchNativeProvider(this,id,request,{ signal: ctx[requestSignal] });
          await this.respond(id,result);
          return;
        }
        case "provider_stream_simple": {
          const callback = this.providerStreams.get(request.tool);
          if (!callback) throw new Error(`unknown provider stream: ${request.tool}`);
          const {model, context, options} = request.args;
          // Pi's composer calls extension.streamSimple with the effective registered root as its receiver (provider-composer.ts:500-501).
          const stream = await callback.call(this.registeredProviderConfig(request.tool), model, context, {...options, signal:ctx[requestSignal]});
          // Pi's consumer has no check of the signal (agent-loop.ts:424-478): what the author's stream gives after the abort of its signal, a signal-only cancel, is forwarded, and its result is the answer. An ordinary cancel ends the request.
          const controller = this.activeRequests.get(id);
          for await (const event of stream) {
            if (cancelsHostCalls(controller)) throw new Error("provider stream aborted");
            const accepted = this.conn.send({type:"notify", notify:{method:"provider_stream_event",args:{request_id:id,result:event}}});
            if (!accepted) {
              // The request waits for this runtime's transport here, not for its author: meanwhile it is not held by its author (quitDrainState), the transport keeps the process alive, and a loop that is empty but for this wait is not reported as drained.
              const record = this.requestRecords.get(id);
              if (record) { record.forwarding = true; refreshQuitDrain(drainFor(this.group)); }
              try {
                await new Promise((resolve,reject)=>{
                  const finish=(error)=>{this.conn.socket.off("drain",drain);this.conn.socket.off("close",closed);ctx[requestSignal].removeEventListener("abort",aborted);error?reject(error):resolve();};
                  const drain=()=>finish();const closed=()=>finish(new Error("extension connection closed"));const aborted=()=>{if(cancelsHostCalls(controller))finish(new Error("provider stream aborted"));};
                  this.conn.socket.once("drain",drain);this.conn.socket.once("close",closed);ctx[requestSignal].addEventListener("abort",aborted,{once:true});if(ctx[requestSignal].aborted)aborted();
                });
              } finally {
                if (record) { record.forwarding = false; refreshQuitDrain(drainFor(this.group)); }
              }
            }
          }
          // The stream ended. An ordinary cancel that arrived first has ended the request, and the answer is the abort, as in the Go, Python, Rust and Lisp SDKs, which read the cancel once more after their forwarding loop; one that arrives later finds the stream ended and forwarded, and the request keeps its result.
          if (cancelsHostCalls(controller)) throw new Error("provider stream aborted");
          await this.respond(id, await stream.result());
          return;
        }
        case "user_bash_exec": {
          // types.ts BashOperations.exec: the object the user_bash reply named runs the command; onData chunks stream before the answer and the request's cancellation is the signal.
          const operations = this.bashOperations.get(request.tool);
          if (typeof operations?.exec !== "function") throw new Error(`unknown bash operations: ${request.tool}`);
          const { command, cwd, timeout, env } = request.args ?? {};
          let done = false;
          const onData = (data) => {
            if (done) return;
            const bytes = typeof data === "string" ? Buffer.from(data) : Buffer.from(data);
            this.notify("tool_update", { request_id: id, result: { data: bytes.toString("base64") } });
          };
          let result;
          try {
            result = await operations.exec(command, cwd, { onData, signal: ctx[requestSignal], ...(timeout === undefined ? {} : { timeout }), ...(env === undefined ? {} : { env }) });
          } finally {
            done = true;
          }
          await this.respond(id, { exitCode: result?.exitCode ?? null });
          return;
        }
        case "provider_operation": {
          // types.ts:1896-1898: the implementation of the config's image or classifier API runs here with the model, the context and the resolved request options; its result, or its error, is the answer.
          const { kind, api, model, context, options } = request.args ?? {};
          if (kind === "refreshModels") {
            await this.respond(id, await this.runProviderRefreshModels(id, request.tool, context ?? {}, ctx[requestSignal]));
            return;
          }
          if (kind !== "images" && kind !== "classifiers") throw new Error(`Unknown provider operation ${JSON.stringify(kind)}`);
          const label = kind === "images" ? "image" : "classifier";
          const method = kind === "images" ? "generateImages" : "classify";
          const implementation = this.providerOperations.get(request.tool)?.[kind]?.[api];
          if (typeof implementation?.[method] !== "function") throw new Error(`Provider ${request.tool} has no ${label} implementation for ${JSON.stringify(api)}`);
          await this.respond(id, await implementation[method](model, context, { ...options, signal: ctx[requestSignal] }));
          return;
        }
        case "tool_call": {
          const tool = this.tools.get(request.tool);
          if (!tool) throw new Error(`unknown tool: ${request.tool}`);
          // agent-loop.ts:707-716: the Host ran prepareArguments (tool_prepare_arguments) before it validated, so these arguments are the prepared ones.
          const params = request.args || {};
          // Upstream passes a live AbortSignal and an onUpdate that streams
          // partial results; both end with this request.
          let done = false;
          const onUpdate = (partial) => {
            if (!done) this.notify("tool_update", { request_id: id, result: this.normalizeToolResult(partial) });
          };
          let result;
          try {
            const pending = tool.execute?.(request.tool_call_id, params, this.toolSignal(request, ctx), onUpdate, this.addToolContext(ctx, request.tool_call_id, request.tool_call_index, params));
            // Calling an async execute runs its synchronous prefix before it returns its Promise (agent-loop.ts:619-647: Pi starts the next call of the batch only then). A prefix that took a place in the host's file mutation queue (withFileMutationQueue) sent that call before this point, so the host registers the edit and write calls behind this tool after it. A Promise that settles in the microtasks that follow needs no report: its answer ends the wait.
            this.reportToolPrefixOver(id, pending);
            result = await pending;
          } finally {
            done = true;
          }
          await this.respond(id, this.normalizeToolResult(result));
          return;
        }
        case "tool_prepare_arguments": {
          // agent-loop.ts:707-716: prepareToolCall runs the synchronous hook on the model's arguments, then validates what it returns.
          const tool = this.tools.get(request.tool);
          if (typeof tool?.prepareArguments !== "function") throw new Error(`tool ${request.tool} has no prepareArguments`);
          await this.respond(id, tool.prepareArguments(request.args || {}));
          return;
        }
        case "tool_prepare_loadout": {
          // agent-session.ts:1514-1519: the hook is synchronous and answers from the loadout the session built.
          const tool = this.tools.get(request.tool);
          if (typeof tool?.prepareLoadout !== "function") throw new Error(`tool ${request.tool} has no prepareLoadout`);
          const payload = request.args ?? {};
          const exposures = payload.exposures ?? {};
          const namespaces = payload.namespaces ?? {};
          const promptGuidelines = payload.promptGuidelines ?? {};
          const loadout = {
            declared: payload.declared ?? [],
            callable: payload.callable ?? [],
            registered: payload.registered ?? [],
            // A tool without a definition is "direct" (agent-session.ts:1480-1482).
            getExposure: (name) => (Object.hasOwn(exposures, name) ? exposures[name] : "direct"),
            getNamespace: (name) => (Object.hasOwn(namespaces, name) ? namespaces[name] : undefined),
            // A tool without guidelines has none (agent-session.ts getPromptGuidelines).
            getPromptGuidelines: (name) => (Object.hasOwn(promptGuidelines, name) ? promptGuidelines[name] : []),
          };
          await this.respond(id, tool.prepareLoadout(loadout) ?? null);
          return;
        }
        case "execute_tool_update": {
          // The Host waits for each partial result of a nested call, in order and before the outcome. Pi calls onUpdate for every partial result, even after one threw; the throw skips that update's event and rejects the call with the first error after the tool returned (nested-tool-calls.ts:219-231, agent-loop.ts:833-845). The answer tells the Host.
          const nested = this.nestedCalls.get(request.args?.executeId);
          if (nested?.onUpdate === undefined) { await this.respond(id, null); return; }
          try { nested.onUpdate(request.args.result); }
          catch (error) {
            if (!nested.hasFailure) { nested.hasFailure = true; nested.failure = error; }
            await this.respond(id, null, error);
            return;
          }
          await this.respond(id, null);
          return;
        }
        case "virtual_model_route": {
          // loader.ts:485-487: the route runs with the request and a fresh context, after the runner bound.
          const { provider, id: modelId, request: routeRequest } = request.args ?? {};
          const model = this.virtualModels.get(JSON.stringify([provider, modelId]));
          if (!model) throw new Error(`unknown virtual model ${provider}/${modelId}`);
          const routed = await model.route({
            ...routeRequest,
            model: normalizeModel(routeRequest.model),
            ...(routeRequest.previous ? { previous: { ...routeRequest.previous, model: normalizeModel(routeRequest.previous.model) } } : {}),
            ...(routeRequest.failed ? { failed: { ...routeRequest.failed, model: normalizeModel(routeRequest.failed.model) } } : {}),
            signal: ctx[requestSignal],
          }, ctx);
          // agent-session.ts:788 keeps the state when `route.state === request.state`. Identity is observable here and not across the process boundary, so the reply says it.
          await this.respond(id, { model: routed.model, thinkingLevel: routed.thinkingLevel, state: routed.state, ...(routed.state !== undefined && routed.state === routeRequest.state ? { stateUnchanged: true } : {}) });
          return;
        }
        case "model_stream_callback": {
          const { streamId, callback, value } = request.args;
          const owned = this.modelStreamCallbacks.get(streamId);
          // Closing an already disposed response is idempotent; a provider's deferred Body.Close may follow its terminal stream event.
          if (!owned && callback === "fetchClose") { await this.respond(id, null); return; }
          const fn = owned?.[callback];
          if (typeof fn !== "function") throw new Error(`unknown model stream callback ${streamId}/${callback}`);
          let result;
          try {
            result = await fn(value, owned.model, ctx[requestSignal]);
          } finally {
            // Pi's provider sees the aborted signal before classifying a callback rejection. Wait for the host to apply cancellation before publishing the reverse-call response.
            if (owned.cancellation) await owned.cancellation;
          }
          await this.respond(id, callback === "onPayload" ? { defined: result !== undefined, value: result } : result);
          return;
        }
        case "command_argument_completions": {
          const cmd = this.commands.get(request.tool);
          if (typeof cmd?.getArgumentCompletions !== "function") throw new Error(`command ${request.tool} has no getArgumentCompletions`);
          const items = await cmd.getArgumentCompletions(request.args ?? "");
          await this.respond(id, Array.isArray(items) ? items : null);
          return;
        }
        case "with_session": {
          // agent-session-runtime.ts:187-194: the callback runs with the replacement Session's context and its settlement settles the replacement call.
          const { handle, ready } = request.args ?? {};
          const entry = this.withSessionCallbacks.get(handle);
          if (!entry) throw new Error(`unknown withSession callback ${handle}`);
          try {
            await entry.callback(this.createReplacedSessionContext(ready ?? {}, id));
          } catch (error) {
            entry.failed = true;
            entry.error = error;
            throw error;
          }
          await this.respond(id, null);
          return;
        }
        case "setup": {
          // agent-session-runtime.ts:254-257: the callback seeds the replacement Session through its SessionManager and its settlement settles the replacement call.
          const { handle } = request.args ?? {};
          const entry = this.setupCallbacks.get(handle);
          if (!entry) throw new Error(`unknown setup callback ${handle}`);
          const owner = this.requestContext.getStore();
          const parent = () => (owner?.id === id && !owner.settled ? id : this.activeRequest()?.id ?? "");
          try {
            await entry.callback(new SetupSessionManager(this, parent));
          } catch (error) {
            entry.failed = true;
            entry.error = error;
            throw error;
          }
          await this.respond(id, null);
          return;
        }
        case "command": {
          const cmd = this.commands.get(request.tool);
          if (!cmd) throw new Error(`unknown command: ${request.tool}`);
          const owner = this.requestContext.getStore();
          if (owner?.id === id) owner.command = true;
          if (owner?.id === id && this.contextValues.mode === "rpc") {
            owner.reportsWait = true;
            armRequestWindow(owner, true);
          }
          const pending = cmd.handler?.(request.args ?? "", ctx);
          if (owner?.id === id) Promise.resolve(pending).then(() => { owner.handlerSettled = true; }, () => { owner.handlerSettled = true; });
          await pending;
          await this.respond(id, null);
          return;
        }
        case "event": {
          if (request.streamError) throw request.streamError;
          const handlers = this.handlers.get(request.event) ?? [];
          const selected = handlers.find(({ id: handlerId }) => handlerId === request.handler_id);
          if (!selected) throw new Error(`unknown event handler ${request.handler_id} for ${request.event}`);
          // pig divergence (D657): one request frame for each handler, decoded for this call, so a write to the payload reaches no other handler (the message objects of a message event are shared per process, D541). Pi hands every handler of an emit the one event object.
          const event = request.args ?? {};
          if (Array.isArray(request.message_seqs)) shareEventMessages(request.event, event, request.message_seqs);
          // Upstream preparation.fileOps holds Set<string> values; the wire
          // carries arrays (FileOperations.MarshalJSON).
          const fileOps = request.event === "session_before_compact" ? event.preparation?.fileOps : undefined;
          // Upstream hands these handlers an AbortSignal; the host cancels the
          // request when Pi would abort it.
          if (request.event === "session_before_compact" || request.event === "session_before_tree") {
            event.signal = ctx[requestSignal];
          }
          if (fileOps) {
            for (const key of ["read", "written", "edited"]) fileOps[key] = new Set(fileOps[key] ?? []);
          }
          // pig additive (D19): preserve boundary mutations alongside handler errors. A turn_end handler also edits the turn's messages in place (Pi hands every handler the turn's message objects, agent-session.ts _dispatchTurnEndBoundary): the reply carries the ones it left different, beside the boundary members.
          if (request.event === "agent_before_settle" || request.event === "turn_end") {
            const entries = event.entries;
            const messages = eventEditMessages(request.event, event);
            const before = snapshotEventMessages(messages);
            let result;
            let error;
            try {
              const pending = selected.handler(event, ctx);
              if (request.event === "agent_before_settle") this.armSettleTailWindow(id, ctx);
              result = await pending;
            } catch (err) {
              error = err instanceof Error ? err : new Error(String(err));
            }
            const edits = eventMessageEdits(messages, before);
            await this.respond(id, { _pigBoundaryEntries: entries, _pigBoundaryResult: result, ...(edits ? { _pigEventEdits: edits } : {}) }, error);
            return;
          }
          // Pi hands every tool_call handler the one event object, and a handler edits event.input in place (runner.ts emitToolCall). The host cannot share the object, so the reply carries the input the handler left, when it differs from the one it received, even if the handler failed. The tool runs with the object the event carried (agent-loop.ts prepareToolCall passes the same args to beforeToolCall and execute), so a handler that assigns a new object to event.input changes nothing the tool receives; the next handlers read the assigned object, which the reply carries apart from the edit.
          if (request.event === "tool_call") {
            const input = event.input;
            const before = JSON.stringify(input);
            let result;
            let error;
            try {
              result = await selected.handler(event, ctx);
            } catch (err) {
              // upstream: agent-session.ts _beforeToolCall rethrows an Error and wraps any other thrown value.
              error = err instanceof Error ? err : new Error(`Extension failed, blocking execution: ${String(err)}`);
            }
            const edited = JSON.stringify(input) !== before;
            // A handler that assigns a new object to event.input leaves it in the one event the next handlers receive (runner.ts emitToolCall), and the tool still runs with the object it carried.
            const assigned = event.input !== input;
            await this.respond(id, { ...(edited ? { _pigToolCallInput: input } : {}), ...(assigned ? { _pigToolCallEventInput: event.input } : {}), _pigToolCallResult: result }, error);
            return;
          }
          if (request.event === "before_agent_start") {
            const options = event.systemPromptOptions;
            // Pi's normalized options always carry every collection; the host omits an empty one. A handler's own null stays.
            for (const [name, empty] of [["selectedTools", () => []], ["hiddenTools", () => []], ["toolSnippets", () => ({})], ["toolGuidelines", () => ({})], ["promptGuidelines", () => []], ["contextFiles", () => []], ["skills", () => []]]) {
              if (options[name] === undefined) options[name] = empty();
            }
            // runner.ts:1426-1450 renderCurrentSystemPrompt: event.systemPrompt and ctx.getSystemPrompt() render the shared options when read, so the handler's own edit shows at once. The host rendered the event's prompt for the options it sent; options that differ from those it renders again.
            const owner = this.requestContext.getStore();
            let rendered = { key: JSON.stringify(options), prompt: event.systemPrompt };
            const renderCurrentSystemPrompt = () => {
              const key = JSON.stringify(options);
              if (key !== rendered.key) {
                const parent = owner && !owner.settled ? owner.id : this.activeRequest()?.id ?? "";
                rendered = { key, prompt: this.conn.callSync("renderSystemPrompt", { options }, parent)?.prompt ?? "" };
              }
              return rendered.prompt;
            };
            Object.defineProperty(event, "systemPrompt", { enumerable: true, configurable: true, get: renderCurrentSystemPrompt });
            ctx.getSystemPrompt = () => {
              this.extensionRuntime.assertActive();
              return renderCurrentSystemPrompt();
            };
            this.armHandlerWaitWindow(id);
            let result;
            let error;
            try {
              result = await selected.handler(event, ctx);
            } catch (err) {
              error = err instanceof Error ? err : new Error(String(err));
            }
            await this.respond(id, { _pigPromptSections: options.sections, _pigPromptSelectedTools: options.selectedTools, _pigPromptOptions: options, _pigPromptResult: result }, error);
            return;
          }
          // Pi hands every message_end handler the one message and stores that object (runner.ts emitMessageEnd, agent-session.ts appendMessage), so a handler's in-place edit of event.message is the message the next handlers, turn_end, agent_end and the entry hold. The host cannot share the object, so the reply carries the message the handler left, when it differs from the one it received, even if the handler failed (the host writes it into the message, as it does a tool_call's edited input).
          if (request.event === "message_start" || request.event === "message_end" || request.event === "agent_end") {
            const messages = eventEditMessages(request.event, event);
            const before = snapshotEventMessages(messages);
            const membersBefore = MEMBER_EVENTS.has(request.event) ? { ...event } : undefined;
            let result;
            let error;
            try {
              const pending = selected.handler(event, ctx);
              // As below: a shutdown the handler asked for in its synchronous prefix closes its window in print, JSON and RPC mode.
              const shutdownOwner = this.requestContext.getStore();
              if (shutdownOwner?.id === id && shutdownOwner.quit && (this.contextValues.mode === "rpc" || PROMPT_END_MODES.has(this.contextValues.mode))) armRequestWindow(shutdownOwner);
              result = await pending;
            } catch (err) {
              error = err instanceof Error ? err : new Error(String(err));
            }
            const messageEdits = eventMessageEdits(messages, before);
            const memberEdits = membersBefore ? eventMemberEdits(event, membersBefore) : undefined;
            const edits = messageEdits || memberEdits ? [...(messageEdits ?? []), ...(memberEdits ?? [])] : undefined;
            await this.respond(id, { ...(edits ? { _pigEventEdits: edits } : {}), _pigEventResult: result }, error);
            return;
          }
          // Pi hands every tool_result handler the one currentEvent, so a member a handler assigns on it (content, details, isError, structuredContent, usage) is what the next handler sees, and an edit made to an object the caller handed over (a block of the content, a member of the details) is in the caller's result too (runner.ts emitToolResult, agent-session.ts _afterToolCall). The host cannot share the event, so the reply names the members the handler left different from the ones it received, with their new values, and, of those, the ones it edited in the very object it received instead of replacing; the reply carries them also when the handler threw.
          if (request.event === "tool_result") {
            const names = ["content", "details", "isError", "structuredContent", "usage"];
            const received = names.map((name) => event[name]);
            const before = received.map((value) => JSON.stringify(value));
            let result;
            let error;
            try {
              const pending = selected.handler(event, ctx);
              // As above: a shutdown the handler asked for in its synchronous prefix closes its window in print, JSON and RPC mode.
              const shutdownOwner = this.requestContext.getStore();
              if (shutdownOwner?.id === id && shutdownOwner.quit && (this.contextValues.mode === "rpc" || PROMPT_END_MODES.has(this.contextValues.mode))) armRequestWindow(shutdownOwner);
              result = await pending;
            } catch (err) {
              error = err instanceof Error ? err : new Error(String(err));
            }
            const changed = names.filter((name, i) => JSON.stringify(event[name]) !== before[i]);
            const edits = changed.length === 0 ? undefined : {
              members: Object.fromEntries(changed.filter((name) => event[name] !== undefined).map((name) => [name, event[name]])),
              changed,
              shared: changed.filter((name) => event[name] === received[names.indexOf(name)] && typeof event[name] === "object" && event[name] !== null),
            };
            await this.respond(id, { ...(edits ? { _pigToolResultEdits: edits } : {}), _pigToolResultResult: result }, error);
            return;
          }
          // Pi hands every before_provider_request handler the one payload and sends what the runner returns, so a handler's in-place edit of event.payload is in the request when it returns nothing (runner.ts emitBeforeProviderRequest returns currentPayload), even when it throws afterwards. The host cannot share the object, so a handler that returned undefined sends the payload it left when its JSON text differs from the one it received. A handler that returns a value replaces the payload with it and the edit of the old object is dropped; assigning event.payload changes nothing (the event is made for each handler). before_provider_headers is the same without a result: its handlers mutate event.headers in place and the return value is ignored (runner.ts emitBeforeProviderHeaders), so the reply is the headers object the handler left.
          if (request.event === "before_provider_request" || request.event === "before_provider_headers") {
            const headers = request.event === "before_provider_headers";
            const shared = headers ? event.headers : event.payload;
            const before = !headers && shared && typeof shared === "object" ? JSON.stringify(shared) : undefined;
            let result;
            let error;
            try {
              const pending = selected.handler(event, ctx);
              // As below: a shutdown the handler asked for in its synchronous prefix closes its window in print, JSON and RPC mode.
              const shutdownOwner = this.requestContext.getStore();
              if (shutdownOwner?.id === id && shutdownOwner.quit && (this.contextValues.mode === "rpc" || PROMPT_END_MODES.has(this.contextValues.mode))) armRequestWindow(shutdownOwner);
              result = await pending;
            } catch (err) {
              error = err instanceof Error ? err : new Error(String(err));
            }
            if (headers) result = shared ?? {};
            else if (result === undefined && before !== undefined) {
              try {
                if (JSON.stringify(shared) !== before) result = shared;
              } catch (err) {
                error ??= err instanceof Error ? err : new Error(String(err));
              }
            }
            await this.respond(id, result, error);
            return;
          }
          const messages = event.messages;
          const snapshot = Array.isArray(messages) ? messages.slice() : undefined;
          // message_update, turn_start and agent_start (message_start and agent_end replied above): a member a handler assigns, reassigns or deletes is what the later handlers of the dispatch see (runner.ts emit), so the reply carries the members it left different, also from a handler that threw.
          const membersBefore = MEMBER_EVENTS.has(request.event) ? { ...event } : undefined;
          // A reply for a list the handler left as it was, with no edit to any message, omits the list: the host already holds it.
          const encodedBefore = snapshot && (request.event === "context" || request.event === "context_with_system") ? contextMessagesEncoding(messages) : undefined;
          if (request.event === "input") this.armHandlerWaitWindow(id);
          let pending;
          try {
            pending = selected.handler(event, ctx);
          } catch (err) {
            // A context handler that throws before its first await fails as one that rejects: its edit of a message is kept.
            if (membersBefore) {
              const memberEdits = eventMemberEdits(event, membersBefore);
              if (memberEdits) {
                await this.respond(id, { _pigEventEdits: memberEdits }, err instanceof Error ? err : new Error(String(err)));
                return;
              }
            }
            if (request.event !== "context" || !snapshot) throw err;
            pending = Promise.reject(err);
          }
          const shutdownOwner = this.requestContext.getStore();
          // The host also hears in print and JSON mode when the handler's window closes: Pi's run, held still while a signal's disposal runs synchronously, goes on from that turn of its loop.
          if (shutdownOwner?.id === id && shutdownOwner.quit && (this.contextValues.mode === "rpc" || PROMPT_END_MODES.has(this.contextValues.mode))) armRequestWindow(shutdownOwner);
          if (request.event === "agent_settled") this.armSettleTailWindow(id, ctx);
          // pig additive (D19): Pi's reload awaits its session_shutdown, session_start and resources_discover handlers in one chain of microtasks unless a handler waits on a timer or I/O, during which Pi reads stdin (agent-session.ts:3815-3861). The host holds stdin through the reload, so such a handler reports its wait as a settle-tail handler does.
          if ((request.event === "session_shutdown" || request.event === "session_start" || request.event === "resources_discover") && event?.reason === "reload") this.armSettleTailWindow(id, ctx);
          // Calling an async handler executes its synchronous prefix before returning its Promise. Unawaited notifications admit the next caller at that boundary; Pi emits session_info_changed and thinking_level_select with `void runner.emit` (agent-session.ts:2629, 3946).
          // A handler that returned a non-thenable (synchronous return) never suspended: do not emit a synthetic blocked/external_io report so a later handler in the same emission starts unsealed, matching Pi 1.6.0.
          if (request.event === "ui_prompt_start" || request.event === "ui_prompt_end" || request.event === "session_info_changed" || request.event === "thinking_level_select") {
            const isThenable = pending !== null && (typeof pending === "object" || typeof pending === "function") && typeof pending.then === "function";
            if (isThenable || (this.conn?.syncWaits ?? 0) > 0 || request.event === "ui_prompt_start" || request.event === "ui_prompt_end") {
              this.conn.requestState(id, "blocked", "external_io");
              if (shutdownOwner?.id === id) shutdownOwner.suspensionReported = true;
            }
          }
          if (request.event === "session_shutdown" && this.contextValues.mode === "rpc") await this.acknowledgeInvocation(id, pending);
          let result;
          try {
            result = await pending;
          } catch (err) {
            if (membersBefore) {
              const memberEdits = eventMemberEdits(event, membersBefore);
              if (memberEdits) {
                await this.respond(id, { _pigEventEdits: memberEdits }, err instanceof Error ? err : new Error(String(err)));
                return;
              }
            }
            if (request.event !== "context" || !snapshot) throw err;
            // Pi hands a context handler a filtered copy of the list over the one set of message objects (runner.ts emitContext): an edit to a message stays after a throw and a change to the list does not, so the reply of a failed handler carries the messages it was handed, as it left them.
            await this.respond(id, { messages: snapshot, _pigContextUnchanged: true }, err instanceof Error ? err : new Error(String(err)));
            return;
          }
          if ((request.event === "context" || request.event === "context_with_system") && snapshot) {
            const returned = result?.messages ?? messages;
            const unchanged = returned.length === snapshot.length && returned.every((message, i) => message === snapshot[i]);
            result = unchanged && encodedBefore !== undefined && contextMessagesEncoding(returned) === encodedBefore ? { _pigContextUnchanged: true } : { messages: returned, _pigContextUnchanged: unchanged };
          }
          if (request.event === "user_bash" && result !== undefined) {
            if (result === null) throw new Error('Invalid user_bash handler result: return undefined for local execution or exactly one valid { operations } or { result } object');
            const undefinedExitCode = result.result && Object.hasOwn(result.result, "exitCode") && result.result.exitCode === undefined;
            result = { ...result, _pigUserBashExitCodeUndefined: Boolean(undefinedExitCode) };
            // pig additive (D19): functions cannot cross the socket, so the reply names the operations object and the host calls it with user_bash_exec.
            if (typeof result === "object" && result.operations !== undefined && result.result === undefined && typeof result.operations?.exec === "function") {
              const handle = `bash-${++this.bashOperationsSeq}`;
              this.bashOperations.set(handle, result.operations);
              result = { operations: { handle } };
            }
          }
          const memberEdits = membersBefore ? eventMemberEdits(event, membersBefore) : undefined;
          await this.respond(id, memberEdits ? { _pigEventEdits: memberEdits, _pigEventResult: result } : result);
          return;
        }
        case "ui.view.intent": {
          const handler = this.viewIntentHandler;
          if (!handler) {
            await this.respond(id, { outcome: "refused", error: "no intent handler" });
            return;
          }
          const { mount, rev, nodeKey, intent, arg, ticket } = request.args ?? {};
          const answer = await handler({ mount, rev, nodeKey: nodeKey ?? "", intent, arg, ticket, signal: ctx[requestSignal] }, ctx);
          const outcomes = ["done", "refused", "failed"];
          const reply = answer && typeof answer === "object" && outcomes.includes(answer.outcome) ? answer : { outcome: "done", answer };
          await this.respond(id, reply.answer === undefined ? { outcome: reply.outcome, ...(reply.error ? { error: String(reply.error) } : {}) } : reply);
          return;
        }
        case "shortcut": {
          const shortcut = this.shortcuts.get(request.tool);
          if (!shortcut) throw new Error(`unknown shortcut: ${request.tool}`);
          await shortcut.handler?.(ctx);
          await this.respond(id, null);
          return;
        }
        case "render_message": {
          const handler = this.renderers.get(request.tool);
          if (!handler) throw new Error(`unknown renderer: ${request.tool}`);
          await this.respond(id, await this.renderTranscriptComponent(handler, request.args || {}, "message"));
          return;
        }
        case "markdown_transform": {
          // Pi applies each transformer synchronously while it renders
          // (markdown-transform.ts): a string result replaces the Markdown, and
          // anything else, a throw included, keeps it.
          const payload = request.args || {};
          let transformed = null;
          if (typeof this.markdownTransformer === "function") {
            try {
              const result = this.markdownTransformer(payload.markdown ?? "", payload.context ?? {});
              if (typeof result === "string") transformed = result;
            } catch {}
          }
          await this.respond(id, transformed);
          return;
        }
        case "render_entry": {
          const handler = this.entryRenderers.get(request.tool);
          if (!handler) throw new Error(`unknown entry renderer: ${request.tool}`);
          await this.respond(id, await this.renderTranscriptComponent(handler, request.args || {}, "entry"));
          return;
        }
        case "resolve_tool_renderers": {
          await this.respond(id, this.resolveToolRenderers(request.args || {}));
          return;
        }
        case "render_tool": {
          const payload = request.args || {};
          const tool = payload.renderers ? this.resolvedToolRenderers.get(payload.renderers) : this.tools.get(request.tool);
          const isResult = payload.phase === "result";
          const renderer = isResult ? tool?.renderResult : tool?.renderCall;
          if (typeof renderer !== "function") throw new Error(`tool ${request.tool} has no ${isResult ? "renderResult" : "renderCall"}`);
          let card = this.toolRenderCards.get(payload.card);
          if (!card) {
            card = { state: {}, call: undefined, result: undefined };
            this.toolRenderCards.set(payload.card, card);
          }
          const phase = isResult ? "result" : "call";
          let component = card[phase];
          if (payload.rerender || component === undefined) {
            const { keyText, keyHint } = piKeybindingHints();
            const context = {
              ...(payload.context || {}),
              args: payload.args,
              invalidate: () => this.notify("tool_render_invalidate", { card: payload.card }),
              lastComponent: component,
              state: card.state,
              keyText,
              keyHint,
            };
            try {
              component = isResult
                ? renderer({ content: payload.result?.content ?? [], details: payload.result?.details }, payload.options ?? {}, this.ui.theme, context)
                : renderer(payload.args, this.ui.theme, context);
            } catch (err) {
              card[phase] = undefined;
              throw err;
            }
            card[phase] = component;
          }
          await this.respond(id, this.withSurfaceTheme(component, () => {
            const lines = component?.render?.(payload.width);
            return this.rendererResult(component, Array.isArray(lines) ? lines : [], payload.width);
          }));
          return;
        }
        case "autocomplete.suggest": {
          await this.respond(id, await this.autocomplete.suggest(request.args, ctx[requestSignal], id));
          return;
        }
        case "terminal_input": {
          this.state.editorText = request.args.editorText;
          this.state.toolsExpanded = request.args.toolsExpanded;
          // Upstream's TerminalInputHandler is synchronous and the host waits
          // on this reply, so the handlers run inline in registration order.
          // A handler's data replaces the chunk for the handlers after it; a
          // throw is reported on stderr, which the host captures in the
          // extension log, and degrades to no verdict rather than capturing
          // the keystroke.
          const original = request.args?.data ?? "";
          let current = original;
          let consume = false;
          for (const handler of [...this.terminalInputHandlers]) {
            let result;
            try {
              result = handler(current);
            } catch (error) {
              try { diagnose(`pig: terminal input handler failed: ${error?.stack || String(error)}\n`); } catch {}
              continue;
            }
            if (result?.consume) {
              consume = true;
              break;
            }
            if (result?.data !== undefined) current = String(result.data);
          }
          await this.respond(id, consume || current === original ? { consume } : { consume, data: current });
          return;
        }
        case "oauth_login":
        case "oauth_refresh":
        case "oauth_get_api_key":
        case "oauth_modify_models":
          await this.dispatchOAuth(id, request, ctx[requestSignal]);
          return;
        default:
          throw new Error(`unknown request method: ${request.method}`);
      }
    } catch (err) {
      await this.respond(id, null, err instanceof Error ? err : new Error(String(err)));
    }
  }

  // pig additive (D19): normal completion retires async-local request ownership before its response; cancellation never promotes that owner.
  async respond(id, result = null, error = null) {
    const owner = this.requestContext.getStore();
    if (owner?.id === id) {
      owner.cancelled ||= !owner.settled && cancelsHostCalls(owner.controller);
      owner.settled = true;
      // A request nested in a synchronous wait answers at once: its fire-and-forget calls went out before the answer, and their
      // results cannot settle until the wait it is nested in ends.
      if (owner.pendingHostCalls.size > 0 && !owner.nested) await Promise.all([...owner.pendingHostCalls]);
      owner.responded = true;
    }
    this.conn.respond(id, result, error);
  }

  // The host request whose handler is running the current code. Code the
  // handler left scheduled when it returned (a timer, a promise it did not
  // await) still carries the request's async context, but it is no longer part
  // of that request. As in Pi, where nothing ties a call to the event that
  // scheduled it, the command's return cancels none of its host calls, and
  // calls made later are the extension's own: pi-powerline-footer opens its welcome overlay from a
  // timer its session_start handler starts.
  activeRequest() {
    const request = this.requestContext.getStore();
    return request && !request.settled ? request : undefined;
  }

  normalizeToolResult(result) {
    if (result == null) return {};
    if (typeof result === "string") return { content: result };
    if (typeof result !== "object") return { content: String(result) };
    // Pi hands the tool's own object on, so the events and the JSON stream write its members in the order the tool wrote them (agent-loop.ts:778-786, 912-919): the wire object lists the members the tool set first, in its order, then the rest.
    const members = {
      content: () => toolContent(result.content ?? result),
      details: () => result.details,
      is_error: () => Boolean(result.isError ?? result.is_error),
      structured_content: () => result.structuredContent,
      terminate: () => (typeof result.terminate === "boolean" ? result.terminate : undefined),
      usage: () => result.usage,
    };
    const wireNames = { isError: "is_error", structuredContent: "structured_content" };
    // isError is sent only when the tool wrote it: a false one the tool did not write would be a member of the object that Pi's has not.
    const own = Object.keys(result).map((name) => wireNames[name] ?? name);
    const wire = {};
    for (const key of [...own, ...Object.keys(members).filter((name) => name !== "is_error")]) {
      if (Object.hasOwn(members, key) && !Object.hasOwn(wire, key)) wire[key] = members[key]();
    }
    return wire;
  }

  startModelStream(model, context, options = {}, simple = false, apiRequest = false) {
    const streamId = `model-stream-${this.nextModelStreamId++}`;
    const stream = new ModelEventStream();
    this.modelStreams.set(streamId, stream);
    // An AbortSignal (upstream options.signal) cannot cross the process
    // boundary: its abort cancels the host request instead, and the provider
    // ends the stream as upstream does for an aborted request.
    const { signal, onPayload, onResponse, transformHeaders, fetch, ...requestOptions } = options ?? {};
    const fetchCallbacks = typeof fetch === "function" ? modelFetchCallbacks(fetch, signal) : {};
    const callbacks = { model, onPayload, onResponse, transformHeaders, ...fetchCallbacks };
    this.modelStreamCallbacks.set(streamId, callbacks);
    let onAbort;
    if (signal && typeof signal.addEventListener === "function") {
      onAbort = () => { callbacks.cancellation = this.call("cancelModelStream", { streamId }).catch(() => {}); };
      signal.addEventListener("abort", onAbort, { once: true });
    }
    // The receive loop applies preceding stream notifications before this call settles. Cleanup runs outside the host-call continuation and reports a missing terminal event rather than fabricating a successful stream.
    const settle = async (error) => {
      if (!stream.terminal && this.conn?.queue.length > 0) {
        setImmediate(() => { void settle(error); });
        return;
      }
      try { await fetchCallbacks.disposeFetch?.(); }
      catch (cleanupError) { error ??= cleanupError; }
      if (!stream.terminal) stream.fail(error ?? new Error("model stream ended without a terminal event"), model);
      this.modelStreams.delete(streamId);
      this.modelStreamCallbacks.delete(streamId);
      if (onAbort) signal.removeEventListener("abort", onAbort);
    };
    void this.call("modelStream", { streamId, model, simple, apiRequest, fetch: typeof fetch === "function", onPayload: typeof onPayload === "function", onResponse: typeof onResponse === "function", transformHeaders: typeof transformHeaders === "function", request: { ...context, ...requestOptions } }).then(
      () => setImmediate(() => settle()),
      (error) => setImmediate(() => settle(error)),
    );
    if (signal?.aborted) onAbort?.();
    return stream;
  }

  // Only these synchronous operations may wait while the IO worker continues servicing the connection.
  callSync(method, args = {}) {
    const facetMethod = method === "facet.host.sync" && hasFacetBridge(this);
    const providerMethod = method === "provider.object" && ["getModels", "filterModels", "update"].includes(args.method);
    // notify and LoginOptions.getDeviceId are synchronous in Pi (auth/types.ts:160, 208).
    const providerCallback = method === "provider.callback" && (args.method === "notify" || args.method === "getDeviceId");
    const themeMethod = ["ui.getTheme", "ui.setTheme", "ui.theme", "ui.addAutocompleteProvider", "ui.autocomplete.invoke", "ui.autocomplete.current"].includes(method);
    if (!facetMethod && !themeMethod && !["registerTool", "registerDeclaration", "registerMcpServer", "unregisterMcpServer", "registerVirtualModel", "unregisterVirtualModel", "mcpServers.check", "getMcpServers", "getCallableTools", "getAllTools", "getActiveTools", "getCommands", "hasPendingMessages", "getContextUsage", "getSystemPrompt", "getSystemPromptOptions", "isIdle", "tool.reachesTools", "setLabel", "setSessionName", "sendMessage", "xref.hello", "xref.op", "provider.config", "events.on", "events.off", "events.emit", "events.settle", "ui.custom.control", "ui.custom.showOverlay", "ui.custom.hideOverlay", "ui.custom.setFocus"].includes(method) && method !== "provider.retain" && method !== "provider.release" && !providerMethod && !providerCallback) {
      throw new Error(`Host method ${method} is not a synchronous bridge operation`);
    }
    if (!this.conn) throw new Error("runtime not connected");
    const parent = this.activeRequest()?.id ?? "";
    if (parent) this.conn.requestState(parent, "blocked", "host_call");
    try { return this.conn.callSync(method, args, parent); }
    finally { if (parent) this.conn.requestState(parent, "progress"); }
  }

  // A detached call is not tied to the request that made it: the host does not cancel it with that request. The request still reports it as blocked while it waits.
  async call(method, args = {}, { detached = false, parent = undefined } = {}) {
    // A callback the Host declared for one request is owned by that request's record, not
    // by whatever request (if any) is ambient where the extension invokes it.
    const ambient = this.requestContext.getStore();
    const owner = parent ? this.requestRecords.get(parent) : ambient;
    // While the factory runs the runtime holds only its early connection, opened by its first host call; Pi's factory can already await pi.exec().
    if (!owner && !this.connection()) this.ensureConnectionSync();
    const current = this.connection();
    const connection = owner?.connection ?? ambient?.connection ?? current;
    if (!connection || connection.closed || connection !== current) throw new Error("extension connection closed or replaced");
    if (!detached && (owner?.cancelled || (!owner?.settled && cancelsHostCalls(owner?.controller)))) {
      throw hostCancelled("host call cancelled with its parent request");
    }
    // A callback the Host declared for one request belongs to that request even when
    // the extension invokes it while handling another one, so the caller can bind it.
    const reportedRequestId = parent ?? (owner && !owner.settled ? owner.id : "");
    const parentRequestId = detached ? "" : reportedRequestId;
    if (reportedRequestId && !USER_BLOCKING_CALLS.has(method)) {
      connection.requestState(reportedRequestId, "blocked", "host_call");
    }
    try {
      return await connection.call(method, args, parentRequestId);
    } finally {
      if (reportedRequestId && !owner?.responded && !connection.closed) connection.requestState(reportedRequestId, "progress");
    }
  }

  // A dialog whose options carry a signal (rpc-mode.ts createDialogPromise, which a pre-aborted signal never reaches because the dialogs return the default first): an abort
  // settles the dialog with the default at once, and the host dismisses it. The signal does not cross the process boundary, so the call names the dialog by id.
  async dialogCall(method, args) {
    const { signal, ...opts } = args.opts ?? {};
    if (!signal) return this.call(method, args);
    const dialogId = `d${this.nextDialogId++}`;
    const outcome = this.call(method, { ...args, opts, dialogId });
    let onAbort;
    const aborted = new Promise(resolve => {
      onAbort = () => {
        this.conn?.call("ui.cancelDialog", { dialogId }, "").catch(() => {});
        resolve(undefined);
      };
      signal.addEventListener("abort", onAbort, { once: true });
    });
    try { return await Promise.race([outcome, aborted]); }
    finally { signal.removeEventListener("abort", onAbort); }
  }

  // A withSession callback (types.ts:410-430) cannot cross the process boundary: the call names it by handle, and the host runs it with a with_session request before the call settles. A callback that throws rejects the call with its own error, as Pi's awaited callback does.
  async callReplacement(method, args, withSession) {
    if (typeof withSession !== "function") return this.call(method, args);
    const handle = `${this.name}:${++this.nextWithSessionHandle}`;
    const entry = { callback: withSession, failed: false, error: undefined };
    this.withSessionCallbacks.set(handle, entry);
    try {
      return await this.call(method, { ...args, withSession: handle });
    } catch (error) {
      throw entry.failed ? entry.error : error;
    } finally {
      this.withSessionCallbacks.delete(handle);
    }
  }

  // callNewSession is newSession with Pi's setup option (types.ts:411): the callback cannot cross the process boundary, so the call names it by handle and the host runs it with a setup request after the replacement Session is bound and before withSession. A callback that throws rejects the call with its own error.
  async callNewSession(args, setup, withSession) {
    if (typeof setup !== "function") return this.callReplacement("newSession", args, withSession);
    const handle = `${this.name}:setup:${++this.nextSetupHandle}`;
    const entry = { callback: setup, failed: false, error: undefined };
    this.setupCallbacks.set(handle, entry);
    try {
      return await this.callReplacement("newSession", { ...args, setup: handle }, withSession);
    } catch (error) {
      throw entry.failed ? entry.error : error;
    } finally {
      this.setupCallbacks.delete(handle);
    }
  }

  // createReplacedSessionContext is Pi's createReplacedSessionContext (agent-session.ts:4325-4333) for the with_session request requestId: a command context of the replacement Session, read from the ready payload the host sent for it, with awaited sendMessage and sendUserMessage. Its host calls belong to the request, so the host applies them to the replacement Session.
  createReplacedSessionContext(ready, requestId) {
    const runtime = Object.create(this);
    runtime.extensionRuntime = { assertActive() {} };
    runtime.ready = { ...this.ready, cwd: ready.cwd || this.ready.cwd, mode: ready.mode || this.ready.mode };
    const snapshot = ready.state ?? {};
    const session = snapshot.session ?? {};
    runtime.state = {
      ...this.state,
      commands: [...(snapshot.commands ?? [])],
      thinkingLevel: typeof snapshot.thinkingLevel === "string" ? snapshot.thinkingLevel : this.state.thinkingLevel,
      scopedModels: Array.isArray(snapshot.scopedModels) ? snapshot.scopedModels : [],
      model: normalizeModel(snapshot.model),
      isIdle: snapshot.isIdle !== false,
      projectTrusted: snapshot.projectTrusted === true,
      hasPendingMessages: snapshot.hasPendingMessages === true,
      systemPrompt: typeof snapshot.systemPrompt === "string" ? snapshot.systemPrompt : "",
      systemPromptOptions: snapshot.systemPromptOptions ?? this.state.systemPromptOptions,
      flags: { ...(snapshot.flags ?? {}) },
      hasUI: snapshot.hasUI === true,
      session: { sessionId: session.sessionId, sessionName: session.sessionName, sessionFile: session.sessionFile, leafId: session.leafId, info: session.info, entries: [] },
    };
    const context = new RuntimeContext(runtime);
    addCommandContextMembers(context, context);
    // The host drops without an answer a call whose parent request has ended, so a synchronous read that named the settled with_session request would block this process for good. Once the callback settles, a read of a context the extension kept goes out like any other call of the code that runs it.
    const owner = this.requestContext.getStore();
    const parent = () => (owner?.id === requestId && !owner.settled ? requestId : this.activeRequest()?.id ?? "");
    runtime.contextValues.sessionManager = new ReplacedSessionManager(this, parent);
    // The replacement Session's live values come from its host; this runtime replicates only the Session that requested the replacement.
    const read = (method) => this.conn.callSync(method, {}, parent());
    context.isIdle = () => read("isIdle")?.idle === true;
    context.isProjectTrusted = () => read("isProjectTrusted")?.trusted === true;
    context.hasPendingMessages = () => read("hasPendingMessages")?.pending === true;
    context.getContextUsage = () => read("getContextUsage") ?? undefined;
    context.getSystemPrompt = () => read("getSystemPrompt")?.prompt ?? "";
    context.getSystemPromptOptions = () => read("getSystemPromptOptions") ?? {};
    Object.defineProperty(runtime.contextValues, "model", {
      enumerable: true,
      get: () => {
        const info = read("getModelInfo");
        return info && info.id ? normalizeModel(info) : undefined;
      },
    });
    Object.defineProperty(runtime.state, "thinkingLevel", { enumerable: true, get: () => read("getThinkingLevel")?.level ?? "" });
    Object.defineProperty(runtime.state, "scopedModels", { enumerable: true, get: () => read("getScopedModels") ?? [] });
    context.sendMessage = (message, options) => runtime.call("sendMessage", { message, options: options ?? {} });
    context.sendUserMessage = (content, options) => runtime.call("sendUserMessage", { content, options: options ?? {} });
    return context;
  }

  blockForUser() {
    const requestId = this.activeRequest()?.id || "";
    if (requestId) this.conn.requestState(requestId, "blocked", "user");
  }

  // addTerminalInputHandler subscribes to raw terminal input, telling the host
  // to start forwarding only on the first handler and to stop on the last, so
  // an extension that never subscribes costs the input loop nothing.
  // applyThemePalette installs the host's palette and tells the onThemeChange subscribers when it differs from the one before (Pi calls a widget component's invalidate() on a theme change).
  applyThemePalette(palette) {
    const signature = JSON.stringify(palette);
    const changed = this.themeSignature !== undefined && this.themeSignature !== signature;
    this.ui.theme.setPalette(palette);
    this.themeSignature = signature;
    if (changed) this.fireChangeHandlers(this.themeChangeHandlers, this.ui.theme);
  }

  // setViewAbilities applies StatePayload.uiAbilities (D614) of a whole state: an absent value is no client and clears the replica. A value that
  // differs from the one the state before carried is delivered to the pi.onViewAbilities handlers; the first state is where the extension starts.
  setViewAbilities(value) {
    const abilities = value && typeof value === "object" ? value : null;
    const signature = abilities ? JSON.stringify(abilities) : "";
    const changed = this.viewAbilitiesKnown && this.viewAbilitiesSignature !== signature;
    this.viewAbilities = abilities;
    this.viewAbilitiesSignature = signature;
    this.viewAbilitiesKnown = true;
    if (changed) this.deliverViewAbilities(abilities);
  }

  // deliverViewAbilities queues one change for the handlers registered now: in registration order, each awaited, one change at a time in the
  // order the changes arrived. The message loop does not wait, so a handler's host calls are answered; a handler that throws or rejects is
  // reported in the extension's log and does not stop the others.
  deliverViewAbilities(abilities) {
    const handlers = [...this.viewAbilitiesHandlers];
    if (handlers.length === 0) return;
    this.viewAbilitiesDelivery = this.viewAbilitiesDelivery.then(async () => {
      for (const handler of handlers) {
        try {
          await handler(abilities ? structuredClone(abilities) : null, this.ctx);
        } catch (error) {
          diagnose(`extension: ${this.name}: onViewAbilities handler failed: ${error?.stack ?? error}\n`);
        }
      }
    });
  }

  // fireChangeHandlers calls the handlers subscribed now, in order; a throw or a rejection of one does not stop the others.
  fireChangeHandlers(handlers, value) {
    for (const handler of [...handlers]) {
      try {
        const result = handler(value);
        if (result && typeof result.then === "function") result.then(undefined, () => {});
      } catch {}
    }
  }

  addChangeHandler(handlers, handler) {
    handlers.push(handler);
    let done = false;
    return () => {
      if (done) return;
      done = true;
      const i = handlers.indexOf(handler);
      if (i >= 0) handlers.splice(i, 1);
    };
  }

  // runLoadedHandlers runs the pi.onLoaded handlers in order, each to completion. Requests wait for them (startRequest), except a tool_prepare_loadout started nested in a synchronous wait (Connection.nestedRequest), which may run before them; the loop does not, so a handler's host calls are answered.
  async runLoadedHandlers() {
    const handlers = this.loadedHandlers;
    this.loadedHandlers = [];
    for (const handler of handlers) {
      try {
        await handler(this.ctx);
      } catch (error) {
        diagnose(`extension: ${this.name}: onLoaded handler failed: ${error?.stack ?? error}\n`);
      }
    }
  }

  addWidthChangeHandler(handler) {
    this.widthChangeHandlers.push(handler);
    let done = false;
    return () => {
      if (done) return;
      done = true;
      const i = this.widthChangeHandlers.indexOf(handler);
      if (i >= 0) this.widthChangeHandlers.splice(i, 1);
    };
  }

  addTerminalInputHandler(handler) {
    this.terminalInputHandlers.push(handler);
    if (this.terminalInputHandlers.length === 1) {
      this.fireAndForget("ui.onTerminalInput", {});
    }
    let done = false;
    return () => {
      if (done) return;
      done = true;
      const i = this.terminalInputHandlers.indexOf(handler);
      if (i >= 0) this.terminalInputHandlers.splice(i, 1);
      if (this.terminalInputHandlers.length === 0) {
        this.fireAndForget("ui.offTerminalInput", {});
      }
    };
  }

  // Message-shaped events carry upstream's flat role-discriminated union:
  //   {"type":"message_end","message":{"role":"assistant","content":[...]}}
  // Content is a block array, never a bare string. Exposed on the api object
  // so every SDK offers the same reading of the same payload.
  static messageRole(data) {
    const role = data?.message?.role;
    return typeof role === "string" ? role : "";
  }

  static messageText(data) {
    const content = data?.message?.content;
    if (typeof content === "string") return content;
    if (!Array.isArray(content)) return "";
    let out = "";
    for (const block of content) {
      if (block?.type === "text" && typeof block.text === "string") out += block.text;
    }
    return out;
  }

  // pig additive (D19): Pi emits agent_settled in the microtasks after agent_end unless a handler on that tail waits on a timer, I/O or another real wait, during which Pi reads stdin (agent-session.ts:1044-1058,1752-1777; rpc-mode.ts:808-810). The host holds stdin through the tail, so a tail handler reports request_state suspended when its window closes unresponded, and the host then serves stdin until the handler answers.
  armSettleTailWindow(id, ctx) {
    const owner = this.requestContext.getStore();
    if (owner?.id === id && ctx.mode === "rpc") armRequestWindow(owner);
  }

  // pig divergence (D86 cured): Pi's prompt() awaits its input and before_agent_start handlers inside its own continuation, so its RPC loop reads the next stdin line once such a handler awaits a timer, I/O or another real wait, and not while it only runs microtasks. The host holds stdin until the handler is reported suspended, and this runtime has no other report for these handlers, so it arms the handler's event-loop window as a command's is armed, before the handler runs: a handler still unanswered when the window closes (and with no short host call pending) sends the report; one that settles in its microtasks or in the check phase of the line's iteration sends none.
  armHandlerWaitWindow(id) {
    const owner = this.requestContext.getStore();
    if (owner?.id !== id || this.contextValues.mode !== "rpc") return;
    owner.reportsWait = true;
    armRequestWindow(owner, true);
  }

  // Host-backed synchronous effects belong to the handler's prefix, not its suspension. Flush them before releasing the caller that awaits invocation. A handler whose Promise has already settled never entered an awaited operation: its response releases the caller with the result, as Pi continues a settled await before its next input event.
  async acknowledgeInvocation(id, pending) {
    let settled = false;
    Promise.resolve(pending).then(() => { settled = true; }, () => { settled = true; });
    await Promise.resolve();
    const owner = this.requestContext.getStore();
    while (owner?.pendingHostCalls.size) await Promise.all([...owner.pendingHostCalls]);
    if (!settled && !awaitsWaitForIdle(this.conn, id)) this.conn.requestState(id, "blocked", "external_io");
  }

  // writeSync is a synchronous host write whose events may start nested in the wait (Connection.nestedEvent).
  writeSync(method, args) {
    const conn = this.conn;
    if (conn) conn.nestedWrites = (conn.nestedWrites ?? 0) + 1;
    try { return this.callSync(method, args); }
    finally { if (conn) conn.nestedWrites--; }
  }

  // adoptHostLeafEntry reads the entry a synchronous host write just appended and adds it to this process's log view, as appendCustomEntry adds its own. A leaf that does not match, for example because a run appended after the write, is left to the log synchronization.
  adoptHostLeafEntry(match) {
    const sessionManager = this.contextValues.sessionManager;
    if (!(sessionManager instanceof RuntimeSessionManager) || !this.conn) return undefined;
    let entry;
    try {
      entry = this.conn.callSync("sessionRead", { method: "getLeafEntry" }, this.activeRequest()?.id ?? "");
    } catch (err) {
      // The write already succeeded and the adoption is only a cache of it: a host that answers no leaf (reads not bound) leaves the entry to the log synchronization, while a cancellation is still the caller's.
      if (isHostCancellation(err)) throw err;
      return undefined;
    }
    if (!entry || typeof entry !== "object" || !match(entry) || sessionManager.getEntry(entry.id)) return undefined;
    this.pendingEntries.push(entry);
    return entry;
  }

  // onRejected runs when the host answers the call with an error, for a caller that showed the call's effect ahead of the answer.
  fireAndForget(method, args = {}, onRejected = undefined) {
    if (!this.conn) return;
    // The caller does not await, but the dispatcher owns the operation through
    // its parent request. The response cannot report completed while this call
    // is still blocked, and a host rejection remains visible on the existing
    // stderr path.
    const owner = this.activeRequest();
    const parentRequestId = owner?.id || "";
    // These synchronous RPC effects must reach the host before invocation acknowledgment.
    const synchronousRPC = this.contextValues.mode === "rpc";
    const conn = this.conn;
    // A closed connection throws on write; the call itself then rejects as a host cancellation would.
    if (parentRequestId && !synchronousRPC && !conn.closed) conn.requestState(parentRequestId, "blocked", "host_call");
    let operation;
    operation = conn.call(method, args, parentRequestId).catch((err) => {
      if (onRejected !== undefined && isHostRejection(err)) onRejected();
      // A host cancellation (the connection closed or the parent request was cancelled) and a call made after the close are not failures: Pi's calls are in-process and never fail at shutdown or with their caller, so they have nothing to report.
      if (isHostCancellation(err) || conn.closed) return;
      const reason = err && err.message ? err.message : String(err);
      try {
        diagnose(`pig: host call ${method} failed: ${reason}\n`);
      } catch {
        // A closed stderr during shutdown must not escalate into an unhandled
        // rejection in a path the caller never awaits.
      }
    }).finally(() => {
      if (parentRequestId && !conn.closed) conn.requestState(parentRequestId, "progress");
      owner?.pendingHostCalls.delete(operation);
    });
    owner?.pendingHostCalls.add(operation);
    return operation;
  }

  // reportToolPrefixOver tells the host that the tool_call request id awaits something, once the microtasks that follow the call to execute ran and left its Promise pending.
  reportToolPrefixOver(id, pending) {
    let settled = false;
    Promise.resolve(pending).then(() => { settled = true; }, () => { settled = true; });
    queueMicrotask(() => {
      if (settled || this.conn.closed) return;
      // Pi registers the edit and write calls behind this tool in the file mutation queue before the tool's next call: the host says when it has, and the tool's next fileMutation.enter waits for it.
      const request = this.requestRecords.get(id);
      if (request) request.windowSettled = new Promise((resolve) => { request.settleWindow = resolve; });
      this.conn.requestState(id, "blocked", "external_io");
    });
  }

  // reportHandlerYield tells the host, at the first microtask checkpoint after the send that carried token, that the code that sent a triggering message awaited or returned. The checkpoint comes once the code's synchronous run ends, as the loop's next turn does in Pi, where the run the message started can proceed (Host.syncRuns); the host sets its hold before it answers the send, and this process sends the report only after that answer.
  reportHandlerYield(token) {
    const conn = this.conn;
    if (!conn) return;
    queueMicrotask(() => { if (!conn.closed) conn.notify("handler_yielded", { token }); });
  }

  // reportCommandYield follows a send from an RPC command's handler. The host holds the run the send starts while the handler runs, as Pi's run starts only once the handler that sent it awaits or returns (agent-session.ts:2129, 2293 sendCustomMessage); a handler still unsettled at the next event-loop turn has awaited, so the command reports its suspension then.
  reportCommandYield() {
    const owner = this.activeRequest();
    const conn = this.conn;
    if (!owner?.command || this.contextValues.mode !== "rpc" || !conn) return;
    setImmediate(() => {
      if (owner.handlerSettled || owner.settled || conn.closed || awaitsWaitForIdle(conn, owner.id)) return;
      conn.requestState(owner.id, "blocked", "external_io");
    });
  }

  notify(method, args = {}) {
    // Node→Go fire-and-forget notification (no response expected).
    // Used for streaming surfaces like ui.custom.render and
    // ui.custom.close where each frame is independent.
    if (!this.conn) return;
    this.conn.notify(method, args);
  }

  // Pi's runtime.reportError (types.ts ExtensionRuntimeState.reportError, loader.ts): the runner binds it, and the host's runner is the one that shows the error, so this process sends the error as a report_error notification. The host ignores a notification that arrives before the register frame (an error while extensions load is lost, as Pi's) and the runtime drops the report once it is invalidated (a handler that fails after its session was replaced, runner.ts:411-414). The extension path is the connection's.
  reportError({ event, error, stack }, emitter) {
    try {
      this.extensionRuntime.assertActive();
    } catch {
      return;
    }
    const report = stack === undefined ? { event, error } : { event, error, stack };
    // pig additive (D19): Pi's reportError is synchronous, so a listener's error is reported before the emit that ran it returns and before the command around the emit is answered. The in-heap bus of a shared realm runs this runtime's listener inside another runtime's emit, and only that runtime's connection orders the report before its response, so the report rides it and names this extension (ReportErrorPayload.Extension). A closed emitter connection falls back to this runtime's own.
    if (emitter !== undefined && emitter !== this && emitter.conn && !emitter.conn.closed) {
      emitter.notify("report_error", { ...report, extension: this.name });
      return;
    }
    this.notify("report_error", report);
  }
}

// Pi's loader reports a module that exports no factory with this message as
// the whole load error (loader.ts loadExtension).
export function invalidFactory(entry) {
  const error = new Error(`Extension does not export a valid factory function: ${entry}`);
  error.pigLoaderError = true;
  return error;
}

// loadFailure is Pi's load error for a factory or import that threw:
// "Failed to load extension: <message>" (loader.ts loadExtension), with the
// thrown error's stack for diagnostics. phase is "factory" once the factory
// was called and "import" before, so the host retries on another runtime only
// a load that ran no extension code past module evaluation.
export function loadFailure(err, phase) {
  if (err?.pigLoaderError) return { error: err.message, stack: err.stack || "", phase };
  const message = err instanceof Error ? err.message : String(err);
  return { error: `Failed to load extension: ${message}`, stack: err instanceof Error ? err.stack || "" : "", phase };
}

// reportLoadFailure connects to the host, sends a load_failed notify in place
// of the register handshake, and closes. It always settles: destroy() tears
// the connection down after the frame is written whether or not the host has
// accepted the connection yet (an end() would wait for the host to close its
// side, and the host may still be working through earlier members).
export function reportLoadFailure(sockPath, failure) {
  return new Promise((resolve) => {
    if (!sockPath) {
      resolve();
      return;
    }
    const data = Buffer.from(JSON.stringify({ type: "notify", notify: { method: "load_failed", args: failure } }));
    const header = Buffer.alloc(4);
    header.writeUInt32BE(data.length, 0);
    const socket = net.createConnection(sockPath, () => {
      socket.write(Buffer.concat([header, data]), () => socket.destroy());
    });
    socket.on("error", () => resolve());
    socket.on("close", () => resolve());
  });
}

// pig additive (D232): the per-group state the shared-process tests read.
export { addCommandContextMembers, busFor, drainFor, xrefRealm, liveRuntimes, groupBuses, groupDrains, releaseGroup, siblingToolPending };
