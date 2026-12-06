package host

// Ports packages/chord/src/host/member-demand.ts (ERNDL-1242, design §11 "Followed members and demand").

import (
	"slices"

	"github.com/MichaelKinsy/PiG/chord/next/contracts"
	"github.com/MichaelKinsy/PiG/chord/next/state"
)

// demandOwner is the object whose demand MemberDemand counts.
type demandOwner interface {
	demandContract() *contracts.Contract
	demandAttempt() memberDemander
	holdersMoved()
	queueMicrotask(job func())
}

// memberDemander is an attempt as demand reaches it: it follows a member's source while its count is above 0.
type memberDemander interface {
	demand(member string, followed bool)
}

// demandInstance is the instance a holder hydrates from: its served contract and its members.
type demandInstance struct {
	contract     *contracts.Contract
	stateMembers *contracts.NamedMap[state.DeriveSource]
}

// memberDemand tracks the holders' demand of one object's followed members: made by the first holder that follows one
// or holds it at a version that has one of them plain; objects without followed members never make one.
type memberDemand struct {
	owner   demandOwner
	counts  map[string]int
	implied map[holder][]string
	waits   []state.SourceHandle
}

var _ state.Dependent = (*memberDemand)(nil)

func newMemberDemand(owner demandOwner) *memberDemand {
	return &memberDemand{
		owner:   owner,
		counts:  map[string]int{},
		implied: map[holder][]string{},
	}
}

// members returns the members demanded now, each once.
func (d *memberDemand) members() []string {
	if len(d.counts) == 0 {
		return nil
	}
	out := make([]string, 0, len(d.counts))
	for member := range d.counts {
		out = append(out, member)
	}
	return out
}

// followed records that a holder follows member now, or no longer.
func (d *memberDemand) followed(member string, isFollowed bool) {
	count := d.counts[member]
	if isFollowed {
		count++
	} else {
		count--
	}
	if count <= 0 {
		delete(d.counts, member)
		count = 0
	} else {
		d.counts[member] = count
	}
	if count == 0 || (count == 1 && isFollowed) {
		if attempt := d.owner.demandAttempt(); attempt != nil {
			attempt.demand(member, isFollowed)
		}
	}
}

// held counts what holder follows and what its version implies.
func (d *memberDemand) held(h holder) {
	for _, member := range h.followedMembers() {
		d.followed(member, true)
	}
	d.countImplied(h, impliedMembers(d.owner.demandContract(), h.contractVersion()))
}

// released removes what holder was counted for.
func (d *memberDemand) released(h holder) {
	for _, member := range h.followedMembers() {
		d.followed(member, false)
	}
	d.countImplied(h, nil)
}

// reloaded recounts each holder's implied members against the object's new contract.
func (d *memberDemand) reloaded(holders []holder) {
	for _, h := range holders {
		d.countImplied(h, impliedMembers(d.owner.demandContract(), h.contractVersion()))
	}
}

// hydratedFor reports whether a holder of version finds every member its version has plain on instance with a value or
// a failure; a member still without one is waited for, and holdersMoved is called when it gets its first outcome.
func (d *memberDemand) hydratedFor(version int, instance demandInstance) bool {
	hydrated := true
	for _, member := range impliedMembers(instance.contract, version) {
		src, ok := instance.stateMembers.Get(member)
		if !ok {
			continue
		}
		handle, ok := src.(state.SourceHandle)
		if !ok || handle.Start().Kind != state.StartNone {
			continue
		}
		hydrated = false
		if !slices.Contains(d.waits, handle) {
			d.waits = append(d.waits, handle)
			handle.DependentSet().Add(d)
		}
	}
	return hydrated
}

// Invalidate is a waited-for member changed (first outcome, ended, or paused): holders check again once the batch ends.
func (d *memberDemand) Invalidate() {
	d.endWaits()
	d.owner.queueMicrotask(func() { d.owner.holdersMoved() })
}

// SourceRetired is a no-op.
func (d *memberDemand) SourceRetired(map[state.Dependent]struct{}) {}

func (d *memberDemand) endWaits() {
	waits := d.waits
	if len(waits) == 0 {
		return
	}
	d.waits = nil
	for _, handle := range waits {
		handle.DependentSet().Delete(d)
	}
}

func (d *memberDemand) countImplied(h holder, members []string) {
	before := d.implied[h]
	if len(before) == 0 && len(members) == 0 {
		return
	}
	for _, member := range members {
		d.followed(member, true)
	}
	for _, member := range before {
		d.followed(member, false)
	}
	if len(members) == 0 {
		delete(d.implied, h)
	} else {
		d.implied[h] = members
	}
	if len(d.implied) == 0 {
		d.endWaits()
	}
}

// impliedMembers returns the followed members of contract's current version that version has as plain state members.
func impliedMembers(contract *contracts.Contract, version int) []string {
	current, err := contracts.CurrentVersion(contract)
	if err != nil || len(current.Followed) == 0 || version == current.Version {
		return nil
	}
	at, err := contracts.VersionAt(contract, version)
	if err != nil {
		return nil
	}
	var plain []string
	for member, isFollowed := range current.Followed {
		if !isFollowed || !at.Members.State.Has(member) || at.Followed[member] {
			continue
		}
		plain = append(plain, member)
	}
	return plain
}
