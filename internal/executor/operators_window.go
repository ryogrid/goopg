package executor

import (
	"bytes"
	"fmt"
	"math"
	"strings"

	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// windowOp is nodeWindowAgg.c: it returns the rows of its input, which is sorted by
// PARTITION BY and ORDER BY, with the results of the window functions behind them. The
// rows of the current partition are in a tupleStore from the first one that some
// function still needs, and are read no further than the functions ask for.
type windowOp struct {
	plan   *optimizer.WindowAgg
	child  Operator
	schema optimizer.Schema
	ctx    *Context

	// pForms / obForms are those of the PARTITION BY and ORDER BY keys, in
	// which partitions are hashed and peers compared. M0146.
	pForms, obForms keyForms

	// wantCTIDs is the TID side-channel's request flag (markSortWantCTIDs):
	// a consumer above evaluates `ctid` against this operator's slots. The TID of
	// a row is kept in one more cell of it (M0146-0236).
	wantCTIDs bool

	frame optimizer.WindowFrame
	// frameStartOff/frameEndOff are the offsets of a ROWS or GROUPS frame,
	// evaluated once for the scan.
	frameStartOff int64
	frameEndOff   int64
	// frameStartOffDatum/frameEndOffDatum are those of a RANGE frame, in their own type.
	frameStartOffDatum Datum
	frameEndOffDatum   Datum

	funcs []windowFunc
	aggs  []windowAggregate
	// aggHelper is the accumulator of plain aggregation, which only needs its ctx.
	aggHelper   *aggregateOp
	headMoves   bool // aggregation may start again at a later frame head
	frameNeeded bool // some function reads the frame
	groupNeeded bool // some function or the frame needs the peers of the row

	started bool // the offsets are known and the first partition has begun
	done    bool
	eof     bool // of the child
	pending Row  // the first row of the next partition
	width   int  // of an input row

	// The current partition: its rows as far as spooled, all if partDone.
	store    tupleStore
	spooled  int
	partDone bool
	partKey  []byte
	keyBuf   []byte

	pos int // of the current row
	row Row
	cur tupleReader

	// The peers of the current row are groupHead to groupTail, which is -1 as long
	// as it is not known; group counts the peer groups.
	group, groupHead, groupTail int
	groupRows                   tupleReader

	head, tail frameEdge

	aggBase, aggUpto int // the rows that the aggregates contain
	aggRows          tupleReader
	leaving          tupleReader // of the rows that leave the frame

	argSlot MaterializedSlot
	out     MaterializedSlot
}

// windowFunc is a window function that is no aggregate.
type windowFunc struct {
	kind windowFuncKind
	fn   *optimizer.WindowFunc
	cell int
	rows tupleReader
	// mark is the first row that the function may still read.
	mark int
	// fixed: the offset argument is the same for each row, so mark can move.
	fixed bool

	rank int64 // of rank_context
	ntile
}

// ntile is ntile_context of windowfuncs.c.
type ntile struct {
	bucket, inBucket, boundary, remainder int64
}

type windowFuncKind uint8

const (
	windowRowNumber windowFuncKind = iota
	windowRank
	windowDenseRank
	windowPercentRank
	windowCumeDist
	windowNtile
	windowLag
	windowLead
	windowFirstValue
	windowLastValue
	windowNthValue
)

var windowFuncKinds = map[string]windowFuncKind{
	"row_number": windowRowNumber, "rank": windowRank, "dense_rank": windowDenseRank,
	"percent_rank": windowPercentRank, "cume_dist": windowCumeDist, "ntile": windowNtile,
	"lag": windowLag, "lead": windowLead,
	"first_value": windowFirstValue, "last_value": windowLastValue, "nth_value": windowNthValue,
}

type windowAggregate struct {
	call   optimizer.AggregateCall
	state  aggRuntime
	result Datum
	cell   int
	// moving is nil if the aggregate starts again when the frame head moves.
	moving  *movingAggregate
	restart bool
}

// frameEdge is the head or the tail of the frame. In the modes that need to look at
// the rows it moves on from where it was for the row before.
type frameEdge struct {
	pos   int
	valid bool // for the current row
	group int
	rows  tupleReader
}

func newWindowOp(plan *optimizer.WindowAgg, child Operator) *windowOp {
	if !plan.Presorted && len(plan.PartitionBy)+len(plan.OrderBy) > 0 {
		// The planner has put no Sort below the node.
		keys := make([]optimizer.SortKey, 0, len(plan.PartitionBy)+len(plan.OrderBy))
		for _, e := range plan.PartitionBy {
			keys = append(keys, optimizer.SortKey{Expr: e})
		}
		child = newSortOp(&optimizer.Sort{Child: plan.Child, Keys: append(keys, plan.OrderBy...)}, child)
	}
	o := &windowOp{plan: plan, child: child, schema: plan.Output()}
	o.pForms = exprsKeyForms(plan.PartitionBy)
	orderBy := make([]optimizer.Expr, len(plan.OrderBy))
	for i, k := range plan.OrderBy {
		orderBy[i] = k.Expr
	}
	o.obForms = exprsKeyForms(orderBy)
	if plan.Frame != nil {
		o.frame = *plan.Frame
	} else {
		o.frame = optimizer.WindowFrame{Mode: parser.FrameModeRange,
			StartKind: parser.FrameBoundUnboundedPreceding, EndKind: parser.FrameBoundCurrentRow}
	}
	return o
}

func (o *windowOp) Schema() optimizer.Schema { return o.schema }

func (o *windowOp) Open(ctx *Context) error {
	o.ctx = ctx
	o.started, o.done, o.eof, o.pending = false, false, false, nil
	o.store.reset(ctx, ctx.storageStat(o.plan, 0))
	o.aggHelper = &aggregateOp{ctx: ctx}
	o.argSlot.schema, o.out.schema = o.schema, o.schema
	if err := o.setFuncs(); err != nil {
		return err
	}
	return o.child.Open(ctx)
}

func (o *windowOp) setFuncs() error {
	o.funcs, o.aggs = o.funcs[:0], o.aggs[:0]
	o.frameNeeded, o.groupNeeded = false, false
	for i := range o.plan.Funcs {
		fn := &o.plan.Funcs[i]
		name := strings.ToLower(fn.Name)
		kind, ok := windowFuncKinds[name]
		if !ok || fn.UserAgg != nil {
			if fn.UserAgg == nil && !isFrameAggWindowFunc(name) {
				return &ExecError{Code: "0A000", Pos: fn.Pos(), Message: "window function is not supported in v0 executor"}
			}
			a := windowAggregate{call: windowFuncToAggregateCall(*fn), cell: i}
			var err error
			if a.moving, err = o.newMovingAggregate(&a.call); err != nil {
				return err
			}
			o.aggs = append(o.aggs, a)
			o.frameNeeded = true
			continue
		}
		f := windowFunc{kind: kind, fn: fn, cell: i, fixed: true}
		switch kind {
		case windowRank, windowDenseRank, windowPercentRank, windowCumeDist:
			o.groupNeeded = true
		case windowLag, windowLead, windowNthValue:
			if len(fn.Args) > 1 {
				_, param := fn.Args[1].(*optimizer.ParamRef)
				f.fixed = param || optimizer.IsConst(fn.Args[1])
			}
			o.frameNeeded = o.frameNeeded || kind == windowNthValue
		case windowFirstValue, windowLastValue:
			o.frameNeeded = true
		}
		o.funcs = append(o.funcs, f)
	}
	fr := &o.frame
	o.headMoves = fr.StartKind != parser.FrameBoundUnboundedPreceding ||
		fr.Exclusion != parser.FrameExcludeNone || !frameAggIncremental
	if o.frameNeeded && (fr.Mode != parser.FrameModeRows &&
		(fr.StartKind == parser.FrameBoundCurrentRow || fr.EndKind == parser.FrameBoundCurrentRow) ||
		fr.Mode == parser.FrameModeGroups ||
		fr.Exclusion == parser.FrameExcludeGroup || fr.Exclusion == parser.FrameExcludeTies) {
		o.groupNeeded = true
	}
	if len(o.plan.OrderBy) == 0 {
		o.groupNeeded = false // all rows are peers
	}
	return nil
}

func (o *windowOp) Close() error {
	o.store.close()
	o.funcs, o.aggs = nil, nil
	o.pending, o.row = nil, nil
	o.out.row, o.argSlot.row = nil, nil
	o.ctx = nil
	return o.child.Close()
}

// frameAggIncremental: the state of an aggregate is kept as long as the frame only
// grows. A test turns it off to compute each frame on its own.
var frameAggIncremental = true

// Next is ExecWindowAgg.
func (o *windowOp) Next() (TupleSlot, error) {
	if o.done {
		return nil, EOF
	}
	var ok bool
	var err error
	if !o.started {
		o.started = true
		if err := o.resolveFrameOffsets(); err != nil {
			return nil, err
		}
		if o.pending, err = o.pull(); err != nil {
			return nil, err
		}
		ok, err = o.beginPartition()
	} else {
		ok, err = o.advance()
	}
	for {
		if err != nil {
			return nil, err
		}
		if !ok {
			o.done = true
			o.store.close()
			return nil, EOF
		}
		for i := range o.funcs {
			f := &o.funcs[i]
			v, err := o.eval(f)
			if err != nil {
				return nil, err
			}
			o.row[o.width+f.cell] = v
		}
		if len(o.aggs) > 0 {
			if err := o.evalAggregates(); err != nil {
				return nil, err
			}
		}
		if err := o.trim(); err != nil {
			return nil, err
		}
		if o.plan.RunCondition == nil {
			break
		}
		// The functions of a run condition are monotonic, so once it is false it is
		// so for the rest of the partition (M0146-0005dn). Only the topmost WindowAgg
		// of a query has one, so nobody needs these rows.
		v, err := evalExpr(o.plan.RunCondition, o.row, o.ctx)
		if err != nil {
			return nil, err
		}
		if !v.IsNull() && v.BoolValue() {
			break
		}
		if len(o.plan.PartitionBy) == 0 {
			ok = false
			continue
		}
		o.store.clear()
		for !o.partDone && err == nil {
			_, err = o.nextOfPartition()
		}
		if err == nil {
			ok, err = o.beginPartition()
		}
	}
	n := o.width + len(o.plan.Funcs)
	o.out.row, o.out.hasCTID = o.row[:n:n], false
	if o.wantCTIDs && !o.row[n].IsNull() {
		o.out.hasCTID = true
		o.out.ctidBlock, o.out.ctidOff = uint32(o.row[n].Int>>16), uint16(o.row[n].Int)
	}
	return &o.out, nil
}

// pull is the next row of the child with room for the results, or nil.
func (o *windowOp) pull() (Row, error) {
	if o.eof {
		return nil, nil
	}
	slot, err := o.child.Next()
	if err == EOF {
		o.eof = true
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	o.width = slot.Width()
	n := o.width + len(o.plan.Funcs)
	if o.wantCTIDs {
		n++
	}
	row := appendSlotCells(acquireRow(n)[:0], slot)
	for i := range row {
		if row[i].ArenaID != 0 {
			row[i] = row[i].MaterializeArena()
		}
	}
	row = row[:n]
	if o.wantCTIDs {
		if b, off, ok := slot.TID(); ok {
			row[n-1] = NewIntDatum(int64(b)<<16 | int64(off))
		}
	}
	return row, nil
}

// beginPartition makes the pending row the current one. It is false if there is none.
func (o *windowOp) beginPartition() (bool, error) {
	if o.pending == nil {
		return false, nil
	}
	first := o.pending
	o.pending = nil
	if len(o.plan.PartitionBy) > 0 {
		key, err := o.appendPartitionKey(o.partKey[:0], first)
		if err != nil {
			return false, err
		}
		o.partKey = key
	}
	o.store.clear()
	if err := o.store.append(first); err != nil {
		return false, err
	}
	o.spooled, o.partDone = 1, false
	o.pos, o.row = 0, first
	o.group, o.groupHead, o.groupTail = 0, 0, -1
	o.head.pos, o.head.group, o.head.valid = 0, 0, false
	o.tail.pos, o.tail.group, o.tail.valid = 0, 0, false
	o.aggBase, o.aggUpto = 0, 0
	for i := range o.funcs {
		f := &o.funcs[i]
		f.mark, f.rank, f.ntile = 0, 0, ntile{}
	}
	return true, nil
}

// advance goes to the next row, in this partition or the next one.
func (o *windowOp) advance() (bool, error) {
	pos := o.pos + 1
	if ok, err := o.spool(pos); err != nil {
		return false, err
	} else if !ok {
		return o.beginPartition()
	}
	row, err := o.store.at(&o.cur, pos)
	if err != nil {
		return false, err
	}
	if o.groupNeeded {
		var next bool
		if o.groupTail >= 0 {
			next = pos >= o.groupTail
		} else if same, err := o.samePeer(o.row, row); err != nil {
			return false, err
		} else {
			next = !same
		}
		if next {
			o.group++
			o.groupHead, o.groupTail = pos, -1
		}
	}
	o.pos, o.row = pos, row
	o.head.valid, o.tail.valid = false, false
	return true, nil
}

// spool reads the partition up to row pos and tells whether there is one.
func (o *windowOp) spool(pos int) (bool, error) {
	for o.spooled <= pos && !o.partDone {
		if err := o.spoolOne(); err != nil {
			return false, err
		}
		if o.store.onDisk() {
			// Reading and writing in turn would write the buffer out each time.
			if err := o.spoolAll(); err != nil {
				return false, err
			}
		}
	}
	return pos < o.spooled, nil
}

func (o *windowOp) spoolAll() error {
	for !o.partDone {
		if err := o.spoolOne(); err != nil {
			return err
		}
	}
	return nil
}

func (o *windowOp) spoolOne() error {
	row, err := o.nextOfPartition()
	if row == nil || err != nil {
		return err
	}
	o.spooled++
	return o.store.append(row)
}

// nextOfPartition is the next row of the child if it belongs to the partition.
func (o *windowOp) nextOfPartition() (Row, error) {
	row, err := o.pull()
	if err != nil {
		return nil, err
	}
	if row == nil {
		o.partDone = true
		return nil, nil
	}
	if len(o.plan.PartitionBy) > 0 {
		if o.keyBuf, err = o.appendPartitionKey(o.keyBuf[:0], row); err != nil {
			return nil, err
		}
		if !bytes.Equal(o.keyBuf, o.partKey) {
			o.pending, o.partDone = row, true
			return nil, nil
		}
	}
	return row, nil
}

func (o *windowOp) appendPartitionKey(key []byte, row Row) ([]byte, error) {
	for i, pe := range o.plan.PartitionBy {
		v, err := evalExpr(pe, row, o.ctx)
		if err != nil {
			return nil, err
		}
		if i > 0 {
			key = append(key, 0)
		}
		key = appendDatumKey(key, o.pForms.of(o.ctx, i, v))
	}
	return key, nil
}

// trim gives up the rows that no function reads again.
func (o *windowOp) trim() error {
	keep := o.pos
	for i := range o.funcs {
		keep = min(keep, o.funcs[i].mark)
	}
	if len(o.aggs) > 0 {
		if o.headMoves {
			keep = min(keep, o.aggBase)
		} else {
			keep = min(keep, o.aggUpto)
		}
	}
	if o.frameNeeded && o.frame.Mode != parser.FrameModeRows {
		// The edges must keep up, or nothing could be given up.
		if o.frame.StartKind != parser.FrameBoundUnboundedPreceding {
			head, err := o.frameHead()
			if err != nil {
				return err
			}
			keep = min(keep, head)
		}
		if o.frame.EndKind != parser.FrameBoundUnboundedFollowing && o.frame.EndKind != parser.FrameBoundCurrentRow {
			tail, err := o.frameTail()
			if err != nil {
				return err
			}
			keep = min(keep, tail)
		}
	}
	o.store.trim(keep)
	return nil
}

// eval computes f for the current row, as its C function in windowfuncs.c.
func (o *windowOp) eval(f *windowFunc) (Datum, error) {
	switch f.kind {
	case windowRowNumber:
		f.mark = o.pos
		return NewIntDatum(int64(o.pos) + 1), nil
	case windowRank:
		o.rankUp(f)
		return NewIntDatum(f.rank), nil
	case windowDenseRank:
		f.mark = o.pos
		return NewIntDatum(int64(o.group) + 1), nil
	case windowPercentRank:
		if err := o.spoolAll(); err != nil {
			return Datum{}, err
		}
		o.rankUp(f)
		if o.spooled <= 1 {
			return floatAggDatum(0), nil
		}
		return floatAggDatum(float64(f.rank-1) / float64(o.spooled-1)), nil
	case windowCumeDist:
		if err := o.spoolAll(); err != nil {
			return Datum{}, err
		}
		tail, err := o.groupEnd()
		if err != nil {
			return Datum{}, err
		}
		f.mark = o.pos
		return floatAggDatum(float64(tail) / float64(o.spooled)), nil
	case windowNtile:
		return o.evalNtile(f)
	case windowLag, windowLead:
		return o.evalLagLead(f)
	case windowFirstValue:
		return o.argInFrame(f, 0, false)
	case windowLastValue:
		return o.argInFrame(f, 0, true)
	}
	n, err := evalExpr(f.fn.Args[1], o.row, o.ctx)
	if err != nil || n.IsNull() {
		return NullDatum, err
	}
	if n.Kind != KindInt || n.Int <= 0 {
		return Datum{}, &ExecError{Code: "22016", Message: "argument of nth_value must be greater than zero"}
	}
	return o.argInFrame(f, n.Int-1, false)
}

func (o *windowOp) rankUp(f *windowFunc) {
	if o.pos == 0 || o.groupNeeded && o.pos == o.groupHead {
		f.rank = int64(o.pos) + 1
	}
	f.mark = o.pos
}

func (o *windowOp) evalNtile(f *windowFunc) (Datum, error) {
	if f.bucket == 0 {
		if err := o.spoolAll(); err != nil {
			return Datum{}, err
		}
		n, err := evalExpr(f.fn.Args[0], o.row, o.ctx)
		if err != nil || n.IsNull() {
			return NullDatum, err
		}
		if n.Kind != KindInt || n.Int <= 0 {
			return Datum{}, &ExecError{Code: "22014", Message: "argument of ntile must be greater than zero"}
		}
		total := int64(o.spooled)
		f.bucket, f.boundary = 1, total/n.Int
		if f.boundary <= 0 {
			f.boundary = 1
		} else if f.remainder = total % n.Int; f.remainder != 0 {
			f.boundary++
		}
	}
	f.inBucket++
	if f.boundary < f.inBucket {
		if f.remainder != 0 && f.bucket == f.remainder {
			f.remainder = 0
			f.boundary--
		}
		f.bucket++
		f.inBucket = 1
	}
	return NewIntDatum(f.bucket), nil
}

func (o *windowOp) evalLagLead(f *windowFunc) (Datum, error) {
	args := f.fn.Args
	offset := int64(1)
	if len(args) >= 2 {
		v, err := evalExpr(args[1], o.row, o.ctx)
		if err != nil || v.IsNull() {
			return NullDatum, err
		}
		offset = v.Int
	}
	if f.kind == windowLag {
		offset = -offset
	}
	at := int64(o.pos) + offset
	ok := at >= 0
	if ok {
		var err error
		if ok, err = o.spool(int(at)); err != nil {
			return Datum{}, err
		}
	}
	if !ok {
		if len(args) >= 3 {
			return evalExpr(args[2], o.row, o.ctx)
		}
		return NullDatum, nil
	}
	row, err := o.store.at(&f.rows, int(at))
	if err != nil {
		return Datum{}, err
	}
	if f.fixed {
		f.mark = int(at)
	}
	return evalExpr(args[0], row, o.ctx)
}

// argInFrame is WinGetFuncArgInFrame: the first argument of f for the row that is n
// rows behind the first one of the frame, or n before the last one. Rows that the
// frame excludes do not count.
func (o *windowOp) argInFrame(f *windowFunc, n int64, fromTail bool) (Datum, error) {
	head, err := o.frameHead()
	if err != nil {
		return Datum{}, err
	}
	excl := o.frame.Exclusion
	groupTail := 0
	if excl == parser.FrameExcludeGroup || excl == parser.FrameExcludeTies {
		if groupTail, err = o.groupEnd(); err != nil {
			return Datum{}, err
		}
	}
	var at, mark int
	if !fromTail {
		if n > int64(math.MaxInt-head)/2 {
			return NullDatum, nil
		}
		at = head + int(n)
		mark = at
		switch excl {
		case parser.FrameExcludeCurrentRow:
			if at >= o.pos && o.pos >= head {
				at++
			}
		case parser.FrameExcludeGroup, parser.FrameExcludeTies:
			if at >= o.groupHead && groupTail > head {
				start := max(o.groupHead, head)
				if excl == parser.FrameExcludeGroup {
					at += groupTail - start
				} else if at == start {
					at = o.pos
				} else {
					at += groupTail - start - 1
				}
			}
		}
	} else {
		tail, err := o.frameTail()
		if err != nil {
			return Datum{}, err
		}
		at = tail - 1 - int(n)
		mark = head
		switch excl {
		case parser.FrameExcludeNone:
			mark = at
		case parser.FrameExcludeCurrentRow:
			if at <= o.pos && o.pos < tail {
				at--
			}
		case parser.FrameExcludeGroup, parser.FrameExcludeTies:
			if at < groupTail && o.groupHead < tail {
				end := min(groupTail, tail)
				if excl == parser.FrameExcludeGroup {
					at -= end - o.groupHead
				} else if at == end-1 {
					at = o.pos
				} else {
					at -= end - 1 - o.groupHead
				}
			}
		}
		if at < head {
			return NullDatum, nil
		}
	}
	if ok, err := o.spool(at); !ok || err != nil {
		return NullDatum, err
	}
	row, err := o.store.at(&f.rows, at)
	if err != nil {
		return Datum{}, err
	}
	if in, err := o.inFrame(at, row); in <= 0 || err != nil {
		return NullDatum, err
	}
	if f.fixed {
		f.mark = max(f.mark, mark)
	}
	return evalExpr(f.fn.Args[0], row, o.ctx)
}

// inFrame is row_is_in_frame: 1 if row number at is in the frame, 0 if it is not but a
// later one may be, and -1 if neither it nor a later one is.
func (o *windowOp) inFrame(at int, row Row) (int, error) {
	head, err := o.frameHead()
	if err != nil || at < head {
		return 0, err
	}
	switch fr := &o.frame; {
	case fr.EndKind == parser.FrameBoundUnboundedFollowing:
	case fr.EndKind == parser.FrameBoundCurrentRow && fr.Mode == parser.FrameModeRows:
		if at > o.pos {
			return -1, nil
		}
	case fr.EndKind == parser.FrameBoundCurrentRow:
		if at <= o.pos || len(o.plan.OrderBy) == 0 {
			break
		}
		if o.groupTail >= 0 {
			if at >= o.groupTail {
				return -1, nil
			}
		} else if same, err := o.samePeer(row, o.row); err != nil {
			return 0, err
		} else if !same {
			return -1, nil
		}
	case fr.Mode == parser.FrameModeRows:
		off := o.frameEndOff
		if fr.EndKind == parser.FrameBoundOffsetPreceding {
			off = -off
		}
		if int64(at-o.pos) > off {
			return -1, nil
		}
	default:
		tail, err := o.frameTail()
		if err != nil {
			return 0, err
		}
		if at >= tail {
			return -1, nil
		}
	}
	switch o.frame.Exclusion {
	case parser.FrameExcludeCurrentRow:
		if at == o.pos {
			return 0, nil
		}
	case parser.FrameExcludeGroup, parser.FrameExcludeTies:
		if at == o.pos && o.frame.Exclusion == parser.FrameExcludeTies {
			break
		}
		if at >= o.groupHead {
			tail, err := o.groupEnd()
			if err != nil {
				return 0, err
			}
			if at < tail {
				return 0, nil
			}
		}
	}
	return 1, nil
}

// groupEnd is the first row behind the peers of the current one.
func (o *windowOp) groupEnd() (int, error) {
	if len(o.plan.OrderBy) == 0 {
		err := o.spoolAll()
		return o.spooled, err
	}
	for at := o.pos + 1; o.groupTail < 0; at++ {
		ok, err := o.spool(at)
		if err != nil {
			return 0, err
		}
		if ok {
			row, err := o.store.at(&o.groupRows, at)
			if err != nil {
				return 0, err
			}
			if ok, err = o.samePeer(row, o.row); err != nil {
				return 0, err
			}
		}
		if !ok {
			o.groupTail = at
		}
	}
	return o.groupTail, nil
}

// frameHead is update_frameheadpos.
func (o *windowOp) frameHead() (int, error) {
	e := &o.head
	if e.valid {
		return e.pos, nil
	}
	fr := &o.frame
	switch {
	case fr.StartKind == parser.FrameBoundUnboundedPreceding:
		e.pos = 0
	case fr.StartKind == parser.FrameBoundCurrentRow:
		e.pos = o.groupHead
		if fr.Mode == parser.FrameModeRows {
			e.pos = o.pos
		}
	default:
		following := fr.StartKind == parser.FrameBoundOffsetFollowing
		var err error
		if fr.Mode == parser.FrameModeRows {
			err = o.edgeAtRow(e, o.frameStartOff, following, 0)
		} else if fr.Mode == parser.FrameModeGroups {
			err = o.edgeAtGroup(e, o.frameStartOff, following, 0)
		} else {
			err = o.edgeInRange(e, o.rangeStartReached)
		}
		if err != nil {
			return 0, err
		}
	}
	e.valid = true
	return e.pos, nil
}

// frameTail is update_frametailpos: the first row behind the frame.
func (o *windowOp) frameTail() (int, error) {
	e := &o.tail
	if e.valid {
		return e.pos, nil
	}
	fr := &o.frame
	var err error
	switch {
	case fr.EndKind == parser.FrameBoundUnboundedFollowing:
		err = o.spoolAll()
		e.pos = o.spooled
	case fr.EndKind == parser.FrameBoundCurrentRow:
		if fr.Mode == parser.FrameModeRows {
			e.pos = o.pos + 1
		} else {
			e.pos, err = o.groupEnd()
		}
	default:
		following := fr.EndKind == parser.FrameBoundOffsetFollowing
		if fr.Mode == parser.FrameModeRows {
			err = o.edgeAtRow(e, o.frameEndOff, following, 1)
		} else if fr.Mode == parser.FrameModeGroups {
			err = o.edgeAtGroup(e, o.frameEndOff, following, 1)
		} else {
			err = o.edgeInRange(e, o.rangeEndReached)
		}
	}
	if err != nil {
		return 0, err
	}
	e.valid = true
	return e.pos, nil
}

// edgeAtRow moves e off rows away from the current one, plus behind, but not out of
// the partition.
func (o *windowOp) edgeAtRow(e *frameEdge, off int64, following bool, behind int) error {
	if !following {
		e.pos = int(max(int64(o.pos)-off+int64(behind), 0))
		return nil
	}
	at := math.MaxInt
	if off < int64(math.MaxInt-o.pos-behind) {
		at = o.pos + int(off) + behind
	}
	if at > o.pos+1 {
		if _, err := o.spool(at - 1); err != nil {
			return err
		}
		at = min(at, o.spooled)
	}
	e.pos = at
	return nil
}

// edgeAtGroup moves e on to the peer group off groups away from the current one, plus
// behind.
func (o *windowOp) edgeAtGroup(e *frameEdge, off int64, following bool, behind int64) error {
	group := int64(o.group) + behind
	if !following {
		group -= off
	} else if group > math.MaxInt64-off {
		group = math.MaxInt64
	} else {
		group += off
	}
	for int64(e.group) < group {
		ok, err := o.spool(e.pos)
		if !ok || err != nil {
			return err
		}
		before, err := o.store.at(&e.rows, e.pos)
		if err != nil {
			return err
		}
		e.pos++
		if ok, err = o.spool(e.pos); !ok || err != nil {
			return err
		}
		row, err := o.store.at(&e.rows, e.pos)
		if err != nil {
			return err
		}
		same, err := o.samePeer(before, row)
		if err != nil {
			return err
		}
		if !same {
			e.group++
		}
	}
	return nil
}

// edgeInRange moves e on to the first row that reached accepts for the current one.
func (o *windowOp) edgeInRange(e *frameEdge, reached func(val, cur Datum, desc, nullsFirst bool) (bool, error)) error {
	key := &o.plan.OrderBy[0]
	cur, err := evalExpr(key.Expr, o.row, o.ctx)
	if err != nil {
		return err
	}
	for ; ; e.pos++ {
		ok, err := o.spool(e.pos)
		if !ok || err != nil {
			return err
		}
		row, err := o.store.at(&e.rows, e.pos)
		if err != nil {
			return err
		}
		val, err := evalExpr(key.Expr, row, o.ctx)
		if err != nil {
			return err
		}
		if ok, err = reached(val, cur, key.Desc, key.NullsFirst); ok || err != nil {
			return err
		}
	}
}

// evalAggregates is eval_windowaggregates.
func (o *windowOp) evalAggregates() error {
	head, err := o.frameHead()
	if err != nil {
		return err
	}
	fr := &o.frame
	restart := o.pos == 0 || !frameAggIncremental ||
		fr.Exclusion != parser.FrameExcludeNone || o.aggUpto <= head
	// The frame of the row before is this one's too if it contains the row and ends
	// with the partition or with the peers.
	if restart || head != o.aggBase || o.aggUpto <= o.pos ||
		fr.EndKind != parser.FrameBoundUnboundedFollowing && fr.EndKind != parser.FrameBoundCurrentRow {
		if err := o.moveFrameHead(head, restart); err != nil {
			return err
		}
	}
	for i := range o.aggs {
		o.row[o.width+o.aggs[i].cell] = o.aggs[i].result
	}
	return nil
}

// moveFrameHead takes the rows before the new head out of the aggregates, starts those
// again that cannot do it, and aggregates the frame. restart is for all of them.
func (o *windowOp) moveFrameHead(head int, restart bool) error {
	restarts, moved := 0, head != o.aggBase
	for i := range o.aggs {
		a := &o.aggs[i]
		if a.restart = restart || moved && a.moving == nil; a.restart {
			restarts++
		}
	}
	for ; o.aggBase < head && restarts < len(o.aggs); o.aggBase++ {
		row, err := o.store.at(&o.leaving, o.aggBase)
		if err != nil {
			return err
		}
		o.argSlot.row = row
		for i := range o.aggs {
			a := &o.aggs[i]
			if a.restart {
				continue
			}
			ok, err := o.removeRow(a)
			if err != nil {
				return err
			}
			if !ok {
				a.restart = true
				restarts++
			}
		}
	}
	o.aggBase = head
	contained := o.aggUpto
	if restarts > 0 {
		o.aggUpto = head
		for i := range o.aggs {
			if o.aggs[i].restart {
				o.aggs[i].reset()
			}
		}
	}
	return o.aggregateFrame(contained, restarts > 0 || moved)
}

// aggregateFrame adds the rows from aggUpto to the end of the frame. The rows before
// contained are only new to the aggregates that start again.
func (o *windowOp) aggregateFrame(contained int, changed bool) error {
	for ; ; o.aggUpto++ {
		if o.aggUpto&1023 == 1023 && o.ctx.Ctx != nil {
			if err := o.ctx.Ctx.Err(); err != nil {
				return statementCanceled(err)
			}
		}
		ok, err := o.spool(o.aggUpto)
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		row, err := o.store.at(&o.aggRows, o.aggUpto)
		if err != nil {
			return err
		}
		in, err := o.inFrame(o.aggUpto, row)
		if err != nil {
			return err
		}
		if in < 0 {
			break
		}
		if in == 0 {
			continue
		}
		changed = true
		o.argSlot.row = row
		for i := range o.aggs {
			a := &o.aggs[i]
			if !a.restart && o.aggUpto < contained {
				continue
			}
			if err := o.addRow(a); err != nil {
				return err
			}
		}
	}
	if o.frame.EndKind == parser.FrameBoundCurrentRow && o.frame.Mode != parser.FrameModeRows && o.aggUpto > o.pos {
		o.groupTail = o.aggUpto // the loop has looked at all peers
	}
	if !changed {
		return nil
	}
	for i := range o.aggs {
		a := &o.aggs[i]
		var err error
		if a.result, err = o.result(a); err != nil {
			return err
		}
	}
	return nil
}

// resolveFrameOffsets is calculate_frame_offsets. It runs also for an empty input, as
// ExecWindowAgg does it before it looks for a row.
func (o *windowOp) resolveFrameOffsets() (err error) {
	fr := &o.frame
	if fr.StartOffset != nil {
		if fr.Mode == parser.FrameModeRange {
			o.frameStartOffDatum, err = o.resolveRangeOffset(fr.StartOffset, "starting")
		} else {
			o.frameStartOff, err = o.resolveFrameOffset(fr.StartOffset, "starting")
		}
	}
	if fr.EndOffset != nil && err == nil {
		if fr.Mode == parser.FrameModeRange {
			o.frameEndOffDatum, err = o.resolveRangeOffset(fr.EndOffset, "ending")
		} else {
			o.frameEndOff, err = o.resolveFrameOffset(fr.EndOffset, "ending")
		}
	}
	return err
}

// isFrameAggWindowFunc reports whether name is an ordinary aggregate
// usable as a window function over an explicit frame (sum/count/avg/
// min/max/var_pop/stddev/array_agg/...). PostgreSQL has no allow-list
// here — any pg_aggregate is window-capable
// (postgres/src/backend/parser/parse_agg.c:transformWindowFuncCall) —
// so this delegates to isKnownAggregate
// (operators_ddl_partition.go:899), the executor package's existing
// complete aggregate-name set, rather than keeping a 7th stale copy.
// M0134-0022b.
func isFrameAggWindowFunc(name string) bool {
	return isKnownAggregate(strings.ToLower(name))
}

// windowFuncToAggregateCall adapts a planner.WindowFunc (sum/count/avg/
// min/max only) into the planner.AggregateCall shape applyAgg/finishAgg
// expect, so window aggregates share the exact ordinary-aggregate
// accumulator instead of a second implementation that could drift.
func windowFuncToAggregateCall(fn optimizer.WindowFunc) optimizer.AggregateCall {
	call := optimizer.AggregateCall{
		Name:            fn.Name,
		Star:            fn.Star,
		Type:            fn.Type,
		InputType:       fn.InputType,
		Filter:          fn.Filter,
		SharedStateSlot: -1,
		UserAgg:         fn.UserAgg,
		ExplicitArray:   fn.ExplicitArray,
	}
	if !fn.Star && len(fn.Args) > 0 {
		call.Arg = fn.Args[0]
	}
	if !fn.Star && len(fn.Args) > 1 {
		call.Arg2 = fn.Args[1]
	}
	if len(fn.Args) > 2 {
		call.ExtraArgs = fn.Args[2:]
	}
	return call
}

// resolveFrameOffset evaluates a frame's PRECEDING/FOLLOWING offset
// expression once (mirrors limitOp.Open's LIMIT/OFFSET evaluation —
// PG disallows column/aggregate/window-function references in a frame
// offset for exactly this reason: it's a constant for the whole
// query, not a per-row value). label is "starting" or "ending" to
// match nodeWindowAgg.c's exact error wording.
func (o *windowOp) resolveFrameOffset(expr optimizer.Expr, label string) (int64, error) {
	v, err := evalExpr(expr, nil, o.ctx)
	if err != nil {
		return 0, err
	}
	if v.IsNull() {
		return 0, &ExecError{Code: "22004", Message: fmt.Sprintf("frame %s offset must not be null", label)}
	}
	if v.Kind != KindInt {
		return 0, &ExecError{Code: "42804", Message: fmt.Sprintf("frame %s offset must be integer", label)}
	}
	if v.Int < 0 {
		return 0, &ExecError{Code: "22013", Message: fmt.Sprintf("frame %s offset must not be negative", label)}
	}
	return v.Int, nil
}

// rangeStartReached reports whether the candidate row's ORDER BY value val
// is the frame head for the current row's value cur, mirroring the break
// condition of nodeWindowAgg.c's update_frameheadpos RANGE loop.
func (o *windowOp) rangeStartReached(val, cur Datum, desc, nullsFirst bool) (bool, error) {
	if val.IsNull() || cur.IsNull() {
		if nullsFirst {
			// stop (frame head) unless head is null while cur is not
			return !val.IsNull() || cur.IsNull(), nil
		}
		return val.IsNull() || !cur.IsNull(), nil
	}
	// sub = START_OFFSET_PRECEDING (CURRENT ROW == offset 0 preceding);
	// less = false; flip both if DESC.
	sub := o.frame.StartKind != parser.FrameBoundOffsetFollowing
	less := false
	if desc {
		sub = !sub
		less = true
	}
	return o.inRange(val, cur, o.frameStartOffDatum, sub, less)
}

// rangeEndReached reports whether the candidate row's ORDER BY value val is
// the frame tail (first row past the frame end) for the current row's value
// cur, mirroring update_frametailpos's RANGE loop (which breaks when the
// in_range predicate first turns false).
func (o *windowOp) rangeEndReached(val, cur Datum, desc, nullsFirst bool) (bool, error) {
	if val.IsNull() || cur.IsNull() {
		if nullsFirst {
			return !val.IsNull(), nil
		}
		return !cur.IsNull(), nil
	}
	// sub = END_OFFSET_PRECEDING (CURRENT ROW == offset 0 preceding);
	// less = true; flip both if DESC.
	sub := o.frame.EndKind != parser.FrameBoundOffsetFollowing
	less := true
	if desc {
		sub = !sub
		less = false
	}
	in, err := o.inRange(val, cur, o.frameEndOffDatum, sub, less)
	if err != nil {
		return false, err
	}
	// The scan advances while the row is still in range; it stops at the
	// first row that is NOT in range (the exclusive frame tail).
	return !in, nil
}

// inRange implements PostgreSQL's in_range(val, base, offset, sub, less):
// sum = base∓offset (sub subtracts), result = val<=sum (less) or val>=sum.
// offset is nil for a CURRENT ROW bound, where sum degenerates to base.
func (o *windowOp) inRange(val, base, offset Datum, sub, less bool) (bool, error) {
	if offset.Kind == KindString && (base.Kind == KindTime || base.Kind == KindInterval) {
		// An untyped offset of a date/time or interval column is an interval
		// (in_range_timestamp_interval, in_range_interval_interval and their
		// siblings), checked for a negative size as they check it.
		// M0150-0052.
		iv, err := evalCast(offset, "interval", o.rangePos(), o.ctx)
		if err != nil {
			return false, err
		}
		if rangeOffsetNegative(iv) {
			return false, &ExecError{Code: "22013", Message: "invalid preceding or following size in window function"}
		}
		offset = iv
	}
	if base.Kind == KindInt && offset.Kind == KindString {
		// in_range_int4_int4: the untyped offset is an integer.
		p := tryParseStringAs(KindInt, offset.StringValue())
		if p.Kind != KindInt {
			return false, &ExecError{Code: "22P02", Pos: o.rangePos(), Message: fmt.Sprintf("invalid input syntax for type integer: \"%s\"", offset.StringValue())}
		}
		offset = p
	}
	if numericRangeOperand(base) && !offset.IsNull() {
		var err error
		if offset, err = numericRangeOffset(offset); err != nil {
			return false, err
		}
		if result, handled := numericSpecialInRange(val, base, offset, sub, less); handled {
			return result, nil
		}
	}
	sum := base
	if !offset.IsNull() {
		op := parser.OpAdd
		if sub {
			op = parser.OpSub
		}
		var err error
		sum, err = evalBinary(op, base, offset, o.rangePos(), nil)
		if err != nil {
			return false, err
		}
	}
	cmp, err := compareDatum(val, sum, o.rangePos())
	if err != nil {
		return false, err
	}
	if less {
		return cmp <= 0, nil
	}
	return cmp >= 0, nil
}

// rangePos returns a parse position for RANGE arithmetic/comparison error
// messages: the offset expression's position when present, else the single
// ORDER BY expression's, else 0.
func (o *windowOp) rangePos() int {
	if o.frame.StartOffset != nil {
		return o.frame.StartOffset.Pos()
	}
	if o.frame.EndOffset != nil {
		return o.frame.EndOffset.Pos()
	}
	if len(o.plan.OrderBy) > 0 {
		return o.plan.OrderBy[0].Expr.Pos()
	}
	return 0
}

// resolveRangeOffset evaluates a RANGE frame offset once, keeping its native
// type (numeric/float/interval), and enforces PG's non-null (22004) and
// non-negative (22013) checks.
func (o *windowOp) resolveRangeOffset(expr optimizer.Expr, label string) (Datum, error) {
	v, err := evalExpr(expr, nil, o.ctx)
	if err != nil {
		return Datum{}, err
	}
	if v.IsNull() {
		return Datum{}, &ExecError{Code: "22004", Message: fmt.Sprintf("frame %s offset must not be null", label)}
	}
	if rangeOffsetNegative(v) {
		return Datum{}, &ExecError{Code: "22013", Message: "invalid preceding or following size in window function"}
	}
	return v, nil
}

// rangeOffsetNegative reports whether a RANGE offset value is negative,
// which PostgreSQL rejects in every type's in_range function.
func rangeOffsetNegative(v Datum) bool {
	switch v.Kind {
	case KindInt:
		return v.Int < 0
	case KindNumeric:
		// float8/float4 offsets are also carried as KindNumeric in v0.
		z := numericFromInt(0)
		cmp, err := compareDatum(v, z, 0)
		return err == nil && cmp < 0
	case KindInterval:
		// PostgreSQL's in_range_interval_interval rejects the offset when
		// interval_sign(offset) < 0 — the sign of the *linear span*
		// span = time_micros + (months*30 + days)*USECS_PER_DAY — NOT the sign
		// of any individual component (timestamp.c: interval_cmp_value). So
		// '1 mon -10 days' (a +20-day span) is a valid, positive offset even
		// though its day field is negative. Mirror interval_cmp_value via the
		// same overflow-safe day/frac decomposition compareDatum already uses
		// for interval ordering: days carries the whole-day part, frac the
		// sub-day microsecond remainder, and the sign of the whole equals the
		// sign of days when nonzero (|frac| < usecsPerDay) else the sign of frac.
		days := int64(v.IntervalMonthsValue())*30 + int64(v.IntervalDaysValue()) + v.IntervalMicrosValue()/usecsPerDay
		frac := v.IntervalMicrosValue() % usecsPerDay
		if days != 0 {
			return days < 0
		}
		return frac < 0
	}
	return false
}

func (o *windowOp) samePeer(prev, cur Row) (bool, error) {
	if len(o.plan.OrderBy) == 0 {
		return true, nil
	}
	for i, ok := range o.plan.OrderBy {
		a, err := evalExpr(ok.Expr, prev, o.ctx)
		if err != nil {
			return false, err
		}
		b, err := evalExpr(ok.Expr, cur, o.ctx)
		if err != nil {
			return false, err
		}
		if a.IsNull() || b.IsNull() {
			if a.IsNull() && b.IsNull() {
				continue
			}
			return false, nil
		}
		a, b = o.obForms.of(o.ctx, i, a), o.obForms.of(o.ctx, i, b)
		cmp, err := compareSortValues(o.ctx, ok.Expr, a, b, ok.Expr.Pos())
		if err != nil {
			return false, err
		}
		if cmp != 0 {
			return false, nil
		}
	}
	return true, nil
}

// numericRangeOperand reports whether d is a value of a numeric or float
// ORDER BY column: a number or one of the specials NaN / ±Infinity, which
// goopg carries as their output text.
func numericRangeOperand(d Datum) bool {
	switch d.Kind {
	case KindInt, KindNumeric:
		return true
	}
	return numericSpecialOf(d) != numFinite
}

// numericRangeOffset gives an untyped offset of a numeric or float RANGE frame
// the column's type, as parse analysis resolves the in_range support function
// (RANGE BETWEEN 'inf' PRECEDING ...), and rejects a NaN or -Infinity offset
// with 22013 as in_range_numeric_numeric / in_range_float8_float8 do.
// M0150-0052.
func numericRangeOffset(offset Datum) (Datum, error) {
	if offset.Kind == KindString {
		if sp, ok := numericSpecialDatum(offset.StringValue()); ok {
			offset = sp
		} else if p := tryParseStringAs(KindNumeric, offset.StringValue()); p.Kind == KindNumeric {
			offset = p
		}
	}
	if k := numericSpecialOf(offset); k == numNaN || k == numNInf {
		return Datum{}, &ExecError{Code: "22013", Message: "invalid preceding or following size in window function"}
	}
	return offset, nil
}

// numericSpecialInRange is the part of in_range_numeric_numeric (numeric.c)
// and in_range_float8_float8 (float.c) that deals with NaN and infinite
// values: NaN sorts after everything, an infinite offset makes base ± offset
// infinite (or NaN, then every row is in range), and with a finite offset an
// infinite val or base decides alone. handled is false when none of val,
// base and offset is special; the ordinary base ± offset comparison then
// runs. M0150-0052.
func numericSpecialInRange(val, base, offset Datum, sub, less bool) (result, handled bool) {
	vk, bk, ok := numericSpecialOf(val), numericSpecialOf(base), numericSpecialOf(offset)
	switch {
	case vk == numNaN:
		if bk == numNaN {
			return true, true // NaN = NaN
		}
		return !less, true // NaN > non-NaN
	case bk == numNaN:
		return less, true // non-NaN < NaN
	case ok == numPInf:
		if (sub && bk == numPInf) || (!sub && bk == numNInf) {
			return true, true // base ± offset would be NaN: every val
		}
		if sub { // base - offset is -Infinity
			if less {
				return vk == numNInf, true
			}
			return true, true
		}
		// base + offset is +Infinity
		if less {
			return true, true
		}
		return vk == numPInf, true
	case vk == numPInf:
		if bk == numPInf {
			return true, true
		}
		return !less, true
	case vk == numNInf:
		if bk == numNInf {
			return true, true
		}
		return less, true
	case bk == numNInf:
		return !less, true // finite > -Infinity
	case bk == numPInf:
		return less, true // finite < +Infinity
	}
	return false, false
}
