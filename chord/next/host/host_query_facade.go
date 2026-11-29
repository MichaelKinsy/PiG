package host

// Ports packages/chord/src/host/query-facade.ts (ERNDL-1290, D115):
// What the attempt of an object that re-exposes references' `queries` members follows of them, so that only its
// members whose source moved or stopped serving are told to its holders, each once per change of its source (one
// follow per re-exposed member, not per reader). When the attempt ends its follows end and its holders learn that its
// re-exposed members stopped serving (`gone`): their readers keep their last values until the successor's members are
// told (`moved`, or another instance of the facade).

// queryFacade holds what a facade's attempt follows of the references it re-exposes named queries through.
type queryFacade struct {
	members    map[string]struct{}
	forwarders []*queryForwarder
}

// newQueryFacade creates the facade for an attempt whose checked `queries` members are queries, telling changes through
// tell. Returns nil when the attempt re-exposes no queries members. Runs inside a section.
func newQueryFacade(queries map[string]*queriesImplementation, tell func(QueriesChange)) *queryFacade {
	var forwarders []*queryForwarder
	for member, impl := range queries {
		if impl.kind != queriesReexposed {
			continue
		}
		members := map[string]struct{}{member: {}}
		fwd := &queryForwarder{
			binding: impl.binding,
			member:  member,
			source:  impl.member,
			tell:    tell,
			moved:   QueriesChange{Kind: QueriesMoved, Members: members},
			gone:    QueriesChange{Kind: QueriesGone, Members: members},
		}
		impl.binding.followQueries(fwd)
		forwarders = append(forwarders, fwd)
	}
	if len(forwarders) == 0 {
		return nil
	}
	members := make(map[string]struct{}, len(forwarders))
	for _, fwd := range forwarders {
		members[fwd.member] = struct{}{}
	}
	return &queryFacade{members: members, forwarders: forwarders}
}

// stop ends all follows when the facade's attempt ends. Runs inside a section.
func (f *queryFacade) stop() {
	for _, fwd := range f.forwarders {
		fwd.binding.unfollowQueries(fwd)
	}
}

type queryForwarder struct {
	binding *binding
	member  string
	source  string
	tell    func(QueriesChange)
	moved   QueriesChange
	gone    QueriesChange
}

var _ QueryFollower = (*queryForwarder)(nil)

func (f *queryForwarder) QueriesChanged(change QueriesChange) {
	if change.Kind == QueriesInstance {
		f.tell(f.moved)
		return
	}
	if _, ok := change.Members[f.source]; ok {
		if change.Kind == QueriesGone {
			f.tell(f.gone)
		} else {
			f.tell(f.moved)
		}
	}
}
