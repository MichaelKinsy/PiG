package host

import (
	"context"
	"fmt"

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

type windowFailureKind uint8

const (
	windowFailureSource windowFailureKind = iota
	windowFailureRow
)

type windowFailure struct {
	kind windowFailureKind
	err  error
}

type orderedWindowOwner interface {
	shown(window *orderedWindow, change orderedChange)
	failed(window *orderedWindow, failure windowFailure)
	retired(window *orderedWindow)
	restarted(window *orderedWindow)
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
	pages     WindowPages
	owner     orderedWindowOwner
	data      *contracts.OrderedData
	keys      orderedRowKeys
	project   OrderedProjection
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
	pages WindowPages,
	from orderedFrom,
	asked int,
	owner orderedWindowOwner,
	ctx context.Context,
) *orderedWindow {
	w := &orderedWindow{
		source:    source,
		read:      read,
		ctx:       ctx,
		pages:     pages,
		owner:     owner,
		data:      read.Order,
		keys:      orderedRowKeys{data: read.Order},
		project:   source.project,
		firstPage: from.kind == orderedFromFirst,
		asked:     asked,
	}
	if from.kind == orderedFromEnd {
		w.end = from.end
	}
	return w
}

func (w *orderedWindow) current() bool { return w.hasRows && !w.failed }

func (w *orderedWindow) opening() bool { return !w.hasRows && !w.failed && !w.retired }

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
	ops, err := w.extend()
	if err != nil {
		w.asked++
		w.rowFailed(err)
		return
	}
	w.took++
	if len(ops) > 0 {
		w.owner.shown(w, orderedChange{kind: orderedChangeOps, ops: ops})
	}
}

func (w *orderedWindow) sourceChanged(rows []delta.JsonValue, splices []SourceSplice) {
	var ops []delta.Op
	var err error
	usedSplices := splices != nil && w.hasRows && !w.failed
	if usedSplices {
		ops, err = w.follow(rows, splices)
	} else {
		err = w.whole(rows)
	}
	if err != nil {
		w.rowFailed(err)
		return
	}
	w.failed = false
	if !usedSplices {
		w.owner.shown(w, orderedChange{kind: orderedChangeWhole})
	} else if len(ops) > 0 {
		w.owner.shown(w, orderedChange{kind: orderedChangeOps, ops: ops})
	}
}

func (w *orderedWindow) sourceFailed(err error) {
	w.failed = true
	w.owner.failed(w, windowFailure{kind: windowFailureSource, err: err})
}

func (w *orderedWindow) rowFailed(err error) {
	w.failed = true
	w.owner.failed(w, windowFailure{kind: windowFailureRow, err: err})
}

func (w *orderedWindow) sourceRetired() {
	w.retired = true
	w.owner.retired(w)
}

func (w *orderedWindow) sourceRestarted() {
	w.owner.restarted(w)
}

func (w *orderedWindow) restart(read OrderedRead, asked int) {
	w.read = read
	w.hasRows = false
	w.rows = nil
	w.firstPage = true
	w.end = nil
	w.moreAfter = false
	w.asked = asked
	w.took = 0
	w.failed = false
}

func (w *orderedWindow) whole(rows []delta.JsonValue) error {
	asked := w.asked
	var count int
	var moves bool
	if w.firstPage {
		count = pageRows(w.pages, 1+asked, len(rows))
		moves = true
	} else {
		var err error
		count, err = w.through(rows)
		if err != nil {
			return err
		}
		moves = asked > 0 && w.end != nil
		if moves {
			count = min(count+pageRows(w.pages, asked, len(rows)), len(rows))
		}
	}
	// Project before mutating state so a throwing projection leaves the window unchanged (ERNDL-1381).
	shown, err := w.rowsOf(rows, 0, count)
	if err != nil {
		return err
	}
	w.firstPage = false
	if moves {
		if count < len(rows) {
			w.end = contracts.EndOf(w.data, shown[count-1])
		} else {
			w.end = nil
		}
	}
	w.took += asked
	w.asked = 0
	w.set(shown, len(rows))
	return nil
}

func (w *orderedWindow) follow(rows []delta.JsonValue, splices []SourceSplice) ([]delta.Op, error) {
	before := w.rows
	reached, err := w.clipped(before, splices)
	if err != nil {
		return nil, err
	}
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
	return ops, nil
}

func (w *orderedWindow) clipped(before []delta.JsonValue, splices []SourceSplice) ([]orderedWindowSplice, error) {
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
		var rowsIn []delta.JsonValue
		if !past {
			if end == nil {
				var err error
				rowsIn, err = w.rowsIn(s.Inserted)
				if err != nil {
					return nil, err
				}
			} else {
				var err error
				rowsIn, past, err = w.fitting(s.Inserted, end)
				if err != nil {
					return nil, err
				}
			}
		}
		if taken == 0 && len(rowsIn) == 0 {
			continue
		}
		reached = append(reached, orderedWindowSplice{
			at:         min(s.At, length),
			removedLen: taken,
			inserted:   rowsIn,
			before:     before,
		})
	}
	return reached, nil
}

func (w *orderedWindow) fitting(values []delta.JsonValue, end contracts.OrderedEnd) ([]delta.JsonValue, bool, error) {
	if w.project == nil {
		put := 0
		for put < len(values) && contracts.CompareToEnd(w.data, values[put], end) <= 0 {
			put++
		}
		if put == len(values) {
			return values, false, nil
		}
		return values[:put], true, nil
	}
	var rows []delta.JsonValue
	for _, v := range values {
		row, err := w.projectValue(v)
		if err != nil {
			return nil, false, err
		}
		if contracts.CompareToEnd(w.data, row, end) > 0 {
			return rows, true, nil
		}
		rows = append(rows, row)
	}
	return rows, false, nil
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

func (w *orderedWindow) extend() ([]delta.Op, error) {
	rows, ok := w.source.Rows()
	if !ok || w.end == nil {
		return nil, nil
	}
	before := w.rows
	count := min(len(before)+pageRows(w.pages, 1, len(rows)), len(rows))
	behind, err := w.rowsOf(rows, len(before), count)
	if err != nil {
		return nil, err
	}
	if count < len(rows) {
		w.end = contracts.EndOf(w.data, behind[len(behind)-1])
	} else {
		w.end = nil
	}
	if count == len(before) {
		return nil, nil
	}
	ops := []delta.Op{{"p", delta.Path{"rows"}, len(before), 0, behind}}
	next := make([]delta.JsonValue, 0, count)
	next = append(next, before...)
	next = append(next, behind...)
	w.set(next, len(rows))
	if count == len(rows) {
		ops = append(ops, delta.Op{"s", delta.Path{"moreAfter"}, false})
	}
	return ops, nil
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

func (w *orderedWindow) through(rows []delta.JsonValue) (int, error) {
	end := w.end
	if end == nil {
		return len(rows), nil
	}
	low, high := 0, len(rows)
	for low < high {
		middle := int(uint(low+high) >> 1)
		row := rows[middle]
		if w.project != nil {
			var err error
			row, err = w.projectValue(row)
			if err != nil {
				return 0, err
			}
		}
		if contracts.CompareToEnd(w.data, row, end) <= 0 {
			low = middle + 1
		} else {
			high = middle
		}
	}
	return low, nil
}

func (w *orderedWindow) rowsOf(values []delta.JsonValue, from, to int) ([]delta.JsonValue, error) {
	if w.project == nil {
		copied := make([]delta.JsonValue, to-from)
		copy(copied, values[from:to])
		return copied, nil
	}
	rows := make([]delta.JsonValue, to-from)
	for at := from; at < to; at++ {
		row, err := w.projectValue(values[at])
		if err != nil {
			return nil, err
		}
		rows[at-from] = row
	}
	return rows, nil
}

func (w *orderedWindow) rowsIn(values []delta.JsonValue) ([]delta.JsonValue, error) {
	if w.project == nil {
		return values, nil
	}
	return w.rowsOf(values, 0, len(values))
}

func (w *orderedWindow) projectValue(value any) (row delta.JsonValue, err error) {
	if w.ctx != nil {
		if metrics := chordctx.Telemetry(w.ctx).Metrics(); metrics != nil {
			metrics.Counter("chord.ordered.projected", telemetry.InstrumentOptions{}).Add(1, nil)
		}
	}
	defer func() {
		if r := recover(); r != nil {
			if e, ok := r.(error); ok {
				err = e
			} else {
				err = fmt.Errorf("%v", r)
			}
		}
	}()
	return w.project(value), nil
}

// pageRows is the rows count pages take of a source of total rows: every row for a whole list (ERNDL-1411).
func pageRows(pages WindowPages, count, total int) int {
	if pages.Whole {
		return total
	}
	return min(pages.First*count, total)
}
