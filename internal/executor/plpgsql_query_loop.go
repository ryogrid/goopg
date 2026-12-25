package executor

import (
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// queryLoop is the pinned portal of FOR ... IN query LOOP (exec_for_query).
type queryLoop struct {
	ctx      *Context // of the function
	portal   *Context // of the query: it keeps the command id that the loop started with
	routine  *catalog.Routine
	op       Operator // nil: all rows are in rows
	schema   optimizer.Schema
	rows     []queryLoopRow
	batch    int
	readOnly bool // PORTAL_ONE_SELECT
}

type queryLoopRow struct {
	row    Row
	schema optimizer.Schema
}

// openQueryLoop runs the plan of stmt as far as PostgreSQL does before the first round.
func openQueryLoop(ctx *Context, r *catalog.Routine, stmt parser.Stmt, plan optimizer.Node) (*queryLoop, error) {
	op, err := buildStatementScoped(plan)
	if err != nil {
		return nil, err
	}
	l := &queryLoop{ctx: ctx, portal: NewPortalContext(ctx), routine: r, op: op, schema: op.Schema(), batch: 10}
	if ctx.cmdCounterExt == nil {
		l.portal.cmdCounterExt = &ctx.cmdCounter
	}
	if ctx.PLpgSQLCommitChain != nil {
		l.batch = 1 // not atomic
	}
	if sel, ok := stmt.(*parser.SelectStmt); ok {
		l.readOnly = sel.With == nil || !slices.ContainsFunc(sel.With.CTEs, func(c *parser.CommonTableExpr) bool { return c.DMLBody != nil })
	}
	if err := op.Open(l.portal); err != nil {
		l.close()
		return nil, err
	}
	n := l.batch
	if !l.readOnly {
		n = -1
	}
	if err := l.fetch(n); err != nil {
		l.close()
		return nil, err
	}
	if l.batch > 1 {
		l.batch = 50
	}
	return l, nil
}

// fetch reads n more rows, or all if n < 0.
func (l *queryLoop) fetch(n int) error {
	defer func() {
		l.forwardMessages()
		routineCommandCounterIncrement(l.ctx, l.routine) // the body sees what functions of the query did
	}()
	l.portal.Ctx = l.ctx.Ctx
	for ; l.op != nil && n != 0; n-- {
		slot, err := l.op.Next()
		if err == EOF {
			l.close()
			return nil
		}
		if err != nil {
			return err
		}
		var r queryLoopRow
		if slot != nil && slot.Schema() != nil {
			r = queryLoopRow{cloneRowOwned(slotRow(slot)), slot.Schema()}
		}
		l.rows = append(l.rows, r)
	}
	return nil
}

func (l *queryLoop) next() (r queryLoopRow, more bool, err error) {
	if len(l.rows) == 0 {
		l.rows = nil
		if err := l.fetch(l.batch); err != nil || len(l.rows) == 0 {
			return r, false, err
		}
	}
	r, l.rows = l.rows[0], l.rows[1:]
	return r, true, nil
}

func (l *queryLoop) forwardMessages() {
	p := l.portal
	l.ctx.Notices = append(l.ctx.Notices, p.Notices...)
	l.ctx.NoticesWithDetail = append(l.ctx.NoticesWithDetail, p.NoticesWithDetail...)
	l.ctx.Warnings = append(l.ctx.Warnings, p.Warnings...)
	p.Notices, p.NoticesWithDetail, p.Warnings = nil, nil, nil
}

func (l *queryLoop) close() {
	if l.op == nil {
		return
	}
	_ = l.op.Close()
	l.op = nil
	l.portal.CloseSubPlans()
	l.portal.ReleaseSpillFiles()
	l.forwardMessages()
}

// holdQueryLoops is HoldPinnedPortals: the loops around a COMMIT or ROLLBACK read the
// rest of their rows while the transaction is there.
func (c *Context) holdQueryLoops() error {
	for _, l := range c.queryLoops {
		if !l.readOnly {
			return &ExecError{Code: "55000", Message: "cannot perform transaction commands inside a cursor loop that is not read-only"}
		}
		if err := l.fetch(-1); err != nil {
			return err
		}
	}
	return nil
}
