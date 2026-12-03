# AGENTS.md

Operating rules for AI agents maintaining `pig`, the Go port of upstream `pi`. This file is context, not human marketing. Keep it small, current, and enforceable.

## Mission

`pig` must match upstream `pi` observable behavior unless `docs/parity/DIVERGENCES.md` records a numbered, scrutinized exception. Treat the port as a compiler from upstream TypeScript behavior to Go behavior: `docs/parity/PORT_MAP.md` defines the file map, parity scenarios define behavior, `test/parity/generated/coverage.md` reports proof, and gates keep the claims honest.

Source of truth:
- `.upstream/current/` is the upstream mirror.
- `.upstream/pin` is the one upstream pin: a Pi release tag, or a pinned pi-mono commit (`ref`, `commit`, `package_version`, display `version` such as `1.1.0+42a3497d`). `internal/coding/pigversion/pigversion.go` is generated from it (re-exported by `coding/upstream.go` as `coding.UpstreamVersion`, `coding.UpstreamPackageVersion`, `coding.UpstreamCommit`). `PI_UPSTREAM_REF=<tag|commit>` overrides the pin for one run, and `make pin-bump PI_UPSTREAM_REF=<tag|commit>` moves it and regenerates what derives from it (`docs/parity/upstream-pin.md`).
- `docs/parity/PORT_MAP.md` maps upstream files to Go files, deferred entries, or designed-out entries.
- `test/parity/scenarios/<family>/*.toml` define observed behavior.
- `test/parity/interfaces/upstream-v<version>.json` is the compiler-derived public
  package interface denominator; observable adapter inventories such as
  `cli-v<version>.json` extend it for non-package user contracts;
  `mapping-v<version>.json` records each Pig disposition and closure evidence. Generated inventory drift and strict mapping
  are Foundation gates. PORT_MAP remains the file navigation roll-up until
  Foundation I finishes generating its statuses from these ledgers.
- `test/parity/upstream-sync/v<version>.toml` accounts for every changed tracked source file in a version leap.
- `test/parity/ledgers/async-contracts.toml` accounts for Promise/async semantics across the complete pinned upstream source tree.
- `test/parity/generated/coverage.md` and the generated block below report verification.
- `docs/parity/DIVERGENCES.md` records intentional differences.

No prose status claim overrides those files.

If you change exported Go API, CLI flags, settings, parity scenarios, or docs mirrors, run `make generate` and commit the result. CI's drift gates compare these files. Never hand-edit generated files; regenerate.

When landing a new port, record its full upstream source path in a production
`// Ports packages/.../file.ts` comment and update PORT_MAP in the same change.
The drift gate rejects explicit port claims left not-started, deferred, or n/a.
Use partial until behavioral closure is reviewed; source existence is not proof.

## Product-extension boundary

Stock PiG contains upstream-parity behavior and the inert, product-neutral mechanisms needed to discover, validate, select, build, verify, load, isolate, and run Packages, Resources, extensions, Piglets, and Piglet Binaries. A Piglet selects and activates product behavior. PiG Standard owns branded presentation, opinionated defaults, selected extensions, onboarding, games, and other optional product workflows.

Classify every proposed additive capability before implementation:

1. `required substrate` remains in Stock PiG.
2. `inert capability` remains in Stock PiG only when an extension or Piglet must select it.
3. Composition, presentation, policy, and branded behavior belong in PiG Standard or another explicit Piglet or Package.
4. Caller-free or unneeded behavior is deleted.
5. Behavior that overlaps Pi but differs observably is fixed or recorded in `docs/parity/DIVERGENCES.md` after explicit approval.

Use `product-neutral diagnostics` for generic reports that describe Stock mechanisms. Use `explicit unsafe opt-in` only for a capability that stays off by default, is visible at configuration boundaries, and must not be selected by PiG Standard.

A Piglet cannot supply the parser, resolver, verifier, SDK bridge, isolation boundary, or build machinery needed to load itself. Do not move those bootstrap mechanisms into PiG Standard. Do not activate Standard behavior in Stock PiG. Do not put product UI, Piglet-specific recommendations, workflow-specific logic, or linked extension products under `internal/` or `cmd/` except for the minimum generic host capability.

Additive records use `docs/additive-features.md`. Observable Stock PiG differences use `docs/parity/DIVERGENCES.md`. Place one short typed source marker at each production decision point. Tests do not satisfy the source-marker requirement.

Change the version only with `make set-version VERSION=x.y.z`.

PiG does not run on iPhone or iPad. iOS does not let a terminal app run a downloaded binary. On those devices, `install.sh` and the npm launcher tell the user to run PiG on a computer and connect with ssh. Do not add an iOS build target without a new owner decision.

## Pig-owned format and update policy

Pig-owned source, manifest, record, graph/plan, builder, Marketplace,
publication, and subprocess formats have one strict current unversioned shape
while Pig and its clients upgrade atomically. Release/content identity, exact
upstream-owned schema versions, and external-standard versions remain. Do not
add a Pig-owned format discriminator, negotiation, compatibility reader,
migration, redirect, or dual write unless exact upstream regularly versions the
equivalent schema or the user explicitly approves independently deployed
compatibility.

Self-update preserves Pi's command routing but uses one proven native ownership
tier per operation. Standalone download, package-manager, immutable
Piglet Binary, OCI/Image, and unsupported/read-only paths must
not substitute for one another after work starts. Downloads require complete
checksum and overflow-safe size verification; startup checks remain bounded and
best-effort, while explicit update failures remain actionable.

## Extension API porting rules

The pig extension system is a **port** of the upstream pi extension API,
not a replacement for it. Two downstream-only constructs exist so we can
stay subprocess-only without giving up the pi extension API:

- **Multi-language SDK bridges** (`extensions/sdk`, `extensions/sdk-rs`,
  `extensions/sdk-py`): see `docs/additive-features.md` D19 and
  `docs/extension-api-parity.md` “Parity boundary”. All three SDKs target the
  **same current wire contract** in
  `coding/extension/host/subprocess/protocol.go` and the same
  registration/host-call/tool-result shapes. The wire has no independent
  version or compatibility negotiation. The conformance suite in
  `test/extension-conformance/` is the
  authority: a new SDK feature is only “done” when it matches the
  in-process Go reference there.

  Every SDK exposes the same extension API. Separate the three axes:

  - **Interface**: the set of capabilities and their parameters and return
    meaning. Identical across SDKs, modulo the naming convention.
  - **Behavior**: what a call returns for a given host state, including
    error and edge cases. Identical across SDKs.
  - **Implementation**: how an SDK produces that answer: host call versus
    replicated state, sync versus async internals, threading, allocation,
    borrowing, error representation. Free to differ per language.

  Implementation variance is expected and needs no record. Interface or
  behavior variance is drift. Returning a constant where another SDK
  returns host data is a behavior divergence even though the interface
  matches, and it is worse than a missing method: a missing method fails
  loudly at the call site, while a plausible constant is silently believed.
  A stub is therefore not an acceptable resting state, and "the host call
  is async but this API is sync" is a reason to replicate the value into
  state, not a reason to fabricate one.

  An extension is portable between SDKs by rewriting it, not by
  rearchitecting it or dropping a feature. A capability landing in one SDK
  is unfinished until it lands in all of them with a conformance row that
  fails when any one is broken. Bind that row to a value distinguishable
  from each SDK's fallback, or an SDK that never makes the call passes by
  defaulting.
- **Packed runtime cells** (`coding/extension/host/subprocess/cell_plan.go`,
  `coding/extension/host/runtimecell/`): see `docs/additive-features.md` D20. These
  are a host-side optimization. Each contained extension keeps its own
  socket and its own `register` handshake. Packed mode must
  be observationally identical to isolated mode from the extension’s
  point of view; if a difference appears, fix the host or add a numbered
  divergence: do not change the SDK API to paper over it.

Do not, without an explicit approved spec:
- add a WASM or embedded-JS extension runtime,
- add a dynamic Go plugin / `plugin.Open` extension loader,
- add a linked/in-process production extension runtime, except the compiled-in extension factory form of `docs/specs/extension-factory-trust.md`: an `extension.ExtensionFactory` that the source of the binary's own `main` package passes to the loader by value (Stock PiG's built-in rows, or an embedding program's own factories). A Piglet member, including a D31 fused extension, never uses it. Settings and `-e builtin:<name>` may select or disable a registered built-in by name, as Pi does; no user, project, Package, file, settings entry, Piglet, or wire peer can supply or add factory code,
- introduce multi-register (`RegisterPayload.Extensions`,
  `RequestPayload.TargetExtension`): packed cells deliberately stay on
  one socket and one registration per extension,
- diverge SDK semantics from the in-process Go reference without first
  numbering the divergence and citing a failing conformance test.

When adding a host-side feature, first read `docs/extension-authoring.md`.
The implementation order is: upstream pi behavior → protocol shape in
`protocol.go` → host wiring in `coding/extension/host/subprocess/` → SDK
ergonomics in each `extensions/sdk*/` → conformance test row → parity
matrix row in `docs/extension-api-parity.md` → numbered divergence if
needed.

`extensions/sdk-ts` is a declaration-only adapter. It re-exports the exact
pinned Pi extension declarations and augments them with PiG-only types. The
Node subprocess runtime remains the implementation, so do not duplicate Pi's
TypeScript runtime in this package. Keep its Pi dependency equal to
`coding.UpstreamVersion` and verify it with `make test-sdk-ts`.

Extension authoring has two source forms. A conventional factory uses the one
standard symbol for its language; an exact standalone is always isolated. Pig
derives wire, SDK, runner, placement, and registration details. Runtime
registration owns identity and capabilities. Do not add an authored extension
manifest or another global extension configuration plane. Isolated, packed, and
fused realizations of one factory must pass the same conformance behavior.

## TypeScript-to-Go semantic translation

Read `docs/typescript-to-go-porting.md` before translating a new behavior
family or changing a parity-facing Go representation. Port observed semantics,
not TypeScript syntax: account explicitly for omitted/undefined/null state,
closed unions, insertion order, UTF-16/code-point/terminal-cell units, numeric
conversion, exceptions, callback ownership, Node path/URL/regex/JSON behavior,
and every state or wire effect that callers observe. A TypeScript `interface`
does not imply a Go interface; use a struct for data and a small consumer-owned
Go interface only for a real behavioral contract. Constructors normally return
concrete types. "Port semantics, not syntax" governs behavior, not naming: it is
not license to rename. Mirror upstream identifiers and structure 1:1 (camelCase →
exported PascalCase, same literal union values, same field names), and diverge
only where a Go language mechanic forces it (no `Symbol.for`, no field-bearing
interfaces, discriminated union → sealed interface), recording each forced case.
A needless rename is drift that inflates the next upstream sync and obscures
correspondence. Do not change a public extension or TUI contract for presumed
speed: profile the representative path and prove allocations/inlining and
byte-faithful behavior before and after.

## Faithful, general implementations

Port Pi's design, not one case's output. Use Pi's shared data (model catalog, `defaultModelPerProvider`, auth metadata) and one shared function where Pi has one. Never hard-code a provider or model in shared code; cite the Pi line when Pi itself special-cases one. Test shared paths with several provider shapes, never only Copilot or `test-faux`, and fix a special case's siblings together.

Do not trust a tool only because a binary with its name is on `PATH`. On Debian, `/usr/bin/fd` can be FDclone, a file manager that takes the terminal. Before PiG uses a system `fd` or `rg`, it confirms the identity from the `--version` output, and it runs the check and the search without a controlling terminal. When you add a new external tool, apply the same rule: check its identity, detach it from the terminal, and fall back to the managed download.

## TypeScript async/Promise parity

Treat every upstream `async`, `Promise`, `.then`, `Promise.all`, `Promise.race`, and intentionally unawaited call as control-flow behavior, not syntax to erase. Before porting it, record whether the caller waits, what ordering is guaranteed, how cancellation and errors propagate, whether work is concurrent, and which executor/event loop owns callbacks. Then preserve that contract in Go:

- an awaited Promise normally maps to a blocking Go call that returns its value/error; do not add `go func()` merely because TypeScript says `async`;
- `Promise.all`/`allSettled` maps to owned, joined concurrency with deterministic result/error handling, not detached goroutines;
- an intentionally unawaited Promise maps only to an owned background task with cancellation, error reporting, and shutdown draining; naked fire-and-forget goroutines are not equivalent;
- Promise rejection maps to a surfaced Go error on the same operation unless upstream explicitly handles it;
- `AbortSignal` and request/session lifetime map to `context.Context` or an equivalent cancellation channel;
- async TUI/event handlers perform slow work off the UI loop and marshal UI mutation back through the loop's approved run-on-main path.

Probe upstream call sites, not only the declared return type: an `async` function with no `await` may still create a microtask boundary, while a Promise-returning callback may be awaited by its host. Regression evidence must prove completion ordering, cancellation, and error propagation; output-only happy-path tests do not prove async parity. When adding or changing an extension API, record the async contract in `docs/extension-api-parity.md` and exercise isolated and packed subprocess modes where applicable.

## Reward function

Highest-value work, in order:
1. Find a pig-vs-pi behavior difference and fix it at the source, or number it in `docs/parity/DIVERGENCES.md`.
2. Tighten an existing scenario comparator: `wait_contains` → `output_normalized_equal` → `output_equal` → `escaped_output_equal`, or increase `runs` where flake risk matters.
3. Promote silent drift to a numbered divergence with call-site markers, remove condition, and parity coverage or explicit allowance.
4. Add honest file coverage where the asserted output actually exercises the claimed `covers` paths.

Low-value or misleading work: green check counts, scenario counts, `covers` entries not exercised by the assertion, normalized output hiding a real rendering difference, `runs = 1` for non-trivial behavior, renderer band-aids when the bug is upstream-source logic, and stopping because `make check` is green.

## Loop smells

Stop and report instead of claiming success when:
- Everything passed on the first try.
- A scenario passed before and after the supposed fix.
- The loop produced zero bugs, zero comparator tightenings, and zero numbered divergences.
- A scenario claims coverage but asserts only banner, prompt, or ready text.
- ANSI or whitespace was normalized to hide a real difference.
- `family-gaps` is green only because one broad scenario claims many files.
- A comment explains a rendering difference but no divergence number exists.

Investigation is the work. Green is necessary, not sufficient.

## Loop self-report

Before `signal_loop_success`, include this block in the final assistant message and fill it honestly:

```md
### Loop self-report

Family: <name>

Bugs found and fixed at the source (count: N):
  - <cause> → <fix> @ <file:line>

Comparators tightened (count: N):
  - <scenario>: <before> → <after>

Divergences numbered in docs/parity/DIVERGENCES.md (count: N):
  - D<N> <one-line>

Lint suppressions added or changed (count: N):
  - <rule> @ <file/config>: <why source fix would be less faithful/correct>

New file coverage (count: N PORT_MAP entries newly ✅):
  - <upstream path>

Band-aids consciously chosen (count: N, should be 0):
  - <site>: <symptom>: <why root fix deferred>: <follow-up>

Scope expansion (count: N files outside nominal family):
  - <file>: <reason>: <call sites audited>

Cross-family scenarios re-probed/tightened (count: N):
  - <family>/<scenario>: <what changed and why>

Smells investigated (count: N):
  - <smell> → <finding>

Smells deferred to user (count: N, should be 0 unless blocked):
  - <smell>: <blocker>
```

A report with all zero counts is a failed loop unless the user explicitly accepts that outcome.

## Coverage

The block below is generated by `make coverage
make foundation-check
make interface-inventory
make interface-inventory-test
make interface-inventory-drift
make interface-go-drift
make interface-recommendations-drift
make interface-recommendations
make interface-mapping-quality
make interface-mapping-strict
make upstream-delta
make async-contracts` or `make verify` from `docs/parity/PORT_MAP.md` and `test/parity/scenarios/**/*.toml`. Do not hand-edit between the markers. Fix `test/parity/cmd/coverage/main.go` if the math is wrong.

<!-- BEGIN COVERAGE -->
<!--
  Machine-generated by `make coverage`. Do not hand-edit.
  This block is the ONLY status claim AGENTS.md makes about the
  port. Everything else is invariant rule, not progress narrative.
-->

**Porting:** 1117 / 1120 intended-portable entries ✅ (99.7%); **Verification:** 826 behavioral (73.9%), 291 untested.
Raw PORT_MAP rows: 1247. Breakdown: 127 n/a (designed out) · 3 🟡 partial. See docs/parity/DIVERGENCES.md for the documented exceptions.

| package | src files | n/a | intended | ✅ | 🟡 | ⬜ | ported | behavioral |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| `agent` | 6 | 1 | 5 | 5 | 0 | 0 | 100.0% | 100.0% |
| `ai` | 283 | 27 | 256 | 256 | 0 | 0 | 100.0% | 94.1% |
| `chord` | 398 | 45 | 353 | 353 | 0 | 0 | 100.0% | 48.4% |
| `codemode` | 17 | 4 | 13 | 13 | 0 | 0 | 100.0% | 100.0% |
| `coding-agent` | 268 | 27 | 241 | 240 | 1 | 0 | 99.6% | 94.2% |
| `durable` | 113 | 12 | 101 | 101 | 0 | 0 | 100.0% | 77.2% |
| `env` | 25 | 3 | 22 | 20 | 2 | 0 | 90.9% | 95.0% |
| `evals` | 6 | 0 | 6 | 6 | 0 | 0 | 100.0% | 100.0% |
| `mcp` | 33 | 3 | 30 | 30 | 0 | 0 | 100.0% | 50.0% |
| `schema` | 43 | 3 | 40 | 40 | 0 | 0 | 100.0% | 0.0% |
| `telemetry` | 8 | 1 | 7 | 7 | 0 | 0 | 100.0% | 100.0% |
| `tui` | 47 | 1 | 46 | 46 | 0 | 0 | 100.0% | 97.8% |

- **Four core packages (agent, ai, coding-agent, tui):** 547 / 548 intended-portable files ✅ (99.8%) from 604 rows; 517 behavioral (94.5%), 0 weak-only, 30 untested.
- **Shipped surface (agent, ai, codemode, coding-agent, mcp, schema, telemetry, tui; coding-agent without ):** 637 / 638 intended-portable files ✅ (99.8%) from 705 rows; 552 behavioral (86.7%), 0 weak-only, 85 untested.
- **Whole monorepo (12 packages):** 1117 / 1120 intended-portable files ✅ (99.7%) from 1247 rows; 826 behavioral (73.9%), 0 weak-only, 291 untested.
- **Interface closure:** 15704 of 15915 semantic interface IDs closed (580 designed-out, 211 pending, 15124 ported). A file-level ✅ does not close an interface ID.

Behavioral evidence includes paired scenarios and reviewed mutation-proven unit tests; the family table below counts paired scenarios only.
Weak scenarios not counted as behavioral verification: 4 boot-only, 4 registration-only, 1 smoke-only.

| family | scenarios | behavioral | boot-only | weak | deferred | upstream behavioral covered | last run |
|---|---:|---:|---:|---:|---:|---:|---|
| `_top` | 1 | 1 | 0 | 0 | 0 | 1 | not run |
| `ai-sdk` | 3 | 3 | 0 | 0 | 0 | 90 | not run |
| `autocomplete` | 20 | 20 | 0 | 0 | 0 | 5 | not run |
| `cli-utils` | 38 | 38 | 0 | 0 | 0 | 17 | not run |
| `clipboard-images` | 7 | 7 | 0 | 0 | 2 | 11 | not run |
| `compaction` | 21 | 21 | 0 | 0 | 0 | 11 | not run |
| `export-html` | 7 | 7 | 0 | 0 | 0 | 2 | not run |
| `extension-host` | 1 | 1 | 0 | 0 | 0 | 2 | not run |
| `extensions-runtime` | 191 | 190 | 0 | 1 | 0 | 71 | not run |
| `footer` | 12 | 12 | 0 | 0 | 0 | 9 | not run |
| `fullscreen` | 20 | 20 | 0 | 0 | 0 | 13 | not run |
| `interactive-rendering` | 94 | 93 | 1 | 0 | 0 | 42 | not run |
| `json` | 19 | 19 | 0 | 0 | 0 | 12 | not run |
| `model-resolver-selector` | 30 | 30 | 0 | 0 | 0 | 16 | not run |
| `model-runtime-store-catalog` | 26 | 26 | 0 | 0 | 0 | 24 | not run |
| `oauth` | 37 | 37 | 0 | 0 | 0 | 19 | not run |
| `print` | 14 | 14 | 0 | 0 | 0 | 10 | not run |
| `project-trust` | 27 | 27 | 0 | 0 | 0 | 19 | not run |
| `providers-faux-streaming` | 72 | 71 | 0 | 1 | 0 | 49 | not run |
| `providers-registry` | 17 | 14 | 0 | 3 | 0 | 28 | not run |
| `rpc` | 106 | 106 | 0 | 0 | 0 | 33 | not run |
| `selectors` | 18 | 18 | 0 | 0 | 1 | 15 | not run |
| `session` | 58 | 58 | 0 | 0 | 0 | 21 | not run |
| `settings` | 17 | 17 | 0 | 0 | 0 | 21 | not run |
| `slash-commands` | 39 | 38 | 1 | 0 | 0 | 24 | not run |
| `startup` | 39 | 38 | 1 | 0 | 0 | 17 | not run |
| `tools` | 42 | 42 | 0 | 0 | 0 | 42 | not run |
| `tree` | 16 | 15 | 1 | 0 | 0 | 11 | not run |
| `tui-components` | 40 | 40 | 0 | 0 | 0 | 36 | not run |

Full per-file detail: `test/parity/generated/coverage.md`.

<!-- END COVERAGE -->

## Reliability contexts

Define the upstream contract, complete user path, and material failure modes before implementation. Follow the verification sequence below. Use the complete PiG path as the primary proof for behavior that crosses a Provider, Session, mode, Extension Host, process, or terminal boundary. Retain repeatable evidence.

Test empty, ordinary, boundary, and representative stress inputs. Verify ordering, cancellation, replacement, cleanup, and retained state. Measure latency, memory, allocation, and backpressure on critical paths. A small-input pass does not prove bounded behavior.

Use a term from `docs/project/CONTEXT.md` when that file defines it. Do not redefine ratified terms in a module instruction. Read the nearest module `AGENTS.md` before work in a known reliability context. The root owns shared invariants. The module owns its contract, failure model, and evidence. Store each rule once.

| Context | Instructions |
|---|---|
| Transcript, Provider, Event Stream | `ai/AGENTS.md` |
| Main Screen, terminal rendering, input editing | `tui/AGENTS.md` |
| Session, Model Runtime, execution mode | `coding/AGENTS.md` |
| Extension Host, SDK, topology, lifecycle | `coding/extension/AGENTS.md` |
| upstream oracle, scenario, comparator, evidence | `test/parity/AGENTS.md` |
| Stock PiG artifact, PiG Standard Piglet release, provenance, publication | `.github/AGENTS.md` |

Apply these rules to new work. Do not delete or weaken accepted tests to conform. Coordinate with the lane owner before changing evidence. Brief or restart active agents after an instruction change.

## Upstream test parity

A production file is `ported` only when every upstream test file covering it is ported with the same inputs and expected results, or designed out with a numbered, reviewed reason. Record test locations and current upstream hashes in `test/parity/interfaces/test-mapping-v<version>.json`. A `partial` disposition enumerates the missing cases; file-name similarity, existing code, and a passing smoke test do not close them. Port the covering upstream tests in the same change whenever you port or change a production file. Preserve ordering, cancellation, errors, retained state, and caller effects, not only happy-path output.

If an upstream case does not apply as written, test what it protects in PiG's own way: through the vendored Pi TypeScript, a PiG analogue, or a PiG example. Design it out only when that is impossible or worthless, and say why.

No release may treat a pending or partial upstream test tagged `hot-path` as closed. `make ci-contracts` enforces the reviewed path tags in `test/parity/interfaces/test-porting-policy-v<version>.json` and rejects a decrease in the total ported-file count against the committed baseline. The owner-approved 0.3.x exception records explicit `deferred-0.3.x` rows without changing their partial/pending mappings, hot-path tags, assertions or baseline; [the release-policy procedure](test/parity/README.md#approved-03x-test-porting-gaps) defines the required approval, missing-case reference and follow-up. All unlisted pending/partial hot paths remain release blockers. Keep tag review and the ported baseline current in the same change; never remove a hot-path tag or lower the baseline to pass the gate. A credential or toolchain requirement is not a scope exclusion. Dispatch test-file ownership through `docs/parity/pending-tests-batches.md`; coordinate production files and shared evidence separately.

## Verification-driven development

For core parity surfaces (agent loop, message normalization, provider payload conversion, session persistence, auth, tool execution, interactive rendering), use a red → green → refactor loop. Apply [Faithful, general implementations](#faithful-general-implementations).

Bug fixes require a regression guard in the same PR. Add a new unit test, integration test, or parity scenario that would fail on the observed bug, or name the existing failing test that already proves it. If no automated guard is practical, say why in the PR and file a follow-up before merge. Do not rely on manual repro alone for a fixed bug.

1. **Reproduce first.** Add or identify a test/scenario that fails on the current code before changing behavior. If you already patched before writing the test, prove the test is meaningful by describing the exact pre-fix failure it would have caught.
2. **Compare to upstream.** Read the upstream TypeScript implementation and encode the observable rule in the test name/comment. For provider/message conversion, prefer table-driven tests that assert the serialized request shape, not just successful return. For interactive rendering, assert the runtime event path, not only the leaf component.
3. **Fix at the source.** Patch the lowest shared layer that matches upstream semantics. Avoid UI/provider band-aids when message normalization or session conversion is the source.
4. **Harden both boundaries.** For cross-layer bugs, add at least one unit test at the pure conversion layer and one regression at the nearest caller boundary when practical (e.g. NormalizeMessages + OpenAI converter; session loop + print/interactive error surfacing).
5. **Verify poisoned history.** When a bug involves bad persisted sessions, test with historical/poisoned messages: errored assistant turns, aborted assistant turns, empty text blocks, nil content, orphaned tool calls, and model/provider switches.
6. **No accepted flake.** Do not document “rerun standalone” as success. Fix root causes instead of hiding failures with longer time budgets, retries, sleeps, env overrides, skips, or normalization. Use timeouts and retries only for faults outside our control, and surface those faults. An unavailable external dependency is a blocker, not passing evidence.
7. **Report the red/green evidence.** Final summaries for fixes to core parity must state: failing symptom, new regression test names, upstream rule mirrored, and commands run. If a test was added after the fix, say it was not red-proven.
8. **Production path required.** A new production API/method used to fix behavior must have at least one production call site or a test that drives the production path. Test-only call sites do not prove the product behavior changed.
9. **Coverage quality over coverage quantity.** A PORT_MAP entry is not accepted as verified by a weak scenario. Boot-only, smoke-only, and deferred scenarios may stay in the report, but they do not count as behavioral verification. Registration-only scenarios count only for registry/catalog/auth-wiring paths, never for provider stream/payload conversion files.

Use this acceptance matrix for shared provider, model, auth, and tool regressions. Explain inapplicable shapes from the upstream contract, not available credentials. Do not use `--list-models` as stream/payload proof.

Cover both OpenAI-compatible API paths when the change reaches both:

```text
ai/openai.go             # openai-completions
ai/openai_responses.go   # openai-responses
agent/transform.go       # upstream transform-messages parity before provider conversion
```

Shared-path acceptance matrix for regressions:

| required axis | minimum cases |
|---|---|
| provider shape | OAuth, API key, OpenAI-compatible with a custom base URL, and no default model, as the path allows |
| API path | each API kind reached by the shared behavior, including `openai-completions` and `openai-responses` when both can apply |
| mode | pure shared-function/converter unit test plus nearest caller (`print`, interactive, or RPC, as applicable) |
| history | fresh plus poisoned persisted history when relevant |
| assistant prior turn | error, aborted, empty text, tool-call/orphaned tool-call when relevant |
| auth/network | hermetic success and hermetic failure when touching auth refresh/error display |

## Done criteria

A surface is done only when:
1. a canonical scenario exists under `test/parity/scenarios/<family>/`;
2. `covers = [...]` names exact upstream paths from `docs/parity/PORT_MAP.md` **and** those paths are exercised by the asserted behavior;
3. the scenario has behavioral verification quality (not boot-only, registration-only, smoke-only, or deferred) unless the surface is explicitly accepted as weak-only;
4. the scenario was derived from upstream first;
5. drift exposed by the scenario is fixed or recorded as a numbered divergence;
6. legacy duplicate or weak coverage claims are removed;
7. pure unit tests and caller-path tests exist for cross-layer bugs;
8. `go test ./...` and the relevant parity gate pass.

9. for an upstream leap, `make upstream-delta` proves every changed tracked source file has a non-pending disposition and durable evidence.

10. `make interface-inventory-drift` proves the public package export graph and
    exact published declaration inventory are current, and
    `make interface-mapping-strict` proves every stable interface ID has complete
    mapping/reachability/conformance/evidence closure.

11. `make async-contracts` proves every current upstream Promise/async source has an explicit ordering/cancellation/error contract and durable evidence.

12. interaction and state-machine behavior found during probing is closed in
    `test/parity/ledgers/behavior-contracts.toml` when declaration shape cannot express it.
    Contracts bind a hashed current-upstream source range and its complete
    keybinding/event inventory to Pig targets, a failing unit regression, and a
    behavioral parity scenario. Boundary transitions such as first/last
    wraparound, empty/singleton states, cancellation, ordering, and persistence
    are separate obligations; interface presence does not prove them.

`test/parity/interfaces/behavior-inputs-v<version>.json` is the compiler-derived
denominator for upstream input/action state machines and render surfaces. It
accounts for keybinding declarations, platform defaults, consumers, raw input,
branch/state effects, theme calls, glyph/string tokens, width/layout calls,
numeric positioning literals, and referenced file constants. Its reviewed
mapping assigns each surface to one owner family and records pending, partial,
ported, deferred, divergence, or designed-out closure. `make
behavior-contracts` rejects source/facet drift, declaration/consumer mismatch,
missing mappings, invalid family ownership, and stale evidence. `make
behavior-contracts-strict` rejects pending or partial surfaces. Generated
facets identify review obligations; they never prove branch semantics, visual
output, or promote a mapping.

Parallel porter campaigns may run only read-only `inventory` and `verify` jobs
against disposable snapshots via `make porter-campaign`. Reports
must be tied to one commit, upstream version, and owner family, and are proposals
for the coordinator to re-probe. Production/evidence edits (`family` and
`tighten`) remain serialized in the canonical workspace.

Choose the option that makes the next upstream sync smaller. Do not embed pig-specific behavior in mirrored code unless it is a documented divergence.

## Parity scenario rules

Probe upstream first. Record enough evidence in comments for the next maintainer to see what was measured. Prefer strong, byte-faithful comparators. Use substring checks only when no stronger stable assertion exists.

Scenario quality rules:
- `covers` must name behavior exercised by the asserted crop/output, not merely code touched by startup, registration, or import/linking.
- Boot-only scenarios may exist but cannot claim deep file coverage and do not count as behavioral verification.
- Registration-only scenarios (for example `--list-models`) prove catalog visibility only. They must be tagged `registration-only`; they may cover registry/catalog/auth-wiring paths but must not claim provider stream/payload conversion files.
- Smoke-only scenarios must be tagged `smoke-only`; they are useful tripwires but not acceptance evidence.
- If output differs, fix pig or cite a numbered divergence. Comments alone are not enough.
- Do not weaken a comparator to keep a pig bug green.
- Scenario comments must explain any `normalize_replace`, `lint-known-gap`, `skip`, `serial`, group override, or weak-quality tag.
- Keep `covers` narrow. Broad claims inflate the dashboard and hide untested behavior.
- Re-probe affected cross-family scenarios when a fix changes shared behavior.

Isolation rules for parallel parity:
- Agent/home dirs are ephemeral copies. Never write into checked-in fixture roots.
- Use `{{TEMP}}` for writable paths; do not hardcode `/tmp` paths.
- tmux session names must be unique and cleanup may kill only `parity-*` sessions.
- `PIG_CODING_AGENT_DIR` and `PI_CODING_AGENT_DIR` win over `PIG_HOME`, and every child process inherits them, including a tmux session started from your shell. A manual probe or test that runs pig must set or clear all of `PIG_CODING_AGENT_DIR`, `PI_CODING_AGENT_DIR`, `PIG_HOME`, `PI_HOME` and `HOME`, or `/logout` and login rewrite the real credentials (the 2026-10-06 lane `auth.json` wipe). A package whose `TestMain` calls `testenv.ScopeTempDir` or `testenv.RunScoped` replaces the agent-directory variables. Other packages inherit them, so a plain `go test` run from an agent shell sets `PIG_CODING_AGENT_DIR`, `PI_CODING_AGENT_DIR`, `PIG_HOME` and `PI_HOME` to scratch directories first. `make test` runs each group under seeded directories and fails a group that adds, removes or changes any file or directory in them (`automation/ci/agent-dir-guard.sh`).
- `pre_clear_paths` is deprecated; prefer fresh temp dirs.
- Use the default scheduler groups unless a justified `group = "..."` or `serial` tag is required.
- Deferred scenarios stay visible in coverage; do not use skip/defer to hide known drift.

## Divergences

A prior divergence record is investigation evidence, not permanent approval.
Re-probe it against the exact current upstream and current production path at
every upstream leap and foundation/release review. Delete or reclassify entries
that are language mechanics, additive behavior, test limitations,
unreachable/equal behavior, stale scaffolds, or caller-free code. IDs are global
across `docs/parity/DIVERGENCES.md` and additive ledgers; duplicate IDs fail even when they
live in different files.

A divergence is allowed only when it is user-visible or interop-relevant and cannot or should not be made faithful now. Every active divergence must have:
- `D<N>` id in `docs/parity/DIVERGENCES.md`;
- `SCRUTINIZED:approved`;
- remove-when condition;
- `// pig divergence (D<N>): ...` at each call site;
- parity coverage or an explicit parity allowance;
- for a divergence that a test-mapping entry names, the labeled paragraphs `Protects:`, `PiG-shaped test considered:` and `Why not:`.

The `SCRUTINIZED:approved` line of a record binds its normative text with `text-sha256:<hash>` and `make divergence-quality` fails when the text changes without a new approval line: only the owner runs `make divergence-approve ID=D<N>`, and an agent or a lane that changes a record's normative text (or adds a record) lists it in `automation/ci/divergence-reapproval-pending.txt` as `D<N> <class> <reason>` and says so in its pull request (details in `docs/parity/divergences/head.md`).

The `SCRUTINIZED:approved` line of a record binds its normative text with `text-sha256:<hash>` and `make divergence-quality` fails when the text changes without a new approval line: only the owner runs `make divergence-approve ID=D<N>`, and an agent or a lane that changes a record's normative text (or adds a record) lists it in `automation/ci/divergence-reapproval-pending.txt` as `D<N> <class> <reason>` and says so in its pull request (details in `docs/parity/divergences/head.md`).

Each record is one file, `docs/parity/divergences/D<N>.md`: an active record is a `## D<N> <title>` section, a retired record is one `- D<N>: ...` line. Edit that file only. `make divergences` generates `docs/parity/DIVERGENCES.md` from the files, and a lane does not commit the generated ledger; the merger regenerates it (`TestDivergenceLedgerEqualsItsRecordFiles` fails when they differ).

`make divergence-guard` (part of `make check`) catches divergences nobody recorded. It flags, in the agent, ai, coding, internal/codingagent, tui and cmd/pig packages: duration and cap literals with no upstream counterpart (`magic-literal`), event sends that race a context-done case (`cancel-drop-send`), non-blocking sends that drop their value (`default-drop-send`), decode errors skipped inside loops (`stream-parse-continue`), unknown or missing stop reasons mapped to success (`stop-reason-success`), SSE fields parsed outside `ai/sse.go` (`hand-rolled-sse`), `recover()` that discards the panic (`bare-recover`), discarded persistence errors (`discarded-io-error`), hooks that proceed when their handler fails (`hook-fail-open`), errors classified by status-code substrings (`error-status-substring`), and agent `Send`/`Continue` outside `coding/session*.go` (`agent-run-outside-session`). `bare-recover` scans every non-test Go file in the repository, not only those packages. A hit passes only with a `// pig divergence (D<N>): ...` marker on its line or the line above, or, when Pi really does the same, `// upstream: <file>:<symbol>` there; the file must exist in `.upstream/current` or be a SHA-256-verified dependency snapshot whose exact version matches a dependency pin in that mirror (`test/parity/dependency-sources.json`; see `docs/parity/dependency-source-proof.md`), the symbol must appear in it, and for a literal the value must appear too. A literal whose value appears in an upstream file that `docs/parity/PORT_MAP.md` maps to the Go file also passes. Every current hit is listed in `automation/ci/divguard/baseline.toml` with its finding and owning slice. The gate compares the scan with that file in both directions: a new hit fails, and so does an entry whose hit is gone, so a fix deletes its entries in the same change. It does not compare the file with its previous version, so keeping it shrink-only is a review rule: never add an entry for new code. A green guard shows these patterns are absent or accounted for, not that the code matches Pi; allow markers prove only that the cited file and symbol exist (and, for literals, that the value appears there).

Do not record ordinary TS-to-Go mechanics, test harness differences, or an
SDK's implementation of a capability every SDK has (naming convention, `Result`
vs `(T, error)` vs raised exception, ownership and borrowing, host call versus
replicated state).

That exemption covers implementation only. An SDK that lacks a capability
another SDK has, or that answers the same call differently, is drift regardless
of how faithfully its interface is spelled. Record it and close it.

## Native Windows development

Windows is a first-class target. Windows-only failures are fixed on a Windows machine, not by repeated CI round trips.

Set up the toolchain at the pinned versions:
- Go from `.go-version`, Node from `.node-version`, Python 3.12, and the Rust toolchain that `ci.yml` names in `RUST_VERSION`.
- Git for Windows, and run the `make` targets and `automation/` scripts from Git Bash.
- `fd` and `rg` from `automation/ci/install-windows-tools.ps1`, which verifies each archive against `automation/ci/windows-tools.txt`.
- The Pi oracle with `automation/ci/install-npm-toolchain.sh`, then `python automation/pin/pin.py install-oracle`, then `python automation/ci/npm-locked.py internal/typebox/testdata/npm` and `python automation/ci/npm-locked.py ai/testdata/sdk`, as the Windows CI job does.
- `./automation/gen/mirror-upstream.sh` from Git Bash with `MSYS=winsymlinks:nativestrict`.

Reproduce a Windows CI job locally before you change code. Run the same command the job runs (see the `windows` job in `.github/workflows/ci.yml`). Use `go test -v` and a `-timeout` below the job limit, so a stall prints a stack.

Set `PIG_HOME` and `PIG_CODING_AGENT_DIR` to a directory with a space in its path, as CI does. Many Windows bugs are path bugs: separators, drive letters, 8.3 short names, and `D:\work\project` against `/work/project`. Compare with what Pi does on Windows before you change a path rule.

A test must pass on Linux, macOS and Windows unless it states why the platform cannot run it. The macOS and Windows CI shards run only on a dispatched run, so a branch can be green on Linux and still have platform failures. Before you report a lane as ready, ask the coordinator for a dispatched run when the lane touches files, paths, locks, sockets, processes or signals.

Look for these faults:
- A Windows path written into generated JavaScript or JSON without encoding. `D:\` in a template literal is an invalid escape. Encode the path with `json.Marshal` or `JSON.stringify`, or use `filepath.ToSlash`.
- File and directory removal. macOS and Windows can report `ENOTEMPTY`, `EPERM` or a pending delete where Linux succeeds. Compare with what Pi does on that platform before you change a retry or an error.
- AF_UNIX sockets on Windows. They exist as files with different ownership checks.
- Temporary files that a test leaves behind. `assert-clean-tmp` fails the shard.

Work on a branch named `team/<name>/<topic>`. Push it to the staging remote, not to the public repository. The integrator stacks verified branches into the release branch. Each commit follows Commit hygiene below: `git commit --signoff -S`.

## Code and lint policy

Apply [Faithful, general implementations](#faithful-general-implementations) to code review and provider/model literal guard exceptions; each exception requires a Pi source citation.

Fix valid findings at the source. Preserve upstream behavior over stylistic lint suggestions. Use the narrowest suppression for real false positives and explain why a source fix would be less faithful or less correct. `nolintlint` is enabled; stale or unexplained pragmas fail. Security suppressions must name the CLI threat-model reason.

Code and interface style:
- Production comments state only current behavior and non-obvious protocol, concurrency, security, compatibility, or behavioral invariants. Delete comments that restate code, narrate an implementation pass, preserve project history, or point to `docs/parity/PORT_MAP.md`, a phase, a future row, or another status ledger instead of stating the current contract. Keep migration and parity rationale in the owning ledger or specification.
- Do not hard-wrap Markdown prose or source comments to fit a terminal pane. Editors can display-wrap long lines. Preserve structural line breaks in code blocks, tables, quoted material, poetry, generated files, and formats with an enforced line-length contract.
- Roadmap phases, workstream labels, future-work promises, internal issue ownership, and placeholder implementation plans fail the source-hygiene gate; keep them in tracked specifications instead.
- Historical comments, phase labels, placeholders, compatibility paths, manual
  parity lists, test-only public implementations, and prior approvals have no
  grandfather status. Revalidate against current upstream and production use;
  update the current rationale, bind the full production path, reclassify, or
  delete.
- Production-grade Go means concrete validated data, minimal consumer-owned
  interfaces, deterministic order, bounded resources, explicit lifetime/error
  ownership, and one mechanism per concept. Do not mirror TypeScript internals
  or add abstraction merely to look structurally similar; preserve observable
  Pi semantics and portable wire/session/source behavior. Quality archaeology is
  not a style sweep: change debt only with current contract/caller evidence and
  leave accurate provenance and healthy out-of-family code alone.
- `iface` rejects unused/duplicate interface declarations, opaque interface
  returns with one concrete implementation, and unexported contracts leaked
  through exported APIs. Do not suppress it
  by default; delete an unneeded interface or keep the one consumer-owned
  contract.
- Do not enable or apply `ireturn` or `interfacebloat` mechanically. Extension
  protocol interfaces, tagged unions, providers, and factories have legitimate
  interface returns, and an upstream public protocol may be broad. Review those
  surfaces against `docs/typescript-to-go-porting.md` and measure hot paths.
- Performance claims require a representative benchmark with allocations and a
  CPU/allocation profile. Interface dispatch is not a defect without evidence;
  prioritize the measured cost center and preserve upstream behavior.

- Exact-count assertions must derive their expectation from an independent denominator or identify an explicitly reviewed generated snapshot and use its owning regeneration command. A newly observed number proves that output changed, not that the new number is correct.
- A runtime mutation must compile before its behavioral failure counts as evidence. A compiler failure counts only when compilation is the contract under test.
- For extension, TUI, model/provider, Session/RPC, Package/Resource, and startup/reload critical paths, capture a representative benchmark/profile and resource-lifetime disposition with the owning behavior family. No blocking extension IPC or unbounded work may run on the TUI input/render loop.
- Ordinary editor and transient popup changes must not clear or replay transcript history. No TUI input handler may synchronously copy, decode, or scan unbounded Session history.
- Every known bug found in scope is fixed with red/mutation evidence or remains
  an explicit user-owned blocker. Passing unrelated gates does not close it.

Go style:
- Build, CI, release-candidate, security-analysis, and documented setup commands use the Go version in `.go-version`, the single source. Do not write the version number in this file.
- `.go-version` is the one Go pin. Workflows, scripts, images, the devcontainer, and the `toolchain` lines of `go.mod` and `go.work` name that release and no other. A script reads `.go-version` instead of repeating the number. Moving the pin changes `.go-version` and its recorded copies in one change; `make compliance` and `TestGoVersionPolicy` fail on any other release. Dated measurement records keep the release they ran on.
- The root module declares Go 1.27.0 as its language floor: the JSON code uses `encoding/json/v2` and `encoding/json/jsontext`, which only a 1.27 module may import (the `stdversion` vet check in `go test` rejects them in a 1.26 module). A module that requires the root module (the Porter extension, the extension conformance fixtures) declares 1.27.0 too, because the go command rejects a lower line than a dependency declares. Every other maintained module (`extensions/sdk`, `piglets/standard`, `piglets/aot`, `examples`, other test and fixture modules) declares Go 1.26 or 1.26.0 and must not import them; the SDK keeps its own JSON copy (`extensions/sdk/json`). Do not raise a `go` directive merely to match the build toolchain, and do not raise any module past its floor without a concrete language requirement the owner approved.
- JSON that follows `JSON.parse` or `JSON.stringify` takes its `encoding/json/v2` options from `internal/jsonopts` (`Parse`, `Stringify`), joined with the site's own options; a site never changes them for everyone.
- Use language features available at the module floor. Prefer applicable modern standard-library APIs such as `slices.Sort`, `cmp.Compare`, `maps.Copy`, `slices.Sorted(maps.Keys(m))`, `strings.Cut`, `CutPrefix`, `SplitSeq`, `for i := range n`, `wg.Go`, `min`, and `max`. For a sort with a comparison function, `slices.SortFunc` and `slices.SortStableFunc` compile one more copy of the sort (6 to 27 KB) for each element shape. In code that `cmd/pig` links, call `sortx.Func` and `sortx.Stable` from `internal/sortx` instead: they sort up to 12 (`Func`) or 20 (`Stable`) elements as `slices` does, and a longer slice takes 13 to 68% more CPU. Keep `slices.SortFunc` and `slices.SortStableFunc` where n can be large on a timed path (a keystroke, a frame, a listing, a request body) or the element shape is already linked (strings, pointers, ints), and give the reason in the `sort-instance` entry of `automation/ci/perflint/baseline.toml`: `make perf-lint` fails on a new use without one.
- `go fix -diff ./...` should be empty in the root module and in every maintained nested Go module (`make go-fix-clean` runs it in each).
- When observable behavior changes, update the doc comment in the same commit.

Lint commands when touching lint/config/code:
```bash
go tool golangci-lint config verify
make lint-changed
make lint
```

`make port-lint` runs the porting anti-pattern analyzers (`automation/ci/portlint/README.md`) against a ratcheting `baseline.toml`. Fix a finding at the source, or mark one reviewed false positive with `//portlint:allow <check> <reason>`. Never add a baseline entry for new code.

Use `make lint-changed` in the development loop. It runs every configured linter over whole changed Go files in changed packages relative to the merge base with `main`. Use `make lint` for the full-repository gate. `make check` always runs the full-repository gate.

## Binary size and dependencies

Binary size is a product property. The release binary has a size ceiling for each target in `automation/perf/ratchet.toml`, and `TestReleaseBinarySizeGate` enforces it. Do not raise a ceiling. When a change makes the binary bigger than its ceiling, find the cause and remove it. After a change makes the binary smaller, lower the ceiling to the new size in the same commit.

Most growth comes from a package that becomes live, not from the code you wrote. The Go linker removes code that nothing calls. When a change starts to call a package that was already in the dependency graph, the whole package and its own dependencies come into the binary. In 0.7.1, one call from the TypeBox check path made a vendored JSON Schema validator live, and that validator pulled in `golang.org/x/text/message`. The binary grew by 766 KB.

Before you add an import to code that `cmd/pig` reaches, find out what it costs. Build `cmd/pig` for the release target before and after the change, and compare the per-package symbol sizes with `go run ./automation/ci/sizereport` (`-out` saves a report, `-base` shows the packages that grew, `-why <package>` prints the chain of references that keeps a package in the binary). If a package is large, use a smaller mechanism, use a package that is already live, or move the work out of the main binary. `TestReleaseBinaryLinksOnlyAllowedPackages` reads `automation/perf/linked-packages.toml` and fails with the name of any heavyweight package that `cmd/pig` links and the list does not name, and of any package on its forbid table. A new entry in the allow list for a third-party package needs the owner's approval; a package under `third_party/` counts as third-party. A package of PiG itself needs no approval, but it joins the list only in the commit that makes it that large, and that commit message gives the size report. A package that leaves the binary leaves the list in the same commit.

Do not keep two implementations of one concept in the binary: one width table per module, one schema checker. The `extensions/sdk` copy of the width table is the exception, because the SDK is a separately published module. The binary has two YAML parsers, and each has one job. `internal/yaml12` reads front matter, because it must read it as Pi's `yaml` package does. `go.yaml.in/yaml/v3` reads Piglet manifests and Compose files and writes the baked Piglet bytes, which are digested and signed. Do not replace one with the other. Do not add a third. Tools that only developers or piglet builds need, such as the Go type checker, do not go into the `pig` binary.

## Commands

Run `make generate` after changing exported Go API, CLI flags, settings, parity scenarios, or docs mirrors. Commit the result. Never hand-edit generated files; regenerate. `make generate` also vendors the Pi runtime of the Node extension host from the installed oracle (`make vendor-pi-dist`, then `make node-runtime`), so it needs the pinned Pi (`make parity-deps`): `make vendor-pi-dist-drift` and `make node-runtime-drift` fail when either is stale. The observation oracles (`automation/gen/regenerate-observation-oracles.sh`) are recordings under a pinned Node, not derivations: `make generate` does not re-record them, and their timestamps are not drift.

Primary gates:
```bash
make generate
make build
make vet
make lint
make test
make lint-scenarios
make parity-fast
make parity
make check
make verify
make coverage
```

Other gates as needed:
```bash
make port-lint
make schedule-report
make test-stress
make parity-stress
make parity-perf
make test-timing   # blocking wall-clock/ratio gates (internal/testenv.TimingGate); PR CI only warns (PIG_PERF_TIMING_REPORT_ONLY=1)
make parity-live
make release-check
go tool govulncheck ./...
go tool deadcode ./...
go fix -diff ./...
```

Choose the test tier by the moment, as `docs/project/test-economy.md` defines: `go test ./<pkg> -run '<Tests>'` while iterating, `make test-changed`, `make lint-changed` and `go vet` on touched packages before a handoff commit, `make ci-drift ci-contracts` and the affected `make parity-family` runs before reporting ready, and the full suites (`make test`, `make check`, `make verify`, `make parity`, `go test ./...`) in CI, integration and release preview. Do not pass `-count=1` unless the test reads inputs through a child process. Use `-race` on edited packages, not the whole module. Bound `go test -fuzz` with `-parallel` and `-fuzztime`. On a shared host, build with `-trimpath`.

`make test` requires and exercises the Go, Node, Python, and Rust toolchains; fixture build failures are fatal. `make check` combines deterministic gates with one strict Pig/Pi pair per hermetic scenario. `make verify` is the end-of-loop gate: it runs each scenario's declared durability and regenerates coverage. `make parity` runs declared scenario pairs in parallel with default concurrency groups and suppresses `runtime_ratio_max` because parallel CPU contention makes that metric unreliable. `make parity-perf` runs serially and enforces runtime ratios; use it for release gates or cron, not normal loops.

## Documentation language

Write instructions, references, procedures, and operational documentation as simple, direct technical English. Write one instruction per sentence, in the present tense and the active voice. Keep one term for each thing. Do not apply controlled technical English mechanically to personal essays, origin stories, interviews, or release narratives. Preserve the author's vocabulary, humor, uncertainty, and cadence in those forms.

Do not hard-wrap Markdown prose to a terminal width. Use structural newlines only where Markdown or the content requires them.

Where Pig differs from Pi in a way a user can observe, state the difference at
the point of use and cite its `D<N>`. An agent carrying Pi pretraining does the
Pi thing wherever Pig's difference is undocumented.

## Public project writing

Write about PiG as a faithful Go implementation of Pi. Name Pi as the reference
implementation and link to its repository and documentation. Credit Michael
Kinsy as PiG's creator and state that PiG was originally developed at Hewlett
Packard Enterprise. Keep those facts separate from legal notices.

Do not call PiG an official Pi project or imply endorsement by Pi's maintainers.
Do not claim HPE sponsorship, Open Program Office approval, public release,
community governance, certification, or trademark approval until the relevant
decision is recorded and public. Do not use HPE logos, wordmarks, or exact
corporate styling without recorded Brand approval. Keep Stock PiG branding
product-neutral.

Use direct technical prose. Avoid slogans, superlatives, invented motives,
competitive framing, and promises of future collaboration. Prefer verifiable
facts: the pinned Pi version, observed parity, named divergences, supported
artifacts, and published evidence.

## Commit hygiene

User-facing changes go in `changelog.d/<lane>-<sha>.md`, one fragment per commit range, as `### Added`, `### Changed`, `### Fixed` (and `Upgrading`, `Deprecated`, `Removed`, `Security`, `Known issues`) sections of bullets in `CHANGELOG.md`'s style. `<sha>` is a commit of the range reachable from `HEAD`; a rebase, squash or amend replaces SHAs, so rename the fragment after the commit that replaced it. Every `### Fixed` bullet ends with `<!-- fix: <sha> -->` naming the commit (or commits, comma-separated) that fixes it, also reachable from `HEAD` (or named by a `Fix-Commit: <full sha>` trailer of a squash commit `HEAD` reaches, see `.github/CONTRIBUTING.md`): the bug ledger reads `### Fixed`, and a bullet without a marker has its commits guessed from history, which once credited the 0.5.0 squash and its ~11,000 tests to five bullets. A bullet states the cause and the regression tests of its fix after the fix marker, as `<!-- cause: <why the bug happened> -->` and `<!-- tests: <test>[, <test>...] -->` (or the fix commit does, with a `Root-Cause:` trailer and `Regression-Test:` trailers); otherwise the ledger reads the cause from the prose of the commit message, never from a paragraph that reports how the fix was checked (`Tests:`, `Ran:`, `Evidence:`, `Verified on ...`), and lists only the tests the fix commit adds or edits. `make bug-ledger-check` fails for a fix whose newest commit has an author instant at or after 2026-11-14T05:00:00Z (UTC; the instant is compared, not the author's calendar date, so the author's time zone does not matter; the time printed in the message is the commit's own instant in UTC) with no derivable cause, for an entry whose impact class its text no longer reads as, and for an entry that names a commit `HEAD` does not reach while its marker names the commit that replaced it (`.github/CONTRIBUTING.md`). `### Upgrading` is what a user of the previous release must change; the fold appends it to the release's "Upgrading from" section. Do not edit `CHANGELOG.md`. `make changelog-check` validates the names, sections, markers and reachability against the full history of `HEAD` (a shallow clone fails) and `make changelog-unreleased` prints the assembly; fragments whose commits a squash replaced before these rules are listed in `automation/ci/changelogfrag/legacy.txt`, are exempt from the name and marker rules, and the list only shrinks. The integrator runs `make changelog-fold VERSION=x.y.z` to append the fragments to that release in `CHANGELOG.md` and delete them; it runs again at release for fragments written since. The fold moves fragments only and stops, changing nothing, while `## [Unreleased]` in `CHANGELOG.md` still holds an entry: run `make set-version VERSION=x.y.z SET_VERSION_ARGS=--move-unreleased` first (`docs/project/RELEASING.md`). It does not fold into `Unreleased`, whose fragments `make changelog-unreleased` assembles. `make bug-ledger` refuses to attribute the tests of a commit that touches more than 500 files (a squash or merge) and names the entry; name the real fix commit in its marker.

Every commit requires both a DCO `Signed-off-by` line and a signature GitHub marks **Verified**. Use `git commit --signoff -S`. Sign-off is not a cryptographic signature. See `.github/CONTRIBUTING.md` for SSH signing setup and unsigned-commit repair. If signing is unavailable, a maintainer lands the change in a maintainer-signed commit with a `Co-authored-by:` trailer.

Before committing, run `git diff --stat HEAD` and `git status --short`, then stage only files intentionally changed. Never `git add .`, `git add -A`, or add a whole directory without inspecting contents. Testdata dirs accumulate temp files.

Forbidden commands:
- `git reset --hard`
- `git checkout .`
- `git clean -fd`
- `git stash`
- `git commit --no-verify`
- `git push -f`
- `tmux kill-server`
- `go install ./cmd/pig`

Only `tmux kill-session -t <name>` is allowed. Commit only files changed in this session.

Do not dispatch subagents to read local files available in this worktree. Read them yourself.

## When unsure

Read upstream source, read upstream tests, probe upstream behavior, then make pig match it. Ask the user instead of guessing.
