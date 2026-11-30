package contracts

import (
	"maps"
	"slices"
	"strings"
)

// Ports packages/chord/src/contracts/ticks.ts (ticks, D149: what a remote contract lets an admission grant;
// checks declared ticks against members, computes closure, enforces constant given-ness across a history, maps older
// versions' ticks via TickMapping, and lists ticks via TicksOf).

// DeclaredTick is a tick as declared: its label (nil when omitted) and what it gives (members and ticks, sorted),
// not yet checked against the members.
type DeclaredTick struct {
	Label *MessageData
	Gives []string
}

// VersionTicks is a version's ticks (sorted by name), the members they give (its grantable members), and for a
// version Evolve made, its Step (the previous version's ticks mapped to these; nil when no tick was added, removed,
// renamed or split).
type VersionTicks struct {
	Ticks     []TickData
	Grantable map[string]bool
	Step      TickImages
}

// VersionTicksOf builds a version's ticks from their declarations (declaration policy): every name a tick gives is a
// member of members or one of declared, and no tick reaches itself through the ticks it gives. Each tick gets its
// closure (the ticks it grants, itself included) and the members that closure gives.
func VersionTicksOf(declared *NamedMap[DeclaredTick], members *MembersData, path string) (VersionTicks, error) {
	if declared == nil || declared.Len() == 0 {
		return VersionTicks{Ticks: []TickData{}, Grantable: map[string]bool{}}, nil
	}
	for tick, decl := range declared.All() {
		for _, name := range decl.Gives {
			if !declared.Has(name) && !members.State.Has(name) && !members.Methods.Has(name) && !members.Events.Has(name) {
				return VersionTicks{}, fail(`%s.%s.gives: "%s" is no member or tick`, path, tick, name)
			}
		}
	}
	closures := make(map[string]map[string]bool, declared.Len())
	for tick := range declared.All() {
		if _, err := closureOf(tick, declared, closures, nil, path); err != nil {
			return VersionTicks{}, err
		}
	}
	tickNames := declared.Keys()
	slices.SortFunc(tickNames, compare16)
	grantable := map[string]bool{}
	ticks := make([]TickData, 0, len(tickNames))
	for _, name := range tickNames {
		closureMap := closures[name]
		closure := make([]string, 0, len(closureMap))
		for t := range closureMap {
			closure = append(closure, t)
		}
		slices.SortFunc(closure, compare16)

		given := map[string]bool{}
		for _, t := range closure {
			tDecl, _ := declared.Get(t)
			for _, gives := range tDecl.Gives {
				if !declared.Has(gives) {
					given[gives] = true
				}
			}
		}
		givenList := make([]string, 0, len(given))
		for member := range given {
			grantable[member] = true
			givenList = append(givenList, member)
		}
		slices.SortFunc(givenList, compare16)

		decl, _ := declared.Get(name)
		givesCopy := slices.Clone(decl.Gives)
		if givesCopy == nil {
			givesCopy = []string{}
		}
		ticks = append(ticks, TickData{
			TickInfo: TickInfo{
				Name:  name,
				Label: cloneMessageDataPtr(decl.Label),
				Gives: givesCopy,
			},
			Closure: closure,
			Members: givenList,
		})
	}
	return VersionTicks{Ticks: ticks, Grantable: grantable}, nil
}

func closureOf(tick string, declared *NamedMap[DeclaredTick], closures map[string]map[string]bool, walking []string, path string) (map[string]bool, error) {
	if known, ok := closures[tick]; ok {
		return known, nil
	}
	if at := slices.Index(walking, tick); at != -1 {
		cycle := append(slices.Clone(walking[at:]), tick)
		return nil, fail("%s.%s.gives: a cycle of ticks (%s)", path, walking[len(walking)-1], strings.Join(cycle, " → "))
	}
	walking = append(walking, tick)
	closure := map[string]bool{tick: true}
	decl, _ := declared.Get(tick)
	for _, gives := range decl.Gives {
		if declared.Has(gives) {
			reached, err := closureOf(gives, declared, closures, walking, path)
			if err != nil {
				return nil, err
			}
			for name := range reached {
				closure[name] = true
			}
		}
	}
	closures[tick] = closure
	return closure, nil
}

// recordGiven records a new version's state members, methods and event members against the history's given map
// (whether a tick gives each member the history had). Declaration policy: a member the history had whose answer
// changed is refused (slice 15 §1.1, D153 Q2; also through a removal and re-add).
func recordGiven(given map[string]bool, members *MembersData, grantable map[string]bool, path string) (map[string]bool, error) {
	recorded := maps.Clone(given)
	if recorded == nil {
		recorded = map[string]bool{}
	}
	check := func(names []string) error {
		for _, member := range names {
			now := grantable[member]
			was, exists := recorded[member]
			if !exists {
				recorded[member] = now
			} else if was != now {
				what := "a tick gives it now"
				if was {
					what = "no tick gives it any more"
				}
				return fail(`%s: "%s" %s: whether a member is given never changes across a history (a new base)`, path, member, what)
			}
		}
		return nil
	}
	if err := check(members.State.Keys()); err != nil {
		return nil, err
	}
	if err := check(members.Methods.Keys()); err != nil {
		return nil, err
	}
	if err := check(members.Events.Keys()); err != nil {
		return nil, err
	}
	return recorded, nil
}

// TickMapping maps tick names written at fromVersion of contract's history to its current version's: each tick of
// that version to the ticks it became (itself, its new name, a split's targets; empty slice when removed). A name
// the map lacks was no tick at that version. Returns (nil, false, nil) for a version the history lacks (newer than
// the contract, or before its base). Pure, composed on first use and kept.
func TickMapping(contract *Contract, fromVersion int) (TickImages, bool, error) {
	data, err := ContractDataOf(contract)
	if err != nil {
		return nil, false, err
	}
	img := imagesAt(data, versionIndex(data.Versions, fromVersion))
	if img == nil {
		return nil, false, nil
	}
	return cloneTickImages(img), true, nil
}

// TicksOf lists the ticks of contract's current version, sorted by name: each with its label (if declared) and what
// it gives.
func TicksOf(contract *Contract) ([]TickInfo, error) {
	data, err := ContractDataOf(contract)
	if err != nil {
		return nil, err
	}
	cur := data.Versions[len(data.Versions)-1]
	out := make([]TickInfo, len(cur.Ticks))
	for i, t := range cur.Ticks {
		out[i] = TickInfo{
			Name:  t.Name,
			Label: cloneMessageDataPtr(t.Label),
			Gives: slices.Clone(t.Gives),
		}
	}
	return out, nil
}
