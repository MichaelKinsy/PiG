package host

import (
	"context"
	"slices"

	chordctx "github.com/MichaelKinsy/PiG/chord/context"
	"github.com/MichaelKinsy/PiG/chord/internal/parking"
	"github.com/MichaelKinsy/PiG/chord/next/contracts"
	"github.com/MichaelKinsy/PiG/chord/next/data"
	"github.com/MichaelKinsy/PiG/chord/next/link"
	chordtelemetry "github.com/MichaelKinsy/PiG/chord/next/telemetry"
	"github.com/MichaelKinsy/PiG/telemetry"
)

// Ports packages/chord/src/host/route.ts. Routes (§3): how a host reaches hosts of one kind. `authorize` admits each
// hold routed over the route; `resolve` makes the link of one address, at most once at a time. No timer (slice 10 R2): an
// address resolves for a new hold, on `RouteHandle.retry`, or once after its link dropped while held; a rejected `resolve`
// (or a link closed before its handshake) fails its holders `failed { waiting }` until then, and a suspended address
// resolves nothing while held.
//
// Forced Go differences. `resolve` is an awaited Promise, so it is a blocking call returning (link, error). Pi's `#resolve`
// runs `options.resolve` synchronously, inside the section that triggered it, up to its first `await`, and handles the
// result in a later microtask: the Go call is lent that section like a method handler (Loop.Lend, DESIGN-go-layout.md
// section 10): its synchronous part runs inside the section, which goes on once `Resolve` returned or suspended
// (`chordctx.Suspend(ctx)`, or a host primitive that waits), and everything Pi writes after the `await` runs as one section
// (Loop.Run) afterwards, so a `resolve` whose holds were all released meanwhile finishes and its result is handled as Pi's. Pi's
// rejection of a `resolve` and the handling of it are one chain of microtasks that no observer's `retry` enters, but a Go `resolve`
// returns to a section of its own that one can precede: a rejection that only reports a failure the `retry` has just ended says so
// (supersedable), and the address then resolves once more after the rejection is handled; any other rejection takes the `retry` with
// it, as Pi's.
// `authorize` and `resolve` may throw in Pi: they return the error. The route calls the host's own `*path`, `*hostLink` and
// `*chordHost` directly, as Pi's classes do. A `Link` of `link` and its `Codec` and `PartLimits` are the package's own.

// RouteOptions is what `host.route` takes for a kind.
type RouteOptions struct {
	// Authorize reports whether principal may reach address; it runs for every hold routed over the route, before
	// anything starts.
	Authorize func(principal data.Principal, address contracts.Address) (bool, error)
	// Resolve makes the link to address: the principal is who the host at the other end is, Trusted skips the message
	// check on it, Limits bound its parts (as `accept`'s). ctx is the route's, cancelled when this host closes. It runs at
	// most once at a time per address. Its synchronous part runs inside the section that triggered it (a hold, a Retry), as
	// Pi's does: it must call `chordctx.Suspend(ctx)` with its ctx before it waits for anything that is not a section of the
	// host (a channel, a process, I/O), the same contract as a method handler's (DESIGN-go-layout.md section 10). Lock
	// order: the synchronous part runs while RouteHandle.Retry's caller is inside the host's loop, so it must not enter a
	// loop or lock that the caller of Retry or Suspend may hold; see the package doc, "Lock order".
	Resolve func(address contracts.Address, ctx context.Context) (ResolvedLink, error)
	// Admit is the route's admission (slice 14 §2.3): asked once per principal and address with holds on the route, after
	// `Authorize`, before anything is resolved or forwarded for that principal. It declares what it reads (references,
	// registries, derives, live queries, acting as this host) and returns a watchable of `Allow(nil)` or `Deny(reason)`:
	// until its first allow a hold is `loading`; a denial fails the principal's holds to the address `failed { denied }`,
	// releases them at the address's host and rejects their calls `forbidden/revoked`; a later allow shows them `loading`
	// and forwards them again. While what it reads has failed, the holds bound on the address's link stay, new ones wait,
	// and a new link of the address holds nothing until it can be read again (fail closed). **It reads only contracts the
	// app's API owns**: a route is base code, it never reloads and keeps the contract tokens it was built with. It may hold
	// nothing placed behind this route (`invalid/cycle`). **With Admit, Resolve must return the link to the final provider
	// that serves the address**, never to another relay: a hold released by a denial is forwarded again under its id once a
	// `ping` sent on the allow was answered, which proves the released hold's replies have all arrived only when the peer
	// that answers is the one that sent them. Nil: no admission.
	Admit RouteAdmit
}

// ResolvedLink is the link a route's Resolve made, and what it says of it.
type ResolvedLink struct {
	Link      link.Link
	Principal data.Principal
	Trusted   bool
	Codec     link.Codec
	Limits    *link.PartLimits
	// Opened is called once, when the link's handshake completed, with the incarnation of the host at the other end (its calls'
	// `ctx.Incarnation()`): before anything else that host sent is handled and before this host sends on the link, so whoever
	// resolves knows which run of the host its link reaches before that host's first call runs; never for a link that closes
	// before its handshake. It must not throw. Nil: none.
	Opened func(incarnation string)
	// Refused is called when the route does not take the link, right before it closes it: the address is still suspended when
	// this resolve completes, or it was suspended while this resolve ran and nobody holds it now, or this host is closing;
	// never for a link it takes. It must not throw. Nil: none. (ERNDL-1293)
	Refused func()
	// Settled, when non-nil, is called after the route finishes deciding whether to take or refuse this link.
	// Go-only synchronization for Pi's Promise microtask ordering (where route's await continuation runs before
	// queued operations behind a start in workers).
	Settled func()
}

// routeLinkOptions is what a host's routeLink takes of a resolved link besides the link.
type routeLinkOptions struct {
	principal data.Principal
	trusted   bool
	codec     link.Codec
	limits    *link.PartLimits
	opened    func(incarnation string)
}

// RouteHandle is what `host.route` returns: the app's controls of its addresses (D10b, R1).
type RouteHandle struct {
	// Retry resolves address again now if it has holders and no link: its failure and its suspension end (a Retry button);
	// an address nobody holds resolves at its next hold. Like Pi's `retry` it enters the host's loop and runs the app's
	// `Resolve` inline, up to where it returns or suspends, before it returns. It reports whether it started a resolve
	// (held, no link, none running): Pi's caller reads what its synchronous `resolve` recorded, which is one event loop's
	// state, so a Go caller that reads its own state in a later section cannot tell from it whether this call started the
	// resolve it finds there. The workers' rollout does not ask; as in Pi it lists the start its address has, whoever began it.
	// A Retry that finds the address's `Resolve` running starts none and returns false, as Pi's, and is gone with that `Resolve`'s
	// rejection, as Pi's (route.ts #resolveIfHeld). The one exception is inside this module: the Chord node workers' rejection of a failure
	// they recorded, which that Retry (through Workers.Retry or a rollout) has just ended, says so, and the address then resolves once more
	// after the rejection is handled (supersedable). Pi's chain of microtasks gives such a retry no turn between a rejection and its
	// handling; a Go `Resolve` returns to a section of its own that a Retry can precede.
	//
	// Lock order (Pi has one event loop, so it states none): do not call Retry or Suspend while holding another loop or
	// lock that `Resolve` (before its `chordctx.Suspend`) enters, nor one that a Link's Close enters (the host closes links
	// inside its sections): that is an AB/BA deadlock with the host's loop. Call them from outside the holder.
	Retry func(address contracts.Address) bool
	// Recover is Retry except that a suspended address is left as it is: a failed one resolves again now if held, a
	// suspended one stays suspended (a rollout clearing failures keeps a stopped address stopped). (ERNDL-1293)
	Recover func(address contracts.Address) bool
	// Suspend makes address resolve nothing while it has holders: they wait `failed { waiting }` ("suspended") once its
	// link is gone, and a resolve running meanwhile serves nobody unless the suspension ended first and a holder wants the
	// address. Reports whether it suspended the address (false: nobody holds it, nothing is kept). (ERNDL-1293)
	Suspend func(address contracts.Address) bool
}

// routed is one address of a route: its path, whether its `resolve` runs, why it fails its holders, whether it is suspended.
type routed struct {
	address   contracts.Address
	path      *path
	resolving bool
	// retried is whether a `retry` entered while the running `resolve` ran (see retry): it matters only to a rejection that says it is
	// superseded (supersedable).
	retried bool
	// failure is a rejected `resolve`, or a link closed before its handshake: its holders fail with it until the next resolve.
	failure *data.ChordError
	// suspended is whether the address resolves nothing while held.
	suspended bool
	// stoppedDuring records that a suspension was in force while the running resolve ran (reset when one starts): its
	// outcome serves nobody unless a holder wants the address once the suspension was lifted (ERNDL-1293, D120, D131).
	stoppedDuring bool
	// span is the running `resolve`'s span: holders attaching meanwhile link to it; nil when nothing records.
	span telemetry.TelemetrySpan
}

// routeLinkEntry is what the route knows of one address's link: its address, and whether it completed its handshake.
type routeLinkEntry struct {
	routed  *routed
	greeted bool
}

// route is a host's route for one kind. An address is kept while it has holders, a link or a running `resolve`: a resolve
// whose holds were all released meanwhile finishes, and its link is kept until it closes.
type route struct {
	kind    string
	params  *contracts.ParamsData
	options RouteOptions
	host    *chordHost
	// context is the route's context, cancelled when the host closes: every `resolve` and its links' work run under it.
	context context.Context
	// keys and addresses are Pi's `Map<string, Routed>`, in insertion order.
	keys      []string
	addresses map[string]*routed
	// links are the addresses' links, which tell their address when they close, and whether each completed its handshake.
	links map[*hostLink]*routeLinkEntry
	// admission is its admission's decisions, when it has an Admit; nil otherwise.
	admission *routeAdmission
}

// newRoute makes the route of kind. It returns the error `kindParams` throws for a kind not declared by hostKind.
func newRoute(kind *contracts.HostKind, options RouteOptions, host *chordHost, ctx context.Context) (*route, error) {
	params, err := contracts.KindParams(kind)
	if err != nil {
		return nil, err
	}
	r := &route{
		kind: kind.Kind, params: params, options: options, host: host, context: ctx,
		addresses: map[string]*routed{}, links: map[*hostLink]*routeLinkEntry{},
	}
	if options.Admit != nil {
		r.admission = newRouteAdmission(host, r, options.Admit, ctx)
	}
	return r, nil
}

// path is the path to the address with params, for a hold acting as principal: the params checked against the kind
// (`invalid/host_address`), then `authorize` (`forbidden` when it refuses; an error is the hold's failure). A hold this
// route's own admission makes is refused `invalid/cycle`: it would wait on itself.
func (r *route) path(params any, principal data.Principal, ctx context.Context) (*path, error) {
	address, err := data.CheckAddress(r.kind, r.params, params, ctx)
	if err != nil {
		return nil, err
	}
	admitted := false
	if principal != nil {
		admitted, err = r.options.Authorize(principal, address)
		if err != nil {
			return nil, err
		}
	}
	if !admitted {
		return nil, data.Forbidden(address.Key + ": not authorized")
	}
	if r.admission != nil && r.admission.admitting(ctx) {
		return nil, data.Invalid(data.ReasonCycle, address.Key+": a route's admission holds a type placed behind its own route")
	}
	existing := r.addresses[address.Key]
	if existing == nil {
		made := &routed{address: address}
		var gate pathGate
		if r.admission != nil {
			gate = r.admission.gate(address, func() *path { return made.path })
		}
		made.path = newPath(func(event pathEvent) { r.changed(made, event) }, func() bool { return made.suspended }, gate)
		existing = made
		r.keys = append(r.keys, address.Key)
		r.addresses[address.Key] = made
	}
	return existing.path, nil
}

// retry is `RouteHandle.retry`: the address's failure and suspension end; it resolves now if held and unlinked. One that finds the
// address's resolve running starts none, as Pi's (route.ts #resolveIfHeld :237), and is gone with that resolve's rejection (:265-273),
// as Pi's, unless the rejection says it is superseded (resolved): it is marked for that.
func (r *route) retry(key string) bool {
	routed := r.addresses[key]
	if routed == nil {
		return false
	}
	routed.failure = nil
	routed.suspended = false
	if routed.resolving {
		routed.retried = true
		return false
	}
	return r.resolveIfHeld(routed)
}

// recover is `RouteHandle.recover`: retry, except that a suspended address is left as it is.
func (r *route) recover(key string) bool {
	if routed := r.addresses[key]; routed != nil && routed.suspended {
		return false
	}
	return r.retry(key)
}

// suspend is `RouteHandle.suspend`: a held address resolves nothing until `retry` or its last holder; unheld, nothing is kept.
// Reports whether it suspended the address.
func (r *route) suspend(key string) bool {
	routed := r.addresses[key]
	if routed == nil || !routed.path.held() {
		return false
	}
	routed.suspended = true
	if routed.resolving {
		routed.stoppedDuring = true
	} else if routed.path.link() == nil {
		routed.path.unreachable(suspendedError(routed))
	}
	return true
}

// opened: one of this route's links completed its handshake: a later drop of it resolves its address again.
func (r *route) opened(link *hostLink) {
	if entry := r.links[link]; entry != nil {
		entry.greeted = true
	}
}

// closed: one of this route's links closed: its address resolves again once while held if the link had completed its
// handshake, else its holders fail (no loop over a worker that dies at start).
func (r *route) closed(link *hostLink) bool {
	entry := r.links[link]
	if entry == nil {
		return false
	}
	delete(r.links, link)
	routed := entry.routed
	if !entry.greeted {
		routed.failure = data.NewChordError(data.ChordErrorInit{
			Code: data.CodeUnavailable, Message: routed.address.Key + ": the link closed before its handshake",
		}, nil)
	}
	routed.path.disconnected(link)
	return true
}

// holders is every holder of every path of this route, linked or not (revocation ends a revoked principal's).
func (r *route) holders() []upstream {
	var holders []upstream
	for _, key := range r.keys {
		holders = append(holders, r.addresses[key].path.holders()...)
	}
	return holders
}

// changed: an address's path changed without a link: a new holder resolves it (a failed address too: a new hold is a new
// request), a dropped link resolves it once (or fails it, closed before its handshake), the last holder's release forgets
// it (its failure and suspension too) unless its link or `resolve` keeps it.
func (r *route) changed(routed *routed, event pathEvent) {
	if r.host.closing() {
		return
	}
	switch event.kind {
	case pathReleased:
		routed.suspended = false
		r.forgetIfUnused(routed)
	case pathAttached:
		switch {
		case routed.suspended:
			event.holder.unreachable(suspendedError(routed))
		case !routed.resolving:
			r.resolve(routed, event.holder.span())
		case routed.span != nil:
			if held := event.holder.span(); held != nil {
				held.AddLink(telemetry.SpanLink{Context: routed.span})
			}
		}
	case pathDropped:
		if r.forgetIfUnused(routed) {
			return
		}
		switch {
		case !routed.path.wanted():
			// Held only by holds its admission holds back: nothing resolves for them.
			return
		case routed.suspended:
			routed.path.unreachable(suspendedError(routed))
		case routed.failure != nil:
			routed.path.unreachable(routed.failure)
		default:
			r.resolve(routed, nil)
		}
	}
}

// forgetIfUnused forgets routed when nothing keeps it (no holder, no link, no running resolve) and it is still its
// address's record: a callback the route ran (Refused, a link's close listener) may have released it and held the
// address anew under a record of its own, which stays. Reports whether it forgot it (ERNDL-1293).
func (r *route) forgetIfUnused(routed *routed) bool {
	if routed.path.held() || routed.path.link() != nil || routed.resolving {
		return false
	}
	if r.addresses[routed.address.Key] != routed {
		return false
	}
	delete(r.addresses, routed.address.Key)
	if index := slices.Index(r.keys, routed.address.Key); index >= 0 {
		r.keys = slices.Delete(r.keys, index, index+1)
	}
	return true
}

// resolveIfHeld resolves the address if a holder wants its link (one the route's admission allows; any without an
// admission) and it has no link, no running `resolve` and no suspension, and reports whether it did.
func (r *route) resolveIfHeld(routed *routed) bool {
	if !routed.path.wanted() || routed.path.link() != nil || routed.resolving || r.host.closing() {
		return false
	}
	r.resolve(routed, nil)
	return true
}

// resolve runs `resolve` once for the address: its synchronous part inside this section (lent to it), the rest as a
// section of its own. A rejection, or a link closed already, fails its holders with the error until the next resolve; a
// link returned after the host closed is closed at once.
//
// Its `chord.resolve` root span (when the host records) is linked to trigger, the span of the hold that started it, which
// links back.
func (r *route) resolve(routed *routed, trigger telemetry.TelemetrySpan) {
	var span *chordtelemetry.OpenSpan
	baseContext := r.context
	if adapter := r.host.telemetry; !chordtelemetry.Untraced(adapter) {
		span = chordtelemetry.NewOpenSpan(adapter, "chord.resolve", telemetry.SpanAttributes{
			telemetry.Attr("chord.host", r.host.spanHost),
			telemetry.Attr("kind", r.kind),
			telemetry.Attr("address", chordtelemetry.Capped(routed.address.Key)),
		})
		if trigger != nil {
			span.Span().AddLink(telemetry.SpanLink{Context: trigger})
			trigger.AddLink(telemetry.SpanLink{Context: span.Span()})
		}
		routed.span = span.Span()
		baseContext = chordctx.WithTelemetry(baseContext, span.Span())
	}
	routed.resolving = true
	routed.stoppedDuring = false
	loop := r.host.loop()
	signal := parking.New()
	ctx := context.WithValue(baseContext, parking.Key, signal)
	loop.Lend(signal, func(abandoned bool) {
		var resolved ResolvedLink
		var err error
		if abandoned {
			// `resolve` ended its goroutine (runtime.Goexit) without returning: Pi's `resolve` that throws, the address's
			// holders fail with it.
			err = errHandlerGoexit
		} else {
			resolved, err = resolvePlugin(r.options.Resolve, routed.address, ctx)
		}
		signal.Return()
		loop.Run(func() {
			// A Goexit after the result was handled leaves nothing to do.
			if !abandoned || routed.resolving {
				r.resolved(routed, resolved, err, span)
			}
		})
	})
}

// resolvePlugin calls the app's `resolve`: plugin code, so a panic is the rejection, as a `throw` is.
func resolvePlugin(resolve func(contracts.Address, context.Context) (ResolvedLink, error), address contracts.Address, ctx context.Context) (resolved ResolvedLink, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			resolved, err = ResolvedLink{}, recoveredError(recovered)
		}
	}()
	return resolve(address, ctx)
}

// supersedable is a rejection of `resolve` that only reports a failure its resolver recorded and that a `retry` ends: the Chord node
// workers' crash that a start finds and the failure a failed address answers at once (`Workers.Retry` and a rollout clear that failure
// before they call `RouteHandle.Retry`). It is the error `resolve` returns in place of the error it carries: Unwrap is that error, which
// the route reports and fails the holders with as for any rejection, and Superseded reports whether the failure has ended since the
// resolver read it. The route asks it once, in the section that handles the rejection and only when a `retry` entered while the
// `resolve` ran, and nothing else of it. The interface is unexported: a type of another package satisfies it by its method names.
//
// Why a remembered retry cannot be lost or misapplied. The resolver ends its failure before it calls the route, so a retry the route
// saw (`retried`) was preceded by the end of the failure, and the answer, given later in the handling's section, is that it ended; a
// retry that reaches the route after that section finds no `resolve` running and takes the plain path. A resolver whose own failure
// the retry did not end (the application's start that failed, a call of the route's own `retry`) answers false, or is no supersedable.
type supersedable interface {
	error
	Unwrap() error
	Superseded() bool
}

// resolved is what `#resolve` does once `resolve` settled, in one section.
func (r *route) resolved(routed *routed, resolved ResolvedLink, err error, span *chordtelemetry.OpenSpan) {
	retried := routed.retried
	routed.retried = false
	routed.resolving = false
	routed.span = nil
	if err != nil {
		r.rejected(routed, err, retried, span)
		return
	}
	r.completed(routed, resolved, span)
}

// rejected handles a rejected resolve (ERNDL-1293, D120).
func (r *route) rejected(routed *routed, err error, retried bool, span *chordtelemetry.OpenSpan) {
	key := routed.address.Key
	// What a rejection that can be superseded carries is what is ended, reported and settled, as if `resolve` had returned it.
	rejection, ok := err.(supersedable) //nolint:errorlint // the error `resolve` returned itself, not one that wraps it
	if ok {
		err = rejection.Unwrap()
	}
	if r.host.closing() {
		resolveEnded(span, resolveEnd{kind: "failed", err: err})
		return
	}
	if routed.suspended {
		resolveEnded(span, resolveEnd{kind: "refused", err: err})
		routed.path.unreachable(suspendedError(routed))
		return
	}
	if routed.stoppedDuring {
		resolveEnded(span, resolveEnd{kind: "refused", err: err})
		if !r.forgetIfUnused(routed) {
			r.resolveIfHeld(routed)
		}
		return
	}
	resolveEnded(span, resolveEnd{kind: "failed", err: err})
	// Settled before the report: an `onError` that suspends the address (a circuit breaker) acts on the settled
	// address, and nothing of this resolve tells its holders anything after it.
	r.settle(routed, data.AsChordError(err, key))
	r.host.report(HostError{Kind: ErrResolveFailed, Address: key, Error: err})
	// A retry that entered while the resolve ran is gone with the rejection (route.ts #resolveIfHeld :237), unless the rejection
	// reports a failure that retry ended: it follows the rejection then, as a retry after the rejection was handled would.
	if retried && ok && !routed.suspended && rejection.Superseded() {
		routed.failure = nil
		r.resolveIfHeld(routed)
	}
}

// completed handles a resolve that returned a link (ERNDL-1293, D131).
func (r *route) completed(routed *routed, resolved ResolvedLink, span *chordtelemetry.OpenSpan) {
	if resolved.Settled != nil {
		defer resolved.Settled()
	}
	key := routed.address.Key
	if r.host.closing() || routed.suspended || (routed.stoppedDuring && !routed.path.held()) {
		resolveEnded(span, resolveEnd{kind: "refused"})
		if resolved.Refused != nil {
			resolved.Refused()
		}
		resolved.Link.Close()
		if r.host.closing() {
			return
		}
		// `Refused` or the link's close listener may have lifted the suspension (a `retry` resolving again) or released
		// the last holder, which forgets this record and its suspension (a hold made then has a record of its own):
		// only a record still suspended has holders to tell; an unheld one with nothing under way goes.
		if routed.suspended {
			routed.path.unreachable(suspendedError(routed))
		} else {
			r.forgetIfUnused(routed)
		}
		return
	}
	made := r.host.routeLink(resolved.Link, routeLinkOptions{
		principal: resolved.Principal, trusted: resolved.Trusted, codec: resolved.Codec, limits: resolved.Limits, opened: resolved.Opened,
	}, r.context)
	if !made.open() {
		closed := data.NewChordError(data.ChordErrorInit{
			Code: data.CodeUnavailable, Message: key + ": the link closed before its handshake",
		}, nil)
		resolveEnded(span, resolveEnd{kind: "failed", err: closed})
		r.settle(routed, closed)
		return
	}
	resolveEnded(span, resolveEnd{kind: "linked"})
	routed.failure = nil
	// A peer that greeted first had its `hello` handled while the link was made, before it was registered here.
	r.links[made] = &routeLinkEntry{routed: routed, greeted: made.greeted()}
	routed.path.connected(made)
}

type resolveEnd struct {
	kind string
	err  error
}

// resolveEnded: a resolve's span ends with end as its outcome: a failure with error status, a refused rejection's error kept.
func resolveEnded(span *chordtelemetry.OpenSpan, end resolveEnd) {
	if span == nil {
		return
	}
	if end.kind == "failed" {
		chordtelemetry.SpanFailed(span.Span(), "resolve_failed", end.err)
	} else if end.kind == "refused" && end.err != nil {
		span.Span().SetAttributes(telemetry.SpanAttributes{telemetry.Attr("error", chordtelemetry.SpanMessage(end.err))})
	}
	span.SetOutcome(end.kind)
}

// settle: a resolve failed with err (its address not suspended): its holders fail `failed { waiting }` with it (they
// stay on its path for its next link), or the address goes when nobody holds it any more.
func (r *route) settle(routed *routed, err *data.ChordError) {
	if r.forgetIfUnused(routed) {
		return
	}
	routed.failure = err
	routed.path.unreachable(err)
}

// suspendedError is the failure holders of a suspended address see.
func suspendedError(routed *routed) *data.ChordError {
	return data.NewChordError(data.ChordErrorInit{Code: data.CodeUnavailable, Message: routed.address.Key + ": suspended"}, nil)
}
