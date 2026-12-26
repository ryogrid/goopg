package executor

import (
	"errors"
	"iter"

	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/utils/activity"
)

// returnedTable says which partitions or children of parent the changed row and its
// old version are in.
type returnedTable struct{ parent, row, old uint32 }

// returned gives out what RETURNING makes of the rows of a statement that changes
// data. The operators change all rows at the first call, and the results wait
// here. A data-modifying WITH query is different: ExecModifyTable stops after
// each row, so that the main query, or a trigger that it fires, sees the rows
// changed so far. steps asks for that.
type returned struct {
	done    bool
	retRows []Row
	retIdx  int

	stepwise bool
	yield    func(Row) bool
	pull     func() (Row, error, bool)
	stop     func()
}

var errStepsEnded = errors.New("executor: the statement ended before its WITH query")

func (r *returned) steps() { r.stepwise = true }

func (r *returned) add(row Row) error {
	switch {
	case r.yield == nil:
		r.retRows = append(r.retRows, row)
	case !r.yield(row):
		return errStepsEnded
	}
	return nil
}

// nextReturned returns the next row. work does the whole statement and calls add.
func (r *returned) nextReturned(schema optimizer.Schema, work func() error) (TupleSlot, error) {
	if r.stepwise {
		return r.step(schema, work)
	}
	if !r.done {
		r.done = true
		if err := work(); err != nil {
			return nil, err
		}
	}
	if r.retIdx >= len(r.retRows) {
		return nil, EOF
	}
	r.retIdx++
	return SlotFromRow(schema, r.retRows[r.retIdx-1]), nil
}

// step runs work as a coroutine up to the next row.
func (r *returned) step(schema optimizer.Schema, work func() error) (TupleSlot, error) {
	if r.done {
		return nil, EOF
	}
	if r.pull == nil {
		reg, proc, tracked := activity.LookupCurrentGoroutine()
		r.pull, r.stop = iter.Pull2(func(yield func(Row, error) bool) {
			if tracked { // what it waits for is what the session waits for
				activity.SetCurrentGoroutine(reg, proc)
				defer activity.ClearCurrentGoroutine()
			}
			r.yield = func(row Row) bool { return yield(row, nil) }
			if err := work(); err != nil && err != errStepsEnded {
				yield(nil, err)
			}
		})
	}
	row, err, ok := r.pull()
	if !ok || err != nil {
		r.endSteps()
		if err == nil {
			err = EOF
		}
		return nil, err
	}
	return SlotFromRow(schema, row), nil
}

// endSteps unwinds the statement if it has not come to its end.
func (r *returned) endSteps() {
	r.done = true
	if r.stop != nil {
		r.stop()
	}
}

// contextState is what of a Context belongs to the query that runs, not to the
// statement or the session.
type contextState struct {
	snap        transam.Snapshot
	cid         storage.CommandId
	outerRows   []Row
	outerTIDs   []outerTID
	cteRows     cteCache
	workTables  map[*optimizer.WorkTable]*workTable
	multiAssign map[uintptr][]Datum
	direct      map[*optimizer.ForeignScan]*foreignChangeOp
}

// queryState is the state in which a WITH query starts: it reads nothing of the
// query that asks for its rows.
func queryState(ctx *Context) *contextState {
	return &contextState{snap: ctx.Snap, cid: ctx.CmdID, cteRows: ctx.CTERowCache}
}

func (s *contextState) swap(ctx *Context) {
	ctx.Snap, s.snap = s.snap, ctx.Snap
	ctx.CmdID, s.cid = s.cid, ctx.CmdID
	ctx.OuterRows, s.outerRows = s.outerRows, ctx.OuterRows
	ctx.outerTIDs, s.outerTIDs = s.outerTIDs, ctx.outerTIDs
	ctx.CTERowCache, s.cteRows = s.cteRows, ctx.CTERowCache
	ctx.workTables, s.workTables = s.workTables, ctx.workTables
	ctx.MultiAssignSubqCache, s.multiAssign = s.multiAssign, ctx.MultiAssignSubqCache
	ctx.directTargets, s.direct = s.direct, ctx.directTargets
}
