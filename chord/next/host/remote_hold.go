package host

import (
	"context"
	"fmt"
	"slices"

	"github.com/MichaelKinsy/PiG/chord"
	chordctx "github.com/MichaelKinsy/PiG/chord/context"
	"github.com/MichaelKinsy/PiG/chord/delta"
	"github.com/MichaelKinsy/PiG/chord/next/contracts"
	"github.com/MichaelKinsy/PiG/chord/next/data"
	"github.com/MichaelKinsy/PiG/chord/next/link"
	"github.com/MichaelKinsy/PiG/chord/next/state"
	"github.com/MichaelKinsy/PiG/telemetry"
)

// Ports packages/chord/src/remote/hold.ts. A hold arriving on a link and served here (§7, §22, W1): where it goes
// once the host published (waiting in the unbound index until then), why it is unbound (refused: kept in the index while
// it waits for a name, dependency model §1), the object it keeps, the notices of its object's failures and new attempts,
// the snapshot and subscription taken in one synchronous step when a slot of the window is free, and the ops of its
// members per batch (sent at once, or pending while the window is full), each member with its own Delta encoder.
//
// Every method runs inside a section of the host's loop, as Pi's methods run in the event loop; `call` is the one
// blocking method (Pi's promise) and is called off the loop.

// holdRequest is what a `hold` message asks for. Whom it acts for is not part of it: a host takes that from the message
// once, as its link allows (providerSide), and names it again only on a route link (actingFor). Its Chain and Limit are the
// ones this host honours, sent on as they are when it relays the hold.
type holdRequest struct {
	Type        string
	Version     int
	Fingerprint string
	Params      link.Part
	Address     link.WireAddress
	Chain       []string
	Limit       link.Optional[int]
	// Trace is the carrier of the caller's span (absent: none).
	Trace map[string]string
	// TraceOrder is the order of Trace's keys as it arrived (a relay sends the carrier on as it came).
	TraceOrder []string
	// Follows is the follow set carried when relayed (ERNDL-1242).
	Follows *link.FollowSet
}

// holdFollowed is a state member a bound hold follows: its index in the bound version, its source and subscription (which
// feeds this record), its own encoder (R1, path interning) and the ops waiting for a slot of the window.
type holdFollowed struct {
	index      int
	source     state.DeriveSource
	subscriber *followedSubscriber
	encoder    *delta.Encoder
	pending    delta.PendingOps
}

type holdFollows struct {
	set   link.FollowSet
	names []string
	named map[string]bool
	fresh map[*holdFollowed]int
}

// followedSubscriber feeds one followed member's calls into its hold's batch.
type followedSubscriber struct {
	hold     *hold
	followed *holdFollowed
}

type holdStateKind int

const (
	// holdUnplaced: in the unbound index until the host's publication places it.
	holdUnplaced holdStateKind = iota
	// holdPending: until its object is live (the activation, parking and retries; told: the failure its consumer was told, so
	// the next attempt is announced with `loading`).
	holdPending
	// holdBinding: its object is live and its `bound` waits for a slot.
	holdBinding
	// holdBound: with the object's variant and the members it follows.
	holdBound
	// holdRefused: refused where it arrived, with cause: `waiting` (not served here, another version, placed elsewhere by
	// the provider's code) in the unbound index until a publication wakes it; `broken` (invalid params, a cycle, a route
	// that refused, a part past the limits) until a `retry` restarts it.
	holdRefused
	holdReleased
)

// holdState is where a hold stands; only the fields of its kind are set (Pi's discriminated union).
type holdState struct {
	kind    holdStateKind
	request holdRequest
	cause   data.FailureCause
	// told is the failure a pending hold's consumer was told.
	told    *data.ChordError
	version *contracts.VersionData
	members *contracts.MembersData
	// names are the bound version's granted member names, which the wire's indexes point into.
	names contracts.MemberNames
	// instance is the attempt a bound hold was bound to: it follows it on while it still changes (a restart's open old attempt).
	instance any
	// followed are the members it follows, in the order they were subscribed.
	followed []*holdFollowed
}

// boundNames is what calls need of a binding: its variant's data at the hold's version and the names the wire's indexes
// point into. Only contract data: kept after an unbind, it keeps no instance and no source.
type boundNames struct {
	members *contracts.MembersData
	names   contracts.MemberNames
}

// holdDecoding is what a call is decoded by: the names of a binding (bound set: while the hold rebinds after a `loading`
// its object's gate takes the call by name, design §22), or the failure its consumer was told (refused set: the call is
// refused with it: sent before the consumer learnt of the failure, its indexes are of a binding that is gone).
type holdDecoding struct {
	bound   *boundNames
	refused *data.ChordError
}

// holdFence is a binding fence (design §22): until its consumer acknowledged the `bound` numbered until (this host's own
// message number), a call it sends was made before it applied that `bound`, so it is decoded by before.
type holdFence struct {
	until  int
	before *holdDecoding
}

// hold is one hold served here: a reference to its object acting as its caller (the hold's principal). While pending, each
// failure of its object is sent as `failed` (with the rest of its backoff window) and the next attempt as `loading`; a
// hold that cannot be taken holds nothing: `failed { waiting }` (not served, another version) until a publication re-runs
// its start, `failed { broken }` (invalid params, a cycle) until a `retry` does. Once live it binds when its link's window
// has a slot, then sends a part per batch that changed its members (or keeps their ops pending while the window is full),
// and `gone` when its object ends. It counts as one of the host's references from its arrival to its end, bound or not.
type hold struct {
	id int
	// from is whom the hold acts for: its calls run as it, with its origin's incarnation.
	from caller
	// limits are the limits per part of its params and its calls' arguments: its link's, the decoded one smaller when
	// stamped (Q2).
	limits   link.Limits
	provider *providerSide
	state    holdState
	// request is what it asks for (its params owned), once it started: it is placed again after a reload left it unbound.
	request *holdRequest
	// object is the held object, from its binding until the hold is released.
	object *chordObject
	// latest is what decodes a call of a consumer that applied everything sent so far: the names of the last `bound`, or the
	// failure it was told since; nil before either.
	latest *holdDecoding
	// fences is one fence per `bound` its consumer has not acknowledged, oldest first: A, B, C sent before the first `ack`
	// are two fences, and a call sent between B's and C's application is decoded by B's names. Each goes with the `ack` of
	// its `bound` (`acknowledged`).
	fences []holdFence
	// changes are the members the current batch changed, with their ops, in order.
	changes []heldChange
	// failures are the members that failed since the last message that carried this hold.
	failures []link.FailedMember
	// retired are the members whose document was retired since the last message that carried this hold (ORed while it
	// waits).
	retired     []int
	touchedFlag bool
	// counted is whether the hold counts as one of the host's references (`host.activity`): from its arrival until it ends.
	counted bool
	// taps are its binding's taps on its instance's event members: their events go into the event flush's message; none
	// for a variant without event members, and once its object no longer shows it live (state may still follow its
	// instance then).
	taps []heldTap
	// follows tracks what its consumer follows (ERNDL-1242).
	follows holdFollows
}

// heldTap is a tap of a bound hold on one event member's node.
type heldTap struct {
	node *eventNode
	tap  *tap
}

type heldChange struct {
	followed *holdFollowed
	ops      []delta.Op
}

var (
	_ unboundRequest = (*hold)(nil)
	_ holder         = (*hold)(nil)
)

func newHold(id int, provider *providerSide, from caller, limits link.Limits, follows link.FollowSet) *hold {
	h := &hold{
		id: id, provider: provider, from: from, limits: limits,
		state:   holdState{kind: holdPending},
		retired: link.NoRetired,
		follows: holdFollows{set: follows},
		counted: true,
	}
	provider.link.host.count("references", 1)
	provider.link.host.metrics.UpDownCounter("chord.holds.active").Add(1, nil)
	return h
}

// dependent: a hold is declared by no object on this host.
func (*hold) dependent() *chordObject { return nil }

// caller is whom the hold acts for.
func (h *hold) caller() caller { return h.from }

// listed: presence lists show every hold.
func (h *hold) listed() bool { return true }

// bound is whether the hold is bound: its members' changes are sent.
func (h *hold) bound() bool { return h.state.kind == holdBound }

// callable is whether calls on it reach its object: bound, or by the names it was bound with while it rebinds (after a
// `loading` unbind: its fresh `bound` not sent yet).
func (h *hold) callable() bool {
	decoding := h.decoding()
	return decoding != nil && decoding.bound != nil
}

// refusal is what a call it does not take is refused with: the failure its consumer was told (the call crossed that
// `failed` on the wire, and its consumer shows that cause), else `not_ready` (not bound yet).
func (h *hold) refusal() *data.ChordError {
	if h.state.kind == holdRefused {
		return h.state.cause.Error
	}
	if decoding := h.decoding(); decoding != nil && decoding.refused != nil {
		return decoding.refused
	}
	return data.NewChordError(data.ChordErrorInit{Code: data.CodeNotReady, Message: fmt.Sprintf("hold %d: not bound yet", h.id)}, nil)
}

// decoding is what a call arriving now is decoded by: what its consumer had applied when it sent it, which is what the
// oldest `bound` it has not acknowledged replaced (another variant's indexes name other methods), else the latest.
func (h *hold) decoding() *holdDecoding {
	fences := h.acknowledge()
	if len(fences) > 0 {
		return fences[0].before
	}
	return h.latest
}

// acknowledged is whether its consumer acknowledged one of this host's own messages so that no fence is left: the fences
// that `ack` ends go (and what they keep: a binding's names, a failure). Its provider side asks it no more until it is
// fenced again.
func (h *hold) acknowledged() bool { return len(h.acknowledge()) == 0 }

// acknowledge drops the fences its consumer acknowledged (acks arrive in order: they are the first ones) and returns the
// rest: a hold keeps one fence per `bound` not acknowledged yet, never one per rebinding of its life.
func (h *hold) acknowledge() []holdFence {
	for len(h.fences) > 0 && h.provider.acknowledged(h.fences[0].until) {
		h.fences[0] = holdFence{}
		h.fences = h.fences[1:]
	}
	return h.fences
}

// contract is its consumer's contract version and fingerprint (its request's): the provider binds them or it waits.
func (h *hold) contract() contractRef {
	return contractRef{version: h.request.Version, fingerprint: h.request.Fingerprint}
}

// principal is whom it acts for (the unbound index's revocation).
func (h *hold) principal() data.Principal { return h.from.principal }

// unbound is whether the hold holds no object: before the publication, or refused (revocation ends it, §4).
func (h *hold) unbound() bool { return h.object == nil && h.state.kind != holdReleased }

// start admits the hold: before the host's publication it waits in the unbound index, placed by the publication. Then its
// params within the link's part limit (`too_large/part`), then relayed (it is replaced by a relayed hold), or served here,
// its params opened and parsed (a malformed part is a protocol error), its object taken and followed (`moved`) in the turn
// it arrived. A hold that cannot be served here waits refused (refuse).
func (h *hold) start(request holdRequest) {
	hl := h.provider.link
	host := hl.host
	if !host.published() {
		h.state = holdState{kind: holdUnplaced, request: owned(request)}
		host.index(request.Type, h, nil)
		return
	}
	var served Serving
	var failure error
	handled := false
	func() {
		if oversize := link.Oversized(request.Params, hl.limits.Part); oversize != nil {
			failure = oversize
			return
		}
		placed, err := host.place(request, hl, h.from, hl.context)
		if err != nil {
			failure = err
			return
		}
		if placed.kind == placedPath {
			// Counted where it is served: a relayed hold is not this host's reference.
			h.drop()
			relayed := request
			if h.follows.set.N > 0 || len(h.follows.set.Members) > 0 {
				setCopy := h.follows.set
				relayed.Follows = &setCopy
			}
			newRelayedHold(h.id, h.provider, relayed, h.from, placed.path).start()
			handled = true
			return
		}
		var params any
		opened, err := hl.openPart(request.Params, h.limits, hl.context)
		if err == nil {
			params, err = link.ParsePart(opened)
		}
		if err != nil {
			// Past its limits: the hold's `too_large/part`. No JSON: a protocol error, reported, and the link closes.
			if _, tooLarge := data.IsChordErrorCode(err, data.CodeTooLarge); tooLarge {
				failure = err
				return
			}
			host.report(HostError{Kind: ErrProtocolError, Error: err})
			hl.close()
			handled = true
			return
		}
		served, err = host.serving(request, params, h.from.principal, hl.context)
		if err != nil {
			failure = err
		}
	}()
	if handled {
		return
	}
	if failure != nil {
		h.refuse(request, data.FailureCause{Kind: data.FailureBroken, Error: data.AsChordError(failure, request.Type)})
		return
	}
	if served.Kind == ServingWaiting {
		h.refuse(request, served.Cause)
		return
	}
	if len(h.follows.set.Members) > 0 {
		v, err := contracts.VersionAt(served.Object.served.contract, request.Version)
		if err != nil {
			h.protocolError(fmt.Sprintf("follows %v", h.follows.set.Members))
			return
		}
		names, named, ok := followedNamesFor(v, h.follows.set.Members)
		if !ok {
			h.protocolError(fmt.Sprintf("follows %v", h.follows.set.Members))
			return
		}
		h.follows.names = names
		h.follows.named = named
	}
	own := owned(request)
	h.request = &own
	h.object = served.Object
	h.object.hold(h)
	h.moved()
}

// wake: woken by the unbound index (out of it already): before the publication, placed now; refused `waiting`, its start
// runs again, announced with `loading` (then `bound` or `failed`).
func (h *hold) wake() {
	switch h.state.kind {
	case holdUnplaced:
		request := h.state.request
		h.state = holdState{kind: holdPending}
		h.start(request)
	case holdRefused:
		h.restart(h.state.request)
	}
}

// moved: the object's state changed, or the hold took it: a pending hold binds once its object shows it live (when a slot is
// free), sends each failure, and announces the attempt after a failure with `loading`. A bound hold (or one whose `bound` waits
// for a slot) whose object no longer shows it live goes back to pending (slice 7b §6).
func (h *hold) moved() {
	current := h.state
	object := h.object
	if object == nil {
		return
	}
	if current.kind == holdBound || current.kind == holdBinding {
		shown := h.shown(object)
		if shown.Kind == RefStateLive {
			return
		}
		// Its instance still changes (a live failure's admitted commits, a restart's old attempt draining): its state follows
		// it on until it stopped (decision "References are the only indirection"); its events stop now, as a reference's do:
		// a binding not shown live gets no event (decision "Events: fire-and-forget members").
		if current.kind == holdBound && object.attachable() == current.instance {
			h.untap()
			return
		}
		var cause *data.FailureCause
		if shown.Kind == RefStateFailed {
			cause = &shown.Cause
		}
		h.unbind(cause, object)
	}
	h.pending(object)
}

// shown is what its object shows to its version and fingerprint: `live` also while a restart's open old attempt binds them
// (decision "Reload restarts every affected object", rule 5).
func (h *hold) shown(object *chordObject) *RefState {
	consumer := h.contract()
	return object.stateFor(consumer.version, consumer.fingerprint)
}

// memberFailed: member followed failed with err: its failure waits to be sent, replacing one still waiting.
func (h *hold) memberFailed(member *holdFollowed, err error) {
	member.pending.Take()
	failure := link.FailedMember{Member: member.index, Error: wireError(err)}
	at := slices.IndexFunc(h.failures, func(f link.FailedMember) bool { return f.Member == member.index })
	// A new list when one is replaced (rare): a list handed to an entry is never written to.
	if at == -1 {
		h.failures = append(h.failures, failure)
	} else {
		replaced := slices.Clone(h.failures)
		replaced[at] = failure
		h.failures = replaced
	}
}

// memberHealed: member index has a value again: a failure of it still waiting to be sent (rare) is not sent.
func (h *hold) memberHealed(index int) {
	if len(h.failures) > 0 {
		h.failures = slices.DeleteFunc(slices.Clone(h.failures), func(f link.FailedMember) bool { return f.Member == index })
	}
}

// unbind: its object no longer shows it live (a restart, a live failure): no longer subscribed or waiting for a slot,
// pending again. With err (a failure, sent by `pending`, which a consumer applies to a bound hold as a rebinding too, model
// §5) its calls in flight are rejected. Without (`loading`, which tells the consumer it rebinds) they stay, and calls by the
// names it was bound with keep arriving (sent before its consumer learnt of the `loading`): each gets exactly one answer from
// what it waits on, the instance it already runs on (its result, or `released` at the seal) or its object's gate (the new
// instance's result, its failure, `park_timeout`, its end), design §22.
func (h *hold) unbind(cause *data.FailureCause, object *chordObject) {
	if h.state.kind == holdBound {
		h.stopFollowing(&h.state)
	}
	h.changes = nil
	h.failures = nil
	h.retired = link.NoRetired
	h.touchedFlag = false
	if cause != nil {
		refusal := cause.Error
		if cause.Kind == data.FailureDenied {
			refusal = revoked(object.label(), refusal)
		}
		h.provider.unbound(h, refusal)
		h.state = holdState{kind: holdPending}
		return
	}
	h.provider.unbind(h)
	h.state = holdState{kind: holdPending}
	h.provider.send(&link.LoadingMessage{Hold: h.id})
}

// retry handles a `retry` message with Hops left of its budget: the object is asked for an attempt now (it ignores this
// unless failed; parked, it passes it on, to other hosts with one hop less); a refused hold is started again (a route's
// `authorize` may admit it now).
func (h *hold) retry(message *link.RetryMessage) {
	if h.state.kind != holdRefused {
		if h.object != nil {
			h.object.retry(newRetryWalk(message.Hops-1), nil)
		}
		return
	}
	if h.state.cause.Kind == data.FailureWaiting {
		h.provider.link.host.unindex(h.state.request.Type, h)
	}
	h.restart(h.state.request)
}

// pending is the pending hold's part of `moved`: binds once live, sends each failure, announces the next attempt.
func (h *hold) pending(object *chordObject) {
	current := h.state
	if current.kind != holdPending {
		return
	}
	shown := h.shown(object)
	switch shown.Kind {
	case RefStateLive:
		if !object.hydratedFor(h.contract().version) {
			return
		}
		h.state = holdState{kind: holdBinding}
		h.provider.bind(h, h.provider.link.context)
	case RefStateFailed:
		// Each failure and each new cause (a parked object's blocker changed) is a message of its own.
		message := &link.FailedMessage{
			Hold:  h.id,
			Cause: link.WireCause{Kind: string(shown.Cause.Kind), Error: wireError(shown.Cause.Error)},
		}
		if shown.RetryAt != nil {
			message.RetryIn = link.Some(int(max(0, *shown.RetryAt-h.provider.link.host.loop().Now())))
		}
		h.provider.send(message)
		// Told a failure, its consumer rejects what it still waits on: calls by the old names are not taken any more. One that
		// still arrives was sent before its consumer learnt of the failure; for a denial that is access withdrawn under the
		// call (`forbidden/revoked`), whether it had reached this host or not.
		refusal := shown.Cause.Error
		if shown.Cause.Kind == data.FailureDenied {
			refusal = revoked(object.label(), refusal)
		}
		h.latest = &holdDecoding{refused: refusal}
		h.state = holdState{kind: holdPending, told: shown.Cause.Error}
	case RefStateLoading:
		if current.told != nil {
			h.provider.send(&link.LoadingMessage{Hold: h.id})
			h.state = holdState{kind: holdPending}
		}
	}
}

// restart starts a refused hold again, announced with `loading`.
func (h *hold) restart(request holdRequest) {
	h.state = holdState{kind: holdPending}
	h.provider.send(&link.LoadingMessage{Hold: h.id})
	h.start(request)
}

// call calls a method of the held object as the hold's caller, started inside the section that dispatches the call (in
// message order, as Pi's synchronous start of the handler); the result settles in a later section.
func (h *hold) call(method string, args any, ctx context.Context, parent telemetry.TelemetrySpan) *parkedCallResult {
	if h.object == nil {
		result := newParkedCallResult()
		result.settle(nil, data.NewChordError(data.ChordErrorInit{Code: data.CodeReleased, Message: "hold released"}, nil))
		return result
	}
	return h.object.callAs(method, args, ctx, parent, h.from, h.contract().version)
}

// method is the method at index of the bound variant and whether its result carries byte segments (its schema has a
// `bytes()` leaf). It fails on an index outside the variant (a protocol error); a hold that is not callable has none.
func (h *hold) method(index int) (name string, resultBytes bool, err error) {
	decoding := h.decoding()
	if decoding != nil && decoding.bound != nil {
		bound := decoding.bound
		if index >= 0 && index < len(bound.names.Methods) {
			name = bound.names.Methods[index]
			return name, bound.members.Methods.Value(name).Result.Bytes, nil
		}
	}
	return "", false, fmt.Errorf("hold %d: no method %d", h.id, index)
}

// boundEntry is the hold's binding, sent when a slot is free. The snapshot of every member, as a value or failed, and the
// subscription are taken in this synchronous step (race 2), so each member's next ops continue exactly from it, and its
// event members are tapped from the counter value now: it gets only what is emitted after its `bound`. Names travel as
// indexes into the bound version (2b). Counts one encode (`chord.link.encodes`).
func (h *hold) boundEntry(ctx context.Context) link.BoundEntry {
	object := h.object
	// It binds the instance its object shows it (`shown` live): the live one, or a restart's open old attempt; the object
	// tells its holds at that attempt's seal (`moved`), so a hold waiting for a slot never binds it later.
	instance := object.instance().(*attempt)
	granted := instance.grantedSet()
	bound := h.bindTo(instance)
	var snapshot []link.BoundMember
	var failures []link.FailedMember
	var oversized map[*holdFollowed]struct{}
	version := h.contract().version
	at := bound.version
	for index, member := range bound.names.State {
		followedMember := at.Followed[member]
		if followedMember && !h.follows.named[member] {
			continue
		}
		source := h.sourceOf(object, member)
		var followed *holdFollowed
		if followedMember {
			followed = h.followMember(bound, index, source)
		}
		var value delta.JsonValue
		if followed != nil {
			start := startOfSource(source)
			if start.Kind == state.StartNone {
				h.markFresh(followed)
				continue
			}
			if start.Kind == state.StartFailed {
				failures = append(failures, link.FailedMember{Member: index, Error: wireError(start.Error)})
				continue
			}
			value = start.Value
		} else {
			var err error
			value, err = source.Value()
			if err != nil {
				failures = append(failures, link.FailedMember{Member: index, Error: wireError(err)})
				if _, ok := source.(state.SourceHandle); ok {
					h.followMember(bound, index, source)
				}
				continue
			}
		}
		part, err := h.encodePart(value, ctx)
		if err != nil {
			failures = append(failures, link.FailedMember{Member: index, Error: wireError(err)})
			if followed != nil {
				h.dropFollowed(followed)
				if oversized == nil {
					oversized = map[*holdFollowed]struct{}{}
				}
				oversized[followed] = struct{}{}
			}
			continue
		}
		snapshot = append(snapshot, link.BoundMember{Member: index, Value: part})
		if followed == nil {
			if _, ok := source.(state.SourceHandle); ok {
				h.followMember(bound, index, source)
			}
		}
	}
	if len(oversized) > 0 {
		kept := bound.followed[:0]
		for _, f := range bound.followed {
			if _, drop := oversized[f]; !drop {
				kept = append(kept, f)
			}
		}
		bound.followed = kept
	}
	// A variant without event members taps nothing (no cost per binding for contracts without events).
	if len(bound.names.Events) > 0 {
		h.tapEvents(bound, instance, version)
	}
	h.changes = nil
	h.failures = nil
	h.retired = link.NoRetired
	countEncode(ctx)
	entry := link.BoundEntry{Hold: h.id, Granted: contracts.GrantIndexes(instance.served.contract, version, granted), Members: snapshot, Failed: failures}
	if h.follows.set.N > 0 {
		entry.Follows = link.Some(h.follows.set.N)
	}
	return entry
}

func (h *hold) follow(members []int, n int) {
	set := link.FollowSet{Members: members, N: n}
	object := h.object
	if object == nil {
		h.follows.set = set
		h.follows.names = nil
		h.follows.named = nil
		return
	}
	v, err := contracts.VersionAt(object.served.contract, h.contract().version)
	if err != nil {
		h.protocolError(fmt.Sprintf("follows %v", members))
		return
	}
	names, named, ok := followedNamesFor(v, members)
	if !ok {
		h.protocolError(fmt.Sprintf("follows %v", members))
		return
	}
	beforeNames := h.follows.names
	beforeNamed := h.follows.named
	h.follows.set = set
	h.follows.names = names
	h.follows.named = named
	for _, member := range beforeNames {
		if !named[member] {
			object.memberFollowed(member, false)
		}
	}
	for _, member := range names {
		if !beforeNamed[member] {
			object.memberFollowed(member, true)
		}
	}
	if h.state.kind == holdBound {
		h.refollow(&h.state, object)
	}
}

func (h *hold) refollow(bound *holdState, object *chordObject) {
	at := bound.version
	names := bound.names.State
	named := h.follows.named
	var kept []*holdFollowed
	subscribed := map[int]bool{}
	var stopped map[int]bool
	for _, followed := range bound.followed {
		member := names[followed.index]
		if !at.Followed[member] || named[member] {
			kept = append(kept, followed)
			subscribed[followed.index] = true
			continue
		}
		h.dropFollowed(followed)
		if stopped == nil {
			stopped = map[int]bool{}
		}
		stopped[followed.index] = true
	}
	if len(stopped) > 0 {
		bound.followed = kept
		if len(h.retired) > 0 {
			var nextRetired []int
			for _, idx := range h.retired {
				if !stopped[idx] {
					nextRetired = append(nextRetired, idx)
				}
			}
			if len(nextRetired) == 0 {
				h.retired = link.NoRetired
			} else {
				h.retired = nextRetired
			}
		}
	}
	hl := h.provider.link
	_ = hl.host.batch.Within(func() error {
		for index, member := range names {
			if !named[member] || subscribed[index] {
				continue
			}
			h.startFollowing(bound, index, h.sourceOf(object, member))
		}
		return nil
	}, hl.context)
}

func (h *hold) protocolError(what string) {
	hl := h.provider.link
	hl.host.report(HostError{Kind: ErrProtocolError, Error: fmt.Errorf("hold %d: %s: no followed member", h.id, what)})
	hl.close()
}

func (h *hold) sourceOf(object *chordObject, member string) state.DeriveSource {
	version := h.contract().version
	if version == object.served.contract.Version {
		list, err := object.stateMembers()
		if err != nil {
			panic(err)
		}
		for _, m := range list {
			if m.name == member {
				return m.source
			}
		}
		panic("hold: missing state member " + member)
	}
	src, err := object.liveMember(member, version)
	if err != nil {
		panic(err)
	}
	return src
}

func (h *hold) startFollowing(bound *holdState, index int, source state.DeriveSource) {
	followed := h.followMember(bound, index, source)
	h.markFresh(followed)
	start := startOfSource(source)
	switch start.Kind {
	case state.StartValue:
		followed.subscriber.Advance(chord.WatchCall[delta.JsonValue]{
			Kind:  chord.WatchCallValue,
			Value: start.Value,
			Ops:   []delta.Op{{"r", start.Value}},
		}, h.provider.link.context)
	case state.StartFailed:
		followed.subscriber.Advance(chord.WatchCall[delta.JsonValue]{
			Kind:  chord.WatchCallFailed,
			Error: start.Error,
		}, h.provider.link.context)
	}
}

func (h *hold) dropFollowed(followed *holdFollowed) {
	if handle, ok := followed.source.(state.SourceHandle); ok {
		handle.Unsubscribe(followed.subscriber)
	}
	delete(h.follows.fresh, followed)
	h.memberHealed(followed.index)
}

func (h *hold) markFresh(followed *holdFollowed) {
	if h.follows.fresh == nil {
		h.follows.fresh = map[*holdFollowed]int{}
	}
	h.follows.fresh[followed] = h.follows.set.N
}

func startOfSource(source state.DeriveSource) state.WatchStart {
	if handle, ok := source.(state.SourceHandle); ok {
		return handle.Start()
	}
	v, err := source.Value()
	if err != nil {
		return state.WatchStart{Kind: state.StartFailed, Error: err}
	}
	return state.WatchStart{Kind: state.StartValue, Value: v}
}

func followedNamesFor(version *contracts.VersionData, indexes []int) ([]string, map[string]bool, bool) {
	if len(indexes) == 0 {
		return nil, nil, true
	}
	names := contracts.SortedState(version)
	named := map[string]bool{}
	var list []string
	for _, index := range indexes {
		if index < 0 || index >= len(names) {
			return nil, nil, false
		}
		member := names[index]
		if !version.Followed[member] {
			return nil, nil, false
		}
		if !named[member] {
			named[member] = true
			list = append(list, member)
		}
	}
	return list, named, true
}

// encodePart is a member value as a part of its link, within its limits.
func (h *hold) encodePart(value delta.JsonValue, ctx context.Context) (link.Part, error) {
	text, err := link.JsonPart(value)
	if err != nil {
		return nil, err
	}
	return h.provider.link.part(string(text), ctx), nil
}

// entry is this batch's entry of the `state` message: the members it changed with their ops, each encoded once with its
// member's encoder, and the members that failed; resets both. Counts one encode per hold (`chord.link.encodes`).
func (h *hold) entry(ctx context.Context) link.StateEntry {
	var members []link.StateMember
	for _, change := range h.take() {
		members = append(members, link.StateMember{Member: change.followed.index, Ops: h.encodeOps(change.followed, change.ops, ctx)})
	}
	return h.entryOf(members, ctx)
}

func (h *hold) encodeOps(member *holdFollowed, ops []delta.Op, ctx context.Context) link.Part {
	wire, err := member.encoder.Encode(ops)
	if err != nil {
		panic(err)
	}
	text, err := link.JsonPart(wire)
	if err != nil {
		panic(err)
	}
	return h.provider.link.part(string(text), ctx)
}

// queue: the window is full: this batch's ops join the members' pending queues (raw, never mutated).
func (h *hold) queue() {
	for _, change := range h.take() {
		change.followed.pending.Push(change.ops)
	}
}

// pendingEntry is the entry of a freed slot's `state` message: each member's pending ops encoded once, or `[["r", value]]`
// after an overflow, all reflecting the latest commit; and the members that failed meanwhile. Counts one encode per hold.
func (h *hold) pendingEntry(ctx context.Context) link.StateEntry {
	var members []link.StateMember
	// Only a bound hold has pending ops.
	for _, member := range h.state.followed {
		if member.pending.Size() == 0 {
			continue
		}
		taken := member.pending.Take()
		ops := taken.Ops
		if taken.Replace {
			value, _ := member.source.Value()
			ops = []delta.Op{{"r", value}}
		}
		if len(ops) > 0 {
			members = append(members, link.StateMember{Member: member.index, Ops: h.encodeOps(member, ops, ctx)})
		}
	}
	return h.entryOf(members, ctx)
}

// release: the consumer released the hold, or its link closed: its waits stop and its object loses this reference.
func (h *hold) release() {
	h.drop()
	if h.object != nil {
		h.object.unhold(h)
	}
	h.object = nil
}

// drop ends the hold without releasing its object (the host closes and ends its objects itself).
func (h *hold) drop() {
	host := h.provider.link.host
	switch {
	case h.state.kind == holdBound:
		h.stopFollowing(&h.state)
	case h.state.kind == holdUnplaced || (h.state.kind == holdRefused && h.state.cause.Kind == data.FailureWaiting):
		host.unindex(h.state.request.Type, h)
	}
	h.state = holdState{kind: holdReleased}
	if h.counted {
		host.count("references", -1)
		host.metrics.UpDownCounter("chord.holds.active").Add(-1, nil)
	}
	h.counted = false
}

// end: the object ended while held (revocation; a reload, slice 7b), or the hold was revoked (or its host closed) while it
// held no object: the hold sends `gone` with err.
func (h *hold) end(err *data.ChordError) {
	if h.state.kind == holdReleased {
		return
	}
	h.provider.forget(h, err)
	h.drop()
	h.object = nil
	h.provider.send(&link.GoneMessage{Hold: h.id, Error: wireError(err)})
}

// bindTo is the binding: its variant and names at the hold's version, with no member followed yet. What its consumer's calls
// were decoded by so far is fenced until it acknowledged this `bound`, the next of this host's own messages.
func (h *hold) bindTo(instance *attempt) *holdState {
	contract := instance.served.contract
	v, err := contracts.VersionAt(contract, h.contract().version)
	if err != nil {
		panic(err)
	}
	membersData := contracts.GrantedMembers(v, contracts.GrantedAt(contract, h.contract().version, instance.grantedSet()))
	names := contracts.MemberOrder(membersData)
	h.state = holdState{kind: holdBound, version: v, members: membersData, names: names, instance: instance}
	if h.latest != nil {
		h.fences = append(h.fences, holdFence{until: h.provider.nextOwn(), before: h.latest})
		h.provider.fenced(h)
	}
	h.latest = &holdDecoding{bound: &boundNames{members: membersData, names: names}}
	return &h.state
}

// retarget: a hold over a link follows its object's instances in `moved` (a fresh `bound` for a new one).
func (*hold) retarget() {}

// queriesChanged is a no-op: a hold over a link holds a remote object, which has no queries member (ERNDL-1290).
func (*hold) queriesChanged(QueriesChange) {}

// contractVersion implements holder.
func (h *hold) contractVersion() int { return h.contract().version }

// following: it moves nothing in `retarget`.
func (*hold) following() bool { return false }

// followedMembers implements holder (ERNDL-1242).
func (h *hold) followedMembers() []string { return h.follows.names }

// removed: its object left it (slice 7b §6): its type was removed (`not_served`) or its provider no longer binds the
// hold's version (`version`): no longer subscribed, its calls in flight rejected, it waits refused with removal.cause in
// the host's index (a publication starts it again) and the consumer is sent `failed`, which unbinds a bound hold.
func (h *hold) removed(r removal) {
	if h.state.kind == holdReleased || h.object == nil {
		return
	}
	if h.state.kind == holdBound {
		h.stopFollowing(&h.state)
	}
	h.changes = nil
	h.failures = nil
	h.retired = link.NoRetired
	h.touchedFlag = false
	h.provider.unbound(h, r.cause.Error)
	h.object = nil
	h.refuse(*h.request, r.cause)
}

// unfollow stops following every member of a bound hold.
func unfollow(bound *holdState) {
	for _, member := range bound.followed {
		if handle, ok := member.source.(state.SourceHandle); ok {
			handle.Unsubscribe(member.subscriber)
		}
	}
}

// stopFollowing stops following every member of a bound hold, and its event members.
func (h *hold) stopFollowing(bound *holdState) {
	unfollow(bound)
	h.untap()
}

// untap stops its event members (its state may still follow its instance).
func (h *hold) untap() {
	for _, tapped := range h.taps {
		tapped.node.untap(tapped.tap)
	}
	h.taps = nil
}

// tapEvents taps the event members of bound's variant (it has some) on instance at version, from the counter now.
func (h *hold) tapEvents(bound *holdState, instance *attempt, version int) {
	boundAt := h.provider.link.host.eventFlow.counter()
	var taps []heldTap
	for index, member := range bound.names.Events {
		node := instance.eventNode(member, version)
		if node == nil {
			continue
		}
		index := index
		t := &tap{boundAt: boundAt, deliver: func(entry *eventEntry, flush *eventFlush) {
			h.provider.queueEvent(h.id, index, entry, flush)
		}}
		node.tap(t)
		taps = append(taps, heldTap{node: node, tap: t})
	}
	h.taps = taps
}

// followMember follows member index from its snapshot on (a failed one too: it may recover in this hold).
func (h *hold) followMember(bound *holdState, index int, source state.DeriveSource) *holdFollowed {
	member := &holdFollowed{index: index, source: source, encoder: delta.NewEncoder()}
	member.subscriber = &followedSubscriber{hold: h, followed: member}
	if handle, ok := source.(state.SourceHandle); ok {
		handle.Subscribe(member.subscriber)
	}
	bound.followed = append(bound.followed, member)
	return member
}

// Advance feeds the member's call of this batch into its hold. Failures fold per member: a failure drops what was pending
// for it and replaces a failure not sent yet (one at most per member, however long the consumer stalls); the value after
// it (a root replacement) replaces the failure. A retirement waits for a value.
func (s *followedSubscriber) Advance(call chord.WatchCall[delta.JsonValue], _ context.Context) {
	h, member := s.hold, s.followed
	h.touch()
	if call.Kind == chord.WatchCallFailed {
		h.memberFailed(member, call.Error)
		return
	}
	h.memberHealed(member.index)
	// A retired derive's frame may carry no ops (rule 21): only the flag travels.
	if len(call.Ops) > 0 {
		h.changes = append(h.changes, heldChange{followed: member, ops: call.Ops})
	}
	// A new list per retirement (rare): the shared empty one is never written to.
	if call.Retired && !slices.Contains(h.retired, member.index) {
		h.retired = append(slices.Clone(h.retired), member.index)
	}
}

// End: the member's source ended with its object, which ends this hold.
func (*followedSubscriber) End(chord.WatchEnd) {}

// EndAfterDelivery: likewise.
func (*followedSubscriber) EndAfterDelivery() {}

// take takes the current batch's changes; the hold is untouched again.
func (h *hold) take() []heldChange {
	changes := h.changes
	h.changes = nil
	h.touchedFlag = false
	return changes
}

// entryOf is a state entry with members and the failures and retirements since the last one; counts one encode.
func (h *hold) entryOf(members []link.StateMember, ctx context.Context) link.StateEntry {
	failures := h.failures
	retired := h.retired
	h.failures = nil
	h.retired = link.NoRetired
	if len(retired) > 0 && len(failures) > 0 {
		// A failed member's retirement travels with its next value, never with its failure.
		failedAt := func(index int) bool {
			return slices.ContainsFunc(failures, func(f link.FailedMember) bool { return f.Member == index })
		}
		var kept, sent []int
		for _, index := range retired {
			if failedAt(index) {
				kept = append(kept, index)
			} else {
				sent = append(sent, index)
			}
		}
		if len(kept) > 0 {
			h.retired = kept
			retired = sent
			if retired == nil {
				retired = link.NoRetired
			}
		}
	}
	fresh := link.NoFresh
	if len(h.follows.fresh) > 0 {
		carried := make(map[int]bool, len(members)+len(failures))
		for _, m := range members {
			carried[m.Member] = true
		}
		for _, f := range failures {
			carried[f.Member] = true
		}
		var out []link.FreshMember
		for followed, n := range h.follows.fresh {
			if carried[followed.index] {
				out = append(out, link.FreshMember{Member: followed.index, N: n})
				delete(h.follows.fresh, followed)
			}
		}
		if len(out) > 0 {
			fresh = out
		}
	}
	countEncode(ctx)
	return link.StateEntry{Hold: h.id, Members: members, Failed: failures, Retired: retired, Fresh: fresh}
}

func (h *hold) touch() {
	if h.touchedFlag {
		return
	}
	h.touchedFlag = true
	h.provider.touched(h)
}

// refuse refuses the hold with cause, holding nothing: it keeps request, indexed under its type while `waiting` (a
// publication starts it again), for a `retry` otherwise.
func (h *hold) refuse(request holdRequest, cause data.FailureCause) {
	h.state = holdState{kind: holdRefused, request: owned(request), cause: cause}
	h.latest = &holdDecoding{refused: cause.Error}
	if cause.Kind == data.FailureWaiting {
		h.provider.link.host.index(request.Type, h, &cause)
	}
	h.provider.send(&link.FailedMessage{
		Hold:  h.id,
		Cause: link.WireCause{Kind: string(cause.Kind), Error: wireError(cause.Error)},
	})
}

func countEncode(ctx context.Context) {
	chordctx.Telemetry(ctx).Metrics().Counter("chord.link.encodes", telemetry.InstrumentOptions{}).Add(1, nil)
}

// wireError is the error as it crosses a link.
func wireError(err error) link.WireError { return link.WireErrorOf(err) }

// owned is request with its params owned, not a view of the message they came in (which the link's buffers may hold).
func owned(request holdRequest) holdRequest {
	if bytes, ok := request.Params.(link.Bytes); ok {
		request.Params = link.Bytes(slices.Clone(bytes))
	}
	return request
}

// actingFor is the fields of a `hold` message naming whom it acts for (from): sent only on a route link, whose child
// honours them (§4); none elsewhere.
func actingFor(hl *hostLink, from caller) (principal data.Principal, incarnation string) {
	if hl.role == linkRoleRoute && from.principal != nil {
		return from.principal, from.incarnation
	}
	return nil, ""
}
