package host

import (
	"github.com/MichaelKinsy/PiG/chord/delta"
)

// Ports packages/chord/src/host/list-ops.ts (D61, ERNDL-1177; shared with lists over an ordered source, ERNDL-1317):
// within a splice, the rows of a key it takes out and puts back that keep their order relative to each other stay where
// they stand and send their own diff at ["rows", i]; the other rows taken out and put in are splices of ["rows"].

type listSplice interface {
	spliceAt() int
	spliceRemovedLen() int
	spliceInsertedLen() int
}

type spliceKeys[S listSplice] interface {
	removed(splice S, at int) any
	inserted(splice S, at int) any
	sameKey(splice S) bool
}

func spliceOps[S listSplice](
	splice S,
	keys spliceKeys[S],
	before []delta.JsonValue,
	put []any,
	index int,
	ops *[]delta.Op,
) {
	removed := splice.spliceRemovedLen()
	if removed == 0 || len(put) == 0 {
		*ops = append(*ops, delta.Op{"p", delta.Path{"rows"}, index, removed, put})
		return
	}
	if removed == 1 && len(put) == 1 {
		if keys.sameKey(splice) {
			stayOps(before[splice.spliceAt()], put[0], index, ops)
		} else {
			*ops = append(*ops, delta.Op{"p", delta.Path{"rows"}, index, 1, put})
		}
		return
	}
	stays := stayingRows(splice, keys)
	type pendingOp struct {
		at      int
		removed int
		rows    []any
	}
	var pending *pendingOp
	flush := func() {
		if pending != nil {
			*ops = append(*ops, delta.Op{"p", delta.Path{"rows"}, pending.at, pending.removed, pending.rows})
			pending = nil
		}
	}
	o, i, at := 0, 0, index
	for o < removed || i < len(put) {
		switch {
		case o < removed && stays[o] == rowGoes:
			if pending == nil {
				pending = &pendingOp{at: at, rows: []any{}}
			}
			pending.removed++
			o++
		case o == removed || stays[o] != i:
			if pending == nil {
				pending = &pendingOp{at: at, rows: []any{}}
			}
			pending.rows = append(pending.rows, put[i])
			i++
			at++
		default:
			flush()
			stayOps(before[splice.spliceAt()+o], put[i], at, ops)
			o++
			i++
			at++
		}
	}
	flush()
}

func stayOps(was, now delta.JsonValue, at int, ops *[]delta.Op) {
	if sameRowIdentity(was, now) {
		return
	}
	prefix := delta.Path{"rows", at}
	for _, op := range delta.DiffRevisions(was, now) {
		*ops = append(*ops, delta.OpAt(prefix, op))
	}
}

const rowGoes = -1

func stayingRows[S listSplice](splice S, keys spliceKeys[S]) []int {
	removedLen := splice.spliceRemovedLen()
	insertedLen := splice.spliceInsertedLen()
	stays := make([]int, removedLen)
	for i := range stays {
		stays[i] = rowGoes
	}
	outAt := make(map[any]int, removedLen)
	for o := range removedLen {
		outAt[keys.removed(splice, o)] = o
	}
	from := make([]int, insertedLen)
	previous := make([]int, insertedLen)
	for i := range insertedLen {
		from[i] = rowGoes
		previous[i] = rowGoes
	}
	ends := make([]int, 0, insertedLen)
	for i := range insertedLen {
		place, ok := outAt[keys.inserted(splice, i)]
		if !ok {
			continue
		}
		from[i] = place
		low, high := 0, len(ends)
		for low < high {
			middle := (low + high) >> 1
			if from[ends[middle]] < place {
				low = middle + 1
			} else {
				high = middle
			}
		}
		if low > 0 {
			previous[i] = ends[low-1]
		}
		if low == len(ends) {
			ends = append(ends, i)
		} else {
			ends[low] = i
		}
	}
	idx := rowGoes
	if len(ends) > 0 {
		idx = ends[len(ends)-1]
	}
	for idx != rowGoes {
		stays[from[idx]] = idx
		idx = previous[idx]
	}
	return stays
}

func splicedRows(base []delta.JsonValue, splices []orderedWindowSplice) []delta.JsonValue {
	length := len(base)
	for _, s := range splices {
		length += len(s.inserted) - s.removedLen
	}
	out := make([]delta.JsonValue, 0, length)
	cursor := 0
	for _, s := range splices {
		out = append(out, base[cursor:s.at]...)
		out = append(out, s.inserted...)
		cursor = s.at + s.removedLen
	}
	out = append(out, base[cursor:]...)
	return out
}
