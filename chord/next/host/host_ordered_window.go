package host

import (
	"context"

	chordctx "github.com/MichaelKinsy/PiG/chord/context"
	"github.com/MichaelKinsy/PiG/chord/delta"
	"github.com/MichaelKinsy/PiG/chord/next/contracts"
	"github.com/MichaelKinsy/PiG/telemetry"
)

// Ports packages/chord/src/host/ordered-window.ts (ERNDL-1317; design §11 "Lists over an ordered source").

type orderedFromKind uint8

const (
	orderedFromFirst orderedFromKind = iota
	orderedFromEnd
)

type orderedFrom struct {
	kind orderedFromKind
	end  contracts.OrderedEnd
}

type orderedChangeKind uint8

const (
	orderedChangeWhole orderedChangeKind = iota
	orderedChangeOps
)

type orderedChange struct {
	kind orderedChangeKind
	ops  []delta.Op
}

type orderedWindowOwner interface {
	shown(window *orderedWindow, change orderedChange)
	failed(window *orderedWindow, err error)
	retired(window *orderedWindow)
}

type orderedWindowSplice struct {
	at         int
	removedLen int
	inserted   []delta.JsonValue
	before     []delta.JsonValue
}

func (s orderedWindowSplice) spliceAt() int          { return s.at }
func (s orderedWindowSplice) spliceRemovedLen() int  { return s.removedLen }
func (s orderedWindowSplice) spliceInsertedLen() int { return len(s.inserted) }

type orderedRowKeys struct {
	data *contracts.OrderedData
}

func (k orderedRowKeys) removed(splice orderedWindowSplice, at int) any {
	return contracts.KeyOf(k.data, splice.before[splice.at+at])
}

func (k orderedRowKeys) inserted(splice orderedWindowSplice, at int) any {
	return contracts.KeyOf(k.data, splice.inserted[at])
}

func (k orderedRowKeys) sameKey(splice orderedWindowSplice) bool {
	return contracts.SameKey(k.data, splice.before[splice.at], splice.inserted[0])
}

type orderedWindow struct {
	source    *OrderedSource
	read      OrderedRead
	ctx       context.Context
	first     int
	owner     orderedWindowOwner
	data      *contracts.OrderedData
	keys      orderedRowKeys
	firstPage bool
	hasRows   bool
	rows      []delta.JsonValue
	end       contracts.OrderedEnd
	moreAfter bool
	asked     int
	took      int
	failed    bool
	retired   bool
}

var _ RowsListener = (*orderedWindow)(nil)

func newOrderedWindow(
	source *OrderedSource,
	read OrderedRead,
	first int,
	from orderedFrom,
	asked int,
	owner orderedWindowOwner,
	ctx context.Context,
) *orderedWindow {
	w := &orderedWindow{
		source:    source,
		read:      read,
		ctx:       ctx,
		first:     first,
		owner:     owner,
		data:      read.Order,
		keys:      orderedRowKeys{data: read.Order},
		firstPage: from.kind == orderedFromFirst,
		asked:     asked,
	}
	if from.kind == orderedFromEnd {
		w.end = from.end
	}
	return w
}

func (w *orderedWindow) current() bool { return w.hasRows && !w.failed }

func (w *orderedWindow) open() {
	start := w.source.open(w)
	switch start.kind {
	case orderedStartRows:
		w.sourceChanged(start.rows, nil)
	case orderedStartFailed:
		w.sourceFailed(start.err)
	case orderedStartRetired:
		w.sourceRetired()
	}
}

func (w *orderedWindow) close() {
	w.source.close(w)
}

func (w *orderedWindow) ask() {
	if !w.current() {
		w.asked++
		return
	}
	ops := w.extend()
	w.took++
	if len(ops) > 0 {
		w.owner.shown(w, orderedChange{kind: orderedChangeOps, ops: ops})
	}
}

func (w *orderedWindow) sourceChanged(rows []delta.JsonValue, splices []SourceSplice) {
	var ops []delta.Op
	usedSplices := splices != nil && w.hasRows && !w.failed
	if usedSplices {
		ops = w.follow(rows, splices)
	}
	w.failed = false
	if !usedSplices {
		w.whole(rows)
		w.owner.shown(w, orderedChange{kind: orderedChangeWhole})
	} else if len(ops) > 0 {
		w.owner.shown(w, orderedChange{kind: orderedChangeOps, ops: ops})
	}
}

func (w *orderedWindow) sourceFailed(err error) {
	w.failed = true
	w.owner.failed(w, err)
}

func (w *orderedWindow) sourceRetired() {
	w.retired = true
	w.owner.retired(w)
}

func (w *orderedWindow) whole(rows []delta.JsonValue) {
	asked := w.asked
	var count int
	var moves bool
	if w.firstPage {
		w.firstPage = false
		count = min(w.first*(1+asked), len(rows))
		moves = true
	} else {
		count = w.through(rows)
		moves = asked > 0 && w.end != nil
		if moves {
			count = min(count+asked*w.first, len(rows))
		}
	}
	if moves {
		if count < len(rows) {
			w.end = contracts.EndOf(w.data, rows[count-1])
		} else {
			w.end = nil
		}
	}
	w.took += asked
	w.asked = 0
	copied := make([]delta.JsonValue, count)
	copy(copied, rows[:count])
	w.set(copied, len(rows))
}

func (w *orderedWindow) follow(rows []delta.JsonValue, splices []SourceSplice) []delta.Op {
	before := w.rows
	reached := w.clipped(before, splices)
	length := len(before)
	for _, s := range reached {
		length += len(s.inserted) - s.removedLen
	}
	moreAfter := length < len(rows)
	var ops []delta.Op
	if len(reached) > 0 {
		w.splice(before, reached, &ops)
	}
	if moreAfter != w.moreAfter {
		ops = append(ops, delta.Op{"s", delta.Path{"moreAfter"}, moreAfter})
	}
	w.moreAfter = moreAfter
	return ops
}

func (w *orderedWindow) clipped(before []delta.JsonValue, splices []SourceSplice) []orderedWindowSplice {
	length := len(before)
	end := w.end
	var reached []orderedWindowSplice
	reach := length
	past := false
	for _, s := range splices {
		if s.At > reach || (past && s.At >= length) {
			break
		}
		if s.At+s.Removed > reach {
			reach = s.At + s.Removed
		}
		taken := max(min(s.At+s.Removed, length)-s.At, 0)
		put := 0
		if !past {
			if end == nil {
				put = len(s.Inserted)
			} else {
				for put < len(s.Inserted) && contracts.CompareToEnd(w.data, s.Inserted[put], end) <= 0 {
					put++
				}
				past = put < len(s.Inserted)
			}
		}
		if taken == 0 && put == 0 {
			continue
		}
		rowsIn := s.Inserted
		if put != len(s.Inserted) {
			rowsIn = s.Inserted[:put]
		}
		reached = append(reached, orderedWindowSplice{
			at:         min(s.At, length),
			removedLen: taken,
			inserted:   rowsIn,
			before:     before,
		})
	}
	return reached
}

func (w *orderedWindow) splice(before []delta.JsonValue, reached []orderedWindowSplice, ops *[]delta.Op) {
	shift := 0
	for _, s := range reached {
		put := s.inserted
		if put == nil {
			put = []any{}
		}
		spliceOps(s, w.keys, before, put, s.at+shift, ops)
		shift += len(put) - s.removedLen
	}
	after := splicedRows(before, reached)
	w.countRowsCopied(len(after))
	w.rows = after
}

func (w *orderedWindow) extend() []delta.Op {
	rows, ok := w.source.Rows()
	if !ok || w.end == nil {
		return nil
	}
	before := w.rows
	count := min(len(before)+w.first, len(rows))
	if count < len(rows) {
		w.end = contracts.EndOf(w.data, rows[count-1])
	} else {
		w.end = nil
	}
	if count == len(before) {
		return nil
	}
	behind := make([]any, count-len(before))
	copy(behind, rows[len(before):count])
	ops := []delta.Op{{"p", delta.Path{"rows"}, len(before), 0, behind}}
	next := make([]delta.JsonValue, 0, count)
	next = append(next, before...)
	next = append(next, behind...)
	w.set(next, len(rows))
	if count == len(rows) {
		ops = append(ops, delta.Op{"s", delta.Path{"moreAfter"}, false})
	}
	return ops
}

func (w *orderedWindow) set(rows []delta.JsonValue, length int) {
	w.countRowsCopied(len(rows))
	w.hasRows = true
	w.rows = rows
	w.moreAfter = len(rows) < length
}

func (w *orderedWindow) countRowsCopied(n int) {
	if w.ctx == nil {
		return
	}
	if metrics := chordctx.Telemetry(w.ctx).Metrics(); metrics != nil {
		metrics.Counter("chord.ordered.rows_copied", telemetry.InstrumentOptions{}).Add(float64(n), nil)
	}
}

func (w *orderedWindow) through(rows []delta.JsonValue) int {
	end := w.end
	if end == nil {
		return len(rows)
	}
	low, high := 0, len(rows)
	for low < high {
		middle := int(uint(low+high) >> 1)
		if contracts.CompareToEnd(w.data, rows[middle], end) <= 0 {
			low = middle + 1
		} else {
			high = middle
		}
	}
	return low
}
