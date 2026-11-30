package host

import (
	"github.com/MichaelKinsy/PiG/chord/delta"
	"github.com/MichaelKinsy/PiG/chord/next/contracts"
	"github.com/MichaelKinsy/PiG/chord/next/data"
)

// Ports packages/chord/src/host/sorted-splices.ts (ERNDL-1317, D232): the ops of an ordered source's change for a
// provider that recomputes its rows whole: a merge walk over the rows before and after, both in the member's order,
// giving top-level splices in ascending order (the path a list's window follows by its splices).

// SortedSplices returns the ops that turn before into after (both sorted by ordered's order), top-level splices
// ["p", [], at, removed, rows] in ascending order, O(before + after). A row of a key at the same place that is equal
// to its row before is put back into after as before's object, so unchanged rows stay the same objects and send
// nothing; one that changed is a splice of one row out and one in, which a list's window sends as that row's own diff.
func SortedSplices(before, after []delta.JsonValue, ordered *contracts.OrderedMember) []delta.Op {
	ordData := ordered.Data
	ops := []delta.Op{}
	type pendingSplice struct {
		at      int
		removed int
		rows    []any
	}
	var open *pendingSplice
	closeOpen := func() {
		if open != nil {
			ops = append(ops, delta.Op{"p", delta.Path{}, open.at, open.removed, open.rows})
			open = nil
		}
	}
	i, j := 0, 0
	for i < len(before) || j < len(after) {
		var a, b delta.JsonValue
		hasA := i < len(before)
		hasB := j < len(after)
		if hasA {
			a = before[i]
		}
		if hasB {
			b = after[j]
		}
		switch {
		case hasA && hasB && contracts.SameKey(ordData, a, b):
			if sameRowIdentity(a, b) || data.SameJson(a, b, "") {
				after[j] = a
				closeOpen()
			} else {
				if open == nil {
					open = &pendingSplice{at: j, rows: []any{}}
				}
				open.removed++
				open.rows = append(open.rows, b)
			}
			i++
			j++
		case !hasB || (hasA && ordered.Compare(a, b) < 0):
			if open == nil {
				open = &pendingSplice{at: j, rows: []any{}}
			}
			open.removed++
			i++
		default:
			if open == nil {
				open = &pendingSplice{at: j, rows: []any{}}
			}
			open.rows = append(open.rows, b)
			j++
		}
	}
	closeOpen()
	return ops
}

func sameRowIdentity(a, b delta.JsonValue) bool {
	oa, okA := a.(*delta.JsonObject)
	ob, okB := b.(*delta.JsonObject)
	return okA && okB && oa == ob
}
