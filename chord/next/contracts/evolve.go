package contracts

import (
	"maps"
	"slices"
	"strconv"
)

// Ports packages/chord/src/contracts/evolve.ts (evolution: `evolve(previous, (e) => e...)` appends the next
// version of a history with structured edits, including D149 tick edits).

// Editor is the editor of one kind of contract.
type Editor interface {
	*RemoteEditor | *LocalEditor
}

// TickChange describes an update to an existing tick via ChangeTick: Label (non-nil replaces the label; nil keeps
// the current label) and Gives (non-nil replaces Gives; nil keeps the current Gives). Use Gives: []string{} to clear
// what a tick gives.
type TickChange struct {
	Label *MessageData
	Gives []string
}

// Evolve appends the next version (`previous.Version + 1`) with the edits edit makes; edit must return the editor it
// was given. Params, and whether a member is given by some tick, never change: a change to either is a new history
// base (slice 15 §1.1, D153). The previous contract is left untouched; snapshots of members no edit touched are
// shared with it.
func Evolve[E Editor](previous *Contract, edit func(E) E) (*Contract, error) {
	data, err := ContractDataOf(previous)
	if err != nil {
		return nil, err
	}
	d := newDraft(data)
	var editor E
	switch any(editor).(type) {
	case *RemoteEditor:
		if data.Kind != KindRemote {
			return nil, fail("%s: evolve with a remote editor needs a remote contract", data.Name)
		}
		editor = any(&RemoteEditor{d}).(E)
	case *LocalEditor:
		if data.Kind != KindLocal {
			return nil, fail("%s: evolve with a local editor needs a local contract", data.Name)
		}
		editor = any(&LocalEditor{d}).(E)
	}
	editErr := EditWith(editor, edit, d.path+": evolve")
	if d.err != nil {
		return nil, d.err
	}
	if editErr != nil {
		return nil, editErr
	}
	next, err := d.next()
	if err != nil {
		return nil, err
	}
	return CreateContract(next), nil
}

// EditWith runs edit on editor (contracts' and tables' rule): an edit returning anything but the editor it was given
// is an error (what names the call).
func EditWith[E comparable](editor E, edit func(E) E, what string) error {
	if edit(editor) != editor {
		return fail("%s must return the editor it was given", what)
	}
	return nil
}

// RemoteEditor edits a remote contract: member edits, its admission, and its ticks (D149).
type RemoteEditor struct{ d *draft }

// Admission replaces the schema of the admission's value (slice 14 §2.5), or gives the contract one.
func (e *RemoteEditor) Admission(schema Schema) *RemoteEditor {
	e.d.run(func() error { return e.d.setAdmission(schema) })
	return e
}

// State changes a state member's schema; ListOf(row) or WhileFollowed(schema) makes it followed, a bare schema plain.
func (e *RemoteEditor) State(member string, schema any) *RemoteEditor {
	e.d.run(func() error { return e.d.state(member, schema) })
	return e
}

// AddState adds a state member (Schema or *Followed).
func (e *RemoteEditor) AddState(member string, schema RemoteStateMember) *RemoteEditor {
	e.d.run(func() error { return e.d.addState(member, schema) })
	return e
}

// RemoveState removes a state member and removes it from every tick's gives.
func (e *RemoteEditor) RemoveState(member string) *RemoteEditor {
	e.d.run(func() error { return e.d.removeState(member) })
	return e
}

// AddMethod adds a method (args, result).
func (e *RemoteEditor) AddMethod(member string, args, result Schema) *RemoteEditor {
	e.d.run(func() error { return e.d.addMethod(member, NewMethod(args, result)) })
	return e
}

// Args changes the arguments of a method.
func (e *RemoteEditor) Args(member string, args Schema) *RemoteEditor {
	e.d.run(func() error { return e.d.changeMethod(member, &args, nil) })
	return e
}

// Result changes the result of a method.
func (e *RemoteEditor) Result(member string, result Schema) *RemoteEditor {
	e.d.run(func() error { return e.d.changeMethod(member, nil, &result) })
	return e
}

// Method changes both sides of a method.
func (e *RemoteEditor) Method(member string, args, result Schema) *RemoteEditor {
	e.d.run(func() error { return e.d.changeMethod(member, &args, &result) })
	return e
}

// RemoveMethod removes a method and removes it from every tick's gives.
func (e *RemoteEditor) RemoveMethod(member string) *RemoteEditor {
	e.d.run(func() error { return e.d.removeMethod(member) })
	return e
}

// Event changes an event member.
func (e *RemoteEditor) Event(member string, schema Schema) *RemoteEditor {
	e.d.run(func() error { return e.d.event(member, schema) })
	return e
}

// AddEvent adds an event member.
func (e *RemoteEditor) AddEvent(member string, schema Schema) *RemoteEditor {
	e.d.run(func() error { return e.d.addEvent(member, schema) })
	return e
}

// RemoveEvent removes an event member and removes it from every tick's gives.
func (e *RemoteEditor) RemoveEvent(member string) *RemoteEditor {
	e.d.run(func() error { return e.d.removeEvent(member) })
	return e
}

// AddTick adds tick giving the members and ticks of decl.Gives (D149).
func (e *RemoteEditor) AddTick(tick string, decl TickDeclaration) *RemoteEditor {
	e.d.run(func() error { return e.d.addTick(tick, decl) })
	return e
}

// RemoveTick removes tick: data naming it at an older version counts for nothing (TickMapping maps it to []).
func (e *RemoteEditor) RemoveTick(tick string) *RemoteEditor {
	e.d.run(func() error { return e.d.removeTick(tick) })
	return e
}

// RenameTick renames tick from to to (same label and gives); ticks that gave from give to.
func (e *RemoteEditor) RenameTick(from, to string) *RemoteEditor {
	e.d.run(func() error { return e.d.renameTick(from, to) })
	return e
}

// ChangeTick changes tick's label and/or what it gives.
func (e *RemoteEditor) ChangeTick(tick string, change TickChange) *RemoteEditor {
	e.d.run(func() error { return e.d.changeTick(tick, change) })
	return e
}

// SplitTick splits tick from into the new ticks of targets (at least two, named unlike every member and tick).
func (e *RemoteEditor) SplitTick(from string, targets []TickEntry) *RemoteEditor {
	e.d.run(func() error { return e.d.splitTick(from, targets) })
	return e
}

// LocalEditor edits a local contract.
type LocalEditor struct{ d *draft }

// State changes a state member's schema; ListOf(row) or WhileFollowed(schema) makes it followed, a bare schema plain.
func (e *LocalEditor) State(member string, schema any) *LocalEditor {
	e.d.run(func() error { return e.d.state(member, schema) })
	return e
}

// AddState adds a state member (Schema or *Followed).
func (e *LocalEditor) AddState(member string, schema any) *LocalEditor {
	e.d.run(func() error { return e.d.addState(member, schema) })
	return e
}

// RemoveState removes a state member.
func (e *LocalEditor) RemoveState(member string) *LocalEditor {
	e.d.run(func() error { return e.d.removeState(member) })
	return e
}

// AddMethod adds a method.
func (e *LocalEditor) AddMethod(member string, args, result Schema) *LocalEditor {
	e.d.run(func() error { return e.d.addMethod(member, NewMethod(args, result)) })
	return e
}

// Args changes the arguments of a method.
func (e *LocalEditor) Args(member string, args Schema) *LocalEditor {
	e.d.run(func() error { return e.d.changeMethod(member, &args, nil) })
	return e
}

// Result changes the result of a method.
func (e *LocalEditor) Result(member string, result Schema) *LocalEditor {
	e.d.run(func() error { return e.d.changeMethod(member, nil, &result) })
	return e
}

// Method changes both sides of a method.
func (e *LocalEditor) Method(member string, args, result Schema) *LocalEditor {
	e.d.run(func() error { return e.d.changeMethod(member, &args, &result) })
	return e
}

// RemoveMethod removes a method.
func (e *LocalEditor) RemoveMethod(member string) *LocalEditor {
	e.d.run(func() error { return e.d.removeMethod(member) })
	return e
}

// Keyed changes a keyed member's schema (and optionally its host kind; nil keeps string keys).
func (e *LocalEditor) Keyed(member string, schema Schema, key ...*HostKind) *LocalEditor {
	var k *HostKind
	if len(key) > 0 {
		k = key[0]
	}
	e.d.run(func() error { return e.d.keyed(member, schema, k) })
	return e
}

// AddKeyed adds a keyed member.
func (e *LocalEditor) AddKeyed(member string, schema Schema, key ...*HostKind) *LocalEditor {
	var k *HostKind
	if len(key) > 0 {
		k = key[0]
	}
	e.d.run(func() error { return e.d.addKeyed(member, schema, k) })
	return e
}

// RemoveKeyed removes a keyed member.
func (e *LocalEditor) RemoveKeyed(member string) *LocalEditor {
	e.d.run(func() error { return e.d.removeKeyed(member) })
	return e
}

// Event changes an event member.
func (e *LocalEditor) Event(member string, schema Schema) *LocalEditor {
	e.d.run(func() error { return e.d.event(member, schema) })
	return e
}

// AddEvent adds an event member.
func (e *LocalEditor) AddEvent(member string, schema Schema) *LocalEditor {
	e.d.run(func() error { return e.d.addEvent(member, schema) })
	return e
}

// RemoveEvent removes an event member.
func (e *LocalEditor) RemoveEvent(member string) *LocalEditor {
	e.d.run(func() error { return e.d.removeEvent(member) })
	return e
}

type draft struct {
	kind      Kind
	data      *ContractData
	version   int
	path      string
	members   *MembersData
	ticks     *NamedMap[DeclaredTick]
	images    TickImages
	followed  map[string]bool
	kinds     map[string]NameKind
	changes   []Change
	admission *AdmissionData
	err       error
}

func newDraft(data *ContractData) *draft {
	current := data.Versions[len(data.Versions)-1]
	version := current.Version + 1
	ticks := NewNamedMap[DeclaredTick](len(current.Ticks))
	for _, t := range current.Ticks {
		ticks.Set(t.Name, DeclaredTick{Label: cloneMessageDataPtr(t.Label), Gives: slices.Clone(t.Gives)})
	}
	return &draft{
		kind:    data.Kind,
		data:    data,
		version: version,
		path:    data.Name + " v" + strconv.Itoa(version),
		members: &MembersData{
			State:   current.Members.State.Clone(),
			Methods: current.Members.Methods.Clone(),
			Keyed:   current.Members.Keyed.Clone(),
			Events:  current.Members.Events.Clone(),
			Queries: current.Members.Queries,
			Ordered: current.Members.Ordered,
			Cached:  current.Members.Cached,
		},
		ticks:     ticks,
		images:    sameTicks(current.Ticks),
		followed:  maps.Clone(current.Followed),
		kinds:     maps.Clone(data.Kinds),
		admission: data.Admission,
	}
}

func (d *draft) run(fn func() error) {
	if d.err != nil {
		return
	}
	d.err = fn()
}

func (d *draft) setAdmission(schema Schema) error {
	if d.kind == KindLocal {
		return fail("%s.admission: only a remote contract has an admission", d.path)
	}
	admitted, err := ReadAdmission(schema, d.path+".admission")
	if err != nil {
		return err
	}
	d.admission = admitted
	return nil
}

func (d *draft) state(member string, declared any) error {
	if !d.members.State.Has(member) {
		return fail("%s: no such state member", d.memberPath(member, MemberKindState))
	}
	return d.putState(member, declared)
}

func (d *draft) addState(member string, raw any) error {
	if err := d.refuseDeclared(member, d.memberPath(member, MemberKindState)); err != nil {
		return err
	}
	return d.putState(member, raw)
}

func (d *draft) removeState(member string) error {
	if !d.members.State.Delete(member) {
		return fail("%s: no such state member", d.memberPath(member, MemberKindState))
	}
	delete(d.followed, member)
	d.ungiven(member)
	return nil
}

func (d *draft) addMethod(member string, m *Method) error {
	path := d.memberPath(member, MemberKindMethod)
	if err := d.refuseDeclared(member, path); err != nil {
		return err
	}
	if m == nil {
		return fail("%s: expected method(...)", path)
	}
	md, err := readMethod(m, path)
	if err != nil {
		return err
	}
	d.members.Methods.Set(member, md)
	d.changes = append(d.changes, Change{Member: member, Side: SideArgs}, Change{Member: member, Side: SideResult})
	return d.checked()
}

func (d *draft) removeMethod(member string) error {
	if !d.members.Methods.Delete(member) {
		return fail(`%s: no method "%s"`, d.path, member)
	}
	d.ungiven(member)
	return nil
}

func (d *draft) keyed(member string, schema Schema, key *HostKind) error {
	if !d.members.Keyed.Has(member) {
		return fail("%s: no such keyed member", d.memberPath(member, MemberKindKeyed))
	}
	return d.putKeyed(member, schema, key)
}

func (d *draft) addKeyed(member string, schema Schema, key *HostKind) error {
	if err := d.refuseDeclared(member, d.memberPath(member, MemberKindKeyed)); err != nil {
		return err
	}
	return d.putKeyed(member, schema, key)
}

func (d *draft) removeKeyed(member string) error {
	if !d.members.Keyed.Delete(member) {
		return fail("%s: no such keyed member", d.memberPath(member, MemberKindKeyed))
	}
	return nil
}

func (d *draft) event(member string, schema Schema) error {
	if !d.members.Events.Has(member) {
		return fail("%s: no such event member", d.memberPath(member, MemberKindEvent))
	}
	return d.putEvent(member, schema)
}

func (d *draft) addEvent(member string, schema Schema) error {
	if err := d.refuseDeclared(member, d.memberPath(member, MemberKindEvent)); err != nil {
		return err
	}
	return d.putEvent(member, schema)
}

func (d *draft) removeEvent(member string) error {
	if !d.members.Events.Delete(member) {
		return fail("%s: no such event member", d.memberPath(member, MemberKindEvent))
	}
	d.ungiven(member)
	return nil
}

func (d *draft) addTick(tick string, decl TickDeclaration) error {
	path := d.tickPath(tick)
	if err := d.newTick(tick, path); err != nil {
		return err
	}
	dt, err := ReadTick(decl, path)
	if err != nil {
		return err
	}
	d.ticks.Set(tick, dt)
	return nil
}

func (d *draft) removeTick(tick string) error {
	if _, err := d.tick(tick); err != nil {
		return err
	}
	d.ticks.Delete(tick)
	d.replaceTick(tick, nil)
	return nil
}

func (d *draft) renameTick(from, to string) error {
	declared, err := d.tick(from)
	if err != nil {
		return err
	}
	if err := d.newTick(to, d.tickPath(to)); err != nil {
		return err
	}
	d.ticks.Delete(from)
	d.ticks.Set(to, declared)
	d.replaceTick(from, []string{to})
	return nil
}

func (d *draft) changeTick(tick string, change TickChange) error {
	declared, err := d.tick(tick)
	if err != nil {
		return err
	}
	path := d.tickPath(tick)
	label := declared.Label
	if change.Label != nil {
		label = change.Label
	}
	gives := declared.Gives
	if change.Gives != nil {
		gives = change.Gives
	}
	dt, err := ReadTick(TickDeclaration{Label: label, Gives: gives}, path)
	if err != nil {
		return err
	}
	d.ticks.Set(tick, dt)
	return nil
}

func (d *draft) splitTick(from string, targets []TickEntry) error {
	if _, err := d.tick(from); err != nil {
		return err
	}
	declared, err := entriesOf(targets, d.tickPath(from)+": splitTick's targets")
	if err != nil {
		return err
	}
	if len(declared) < 2 {
		return fail("%s: a split names at least two new ticks (one is renameTick)", d.tickPath(from))
	}
	targetNames := make([]string, 0, len(declared))
	for _, entry := range declared {
		path := d.tickPath(entry.Name)
		if err := d.newTick(entry.Name, path); err != nil {
			return err
		}
		dt, err := ReadTick(entry.Value, path)
		if err != nil {
			return err
		}
		d.ticks.Set(entry.Name, dt)
		targetNames = append(targetNames, entry.Name)
	}
	d.ticks.Delete(from)
	d.replaceTick(from, targetNames)
	return nil
}

func (d *draft) next() (ContractData, error) {
	vt, err := VersionTicksOf(d.ticks, d.members, d.path+".ticks")
	if err != nil {
		return ContractData{}, err
	}
	given := d.data.Given
	if d.kind == KindRemote {
		given, err = recordGiven(d.data.Given, d.members, vt.Grantable, d.path)
		if err != nil {
			return ContractData{}, err
		}
	}
	if !d.namesKept(vt) {
		vt.Step = d.images
	}
	version, err := Materialize(d.kind, d.data.Params, d.version, d.members, d.followed, vt, d.changes)
	if err != nil {
		return ContractData{}, err
	}
	versions := append(slices.Clone(d.data.Versions), version)
	return ContractData{
		Kind:        d.kind,
		Name:        d.data.Name,
		Params:      d.data.Params,
		HostAddress: d.data.HostAddress,
		Versions:    versions,
		Kinds:       d.kinds,
		Admission:   d.admission,
		Given:       given,
	}, nil
}

func (d *draft) namesKept(vt VersionTicks) bool {
	if len(vt.Ticks) != len(d.images) {
		return false
	}
	for tick, now := range d.images {
		if len(now) != 1 || now[0] != tick {
			return false
		}
	}
	return true
}

func (d *draft) tick(tick string) (DeclaredTick, error) {
	if d.kind == KindLocal {
		return DeclaredTick{}, fail("%s: only a remote contract has ticks", d.path)
	}
	declared, ok := d.ticks.Get(tick)
	if !ok {
		return DeclaredTick{}, fail("%s: no such tick", d.tickPath(tick))
	}
	return declared, nil
}

func (d *draft) newTick(tick, path string) error {
	if d.kind == KindLocal {
		return fail("%s: only a remote contract has ticks", d.path)
	}
	if err := d.refuseDeclared(tick, path); err != nil {
		return err
	}
	return checkTickNames([]string{tick}, d.kinds, func(string) string { return path })
}

func (d *draft) replaceTick(tick string, now []string) {
	for name, declared := range d.ticks.All() {
		if !slices.Contains(declared.Gives, tick) {
			continue
		}
		seen := map[string]bool{}
		gives := make([]string, 0, len(declared.Gives)+len(now))
		for _, g := range declared.Gives {
			if g != tick && !seen[g] {
				seen[g] = true
				gives = append(gives, g)
			}
		}
		for _, g := range now {
			if !seen[g] {
				seen[g] = true
				gives = append(gives, g)
			}
		}
		slices.SortFunc(gives, compare16)
		d.ticks.Set(name, DeclaredTick{Label: declared.Label, Gives: gives})
	}
	for old, images := range d.images {
		if !slices.Contains(images, tick) {
			continue
		}
		next := make([]string, 0, len(images)+len(now))
		for _, img := range images {
			if img == tick {
				next = append(next, now...)
			} else {
				next = append(next, img)
			}
		}
		d.images[old] = next
	}
}

func (d *draft) ungiven(member string) {
	for name, declared := range d.ticks.All() {
		if !slices.Contains(declared.Gives, member) {
			continue
		}
		gives := make([]string, 0, len(declared.Gives)-1)
		for _, g := range declared.Gives {
			if g != member {
				gives = append(gives, g)
			}
		}
		d.ticks.Set(name, DeclaredTick{Label: declared.Label, Gives: gives})
	}
}

func (d *draft) putState(member string, declared any) error {
	var schema Schema
	switch v := declared.(type) {
	case *Followed:
		if v == nil {
			return fail("%s: expected a schema", d.memberPath(member, MemberKindState))
		}
		schema = v.Schema
		if d.followed == nil {
			d.followed = map[string]bool{}
		}
		d.followed[member] = true
	case Schema:
		schema = v
		delete(d.followed, member)
	default:
		return fail("%s: expected a schema", d.memberPath(member, MemberKindState))
	}
	snapshot, err := SnapshotSchema(schema, d.memberPath(member, MemberKindState))
	if err != nil {
		return err
	}
	d.members.State.Set(member, snapshot)
	d.changes = append(d.changes, Change{Member: member, Side: SideState})
	return d.checked()
}

func (d *draft) putEvent(member string, schema Schema) error {
	snapshot, err := eventSnapshot(schema, d.memberPath(member, MemberKindEvent))
	if err != nil {
		return err
	}
	d.members.Events.Set(member, snapshot)
	d.changes = append(d.changes, Change{Member: member, Side: SideEvent})
	return d.checked()
}

func (d *draft) putKeyed(member string, schema Schema, key *HostKind) error {
	if d.kind == KindRemote {
		return fail("%s: keyed members are only in local contracts", d.memberPath(member, MemberKindKeyed))
	}
	snapshot, err := keyedSnapshot(schema, key, d.memberPath(member, MemberKindKeyed))
	if err != nil {
		return err
	}
	d.members.Keyed.Set(member, snapshot)
	d.changes = append(d.changes, Change{Member: member, Side: SideKeyed})
	return d.checked()
}

func (d *draft) changeMethod(member string, args, result *Schema) error {
	old, ok := d.members.Methods.Get(member)
	if !ok {
		return fail(`%s: no method "%s"`, d.path, member)
	}
	path := d.memberPath(member, MemberKindMethod)
	newArgs := old.Args
	if args != nil {
		var err error
		if newArgs, err = SnapshotArguments(*args, path+".args"); err != nil {
			return err
		}
		d.changes = append(d.changes, Change{Member: member, Side: SideArgs})
	}
	newResult := old.Result
	if result != nil {
		var err error
		if newResult, err = SnapshotSchema(*result, path+".result"); err != nil {
			return err
		}
		d.changes = append(d.changes, Change{Member: member, Side: SideResult})
	}
	d.members.Methods.Set(member, &MethodData{Args: newArgs, Result: newResult})
	return d.checked()
}

func (d *draft) refuseDeclared(name, path string) error {
	if d.members.State.Has(name) || d.members.Methods.Has(name) || d.members.Keyed.Has(name) ||
		d.members.Events.Has(name) || d.members.Queries.Has(name) || d.members.Ordered.Has(name) || d.ticks.Has(name) {
		return fail("%s: already declared", path)
	}
	return nil
}

func (d *draft) memberPath(member string, kind MemberKind) string {
	return memberPath(d.path, d.kind, member, kind)
}

func (d *draft) tickPath(tick string) string {
	return d.path + ".ticks." + tick
}

func (d *draft) checked() error {
	return checkMembers(d.members, d.kinds, d.memberPath)
}
