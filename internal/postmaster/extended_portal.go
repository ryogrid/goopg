package postmaster

import (
	"bytes"
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/libpq"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/utils/errcodes"
	"github.com/goopg/goopg/internal/utils/misc"
)

// resultRows takes the rows of an Execute: to the client, or into a store if they
// have to wait (FillPortalStore).
type resultRows struct {
	w     *libpq.FrameWriter
	ctx   *executor.Context
	sch   optimizer.Schema
	out   *executor.RowOutput
	enc   int32
	store *executor.RowStore
	n     int
	cells [][]byte
	buf   []byte
}

func newResultRows(ctx *executor.Context, w *libpq.FrameWriter, schema optimizer.Schema, keep bool) *resultRows {
	r := &resultRows{w: w, ctx: ctx, sch: schema, out: schemaOutput(ctx, schema), enc: resultEncoding(ctx.GetSetting)}
	if keep {
		r.store = executor.NewRowStore(executor.NewPortalContext(ctx), len(schema))
	}
	return r
}

func (r *resultRows) put(row executor.Row) error {
	if err := executor.CheckDisplayable(r.sch, row); err != nil {
		return err
	}
	r.out.NextRow()
	r.n++
	if r.store == nil {
		cells, buf := r.w.DataRowScratch(len(row))
		cells, buf = encodeCells(r.out, row, cells, buf)
		return r.w.PutDataRowScratch(convertCells(cells, r.enc), buf)
	}
	r.cells, r.buf = encodeCells(r.out, row, r.cells[:0], r.buf[:0])
	own := bytes.Clone(r.buf)
	kept := make(executor.Row, len(row))
	at := 0
	for i, c := range r.cells {
		if c != nil {
			kept[i] = executor.NewBytesDatum(own[at : at+len(c) : at+len(c)])
			at += len(c)
		}
	}
	return r.store.Append(executor.SlotFromRow(r.sch, kept), nil)
}

// encodeCells appends the cells of row, whose bytes go to buf. A NULL is nil.
func encodeCells(out *executor.RowOutput, row executor.Row, cells [][]byte, buf []byte) ([][]byte, []byte) {
	for i, d := range row {
		if d.IsNull() {
			cells = append(cells, nil)
			continue
		}
		start := len(buf)
		buf = out.Append(buf, i, d)
		cell := buf[start:]
		if cell == nil {
			cell = []byte{} // an empty value in an empty buffer is not NULL
		}
		cells = append(cells, cell)
	}
	return cells, buf
}

// changesRows tells whether the rows of a statement have to wait until it is over
// (PORTAL_ONE_RETURNING, PORTAL_ONE_MOD_WITH).
func changesRows(node optimizer.Node) bool {
	switch node.(type) {
	case *optimizer.Insert, *optimizer.Update, *optimizer.Delete, *optimizer.Merge, *optimizer.CTEDMLPrefix:
		return true
	}
	return false
}

// onlyReads tells whether a statement is a SELECT that returns rows
// (PORTAL_ONE_SELECT).
func onlyReads(node optimizer.Node) bool {
	switch node.(type) {
	case *optimizer.DDL, *optimizer.Transaction, *optimizer.Utility, *optimizer.Checkpoint, *optimizer.Explain, *optimizer.Call, *optimizer.Copy:
		return false
	}
	return !changesRows(node) && node.Output() != nil
}

// unnamedPortal is the name under which the cursor of the unnamed portal is kept.
const unnamedPortal = "\x00"

func portalCursorName(name string) string {
	if name == "" {
		return unnamedPortal
	}
	return name
}

// openPortal starts a SELECT of which the client asks for the first rows only. Its
// plan stays open like that of a cursor.
func openPortal(ectx *executor.Context, connTx *connTxState, portal *portalState, node optimizer.Node) error {
	name := portalCursorName(portal.Name)
	cur := connTx.cursorCreate(name, portal.Statement.Query, parser.CursorNoScroll, connTx.Session())
	// ExecutePlan does not start workers for a plan that is not run to its end.
	workers := ectx.MaxParallelWorkers
	ectx.MaxParallelWorkers = 0
	err := startPortal(ectx, cur, node, nil, connTx.SessCtx)
	ectx.MaxParallelWorkers = workers
	if err != nil {
		_ = connTx.cursorClose(name)
		return err
	}
	portal.cur = cur
	return nil
}

// runPortal sends the next rows of an open portal, all if limit is 0.
func (s *Server) runPortal(ctx context.Context, w *libpq.FrameWriter, ectx *executor.Context, portal *portalState, limit int32) (*extendedQueryResult, error) {
	cur := portal.cur
	if cur.failed {
		return nil, portalNotRunnable(portal.Name)
	}
	rows := newResultRows(ectx, w, cur.Schema, false)
	for limit <= 0 || rows.n < int(limit) {
		got, err := cur.run(ctx, ectx, true, 1, false)
		if err == nil && got.n == 0 {
			break
		}
		var row executor.Row
		if err == nil {
			row, err = got.row(0)
		}
		if err == nil {
			err = rows.put(row)
		}
		if err != nil {
			cur.failed = true
			return nil, err
		}
	}
	return &extendedQueryResult{Fields: []libpq.FieldDescription{}, CommandTag: "SELECT 0", sent: rows.n, suspended: limit > 0 && rows.n == int(limit)}, nil
}

func portalNotRunnable(name string) *executor.ExecError {
	return &executor.ExecError{Code: "55000", Message: fmt.Sprintf("portal \"%s\" cannot be run", name)}
}

func noPortal(name string) *extendedMessageError {
	return &extendedMessageError{
		Code:    errcodes.InvalidCursorName,
		Message: fmt.Sprintf("portal %q does not exist", name),
		Routine: "postmaster.handleExecuteFrame",
	}
}

// sendResult sends what a portal has for an Execute after its statement was run.
func (s *Server) sendResult(w *libpq.FrameWriter, sess *misc.SessionRegistry, portal *portalState, limit int32) (*extendedMessageError, error) {
	res := portal.Result
	if res.Empty {
		return nil, w.WriteEmptyQueryResponse()
	}
	if res.Fields == nil {
		return nil, w.WriteCommandComplete(res.CommandTag)
	}
	n, suspended := res.sent, res.suspended
	res.sent, res.suspended = 0, false
	if total := res.count(); total > 0 {
		n = total - portal.RowPos
		if limit > 0 {
			n = min(n, int(limit))
			suspended = n == int(limit)
		}
		enc := resultEncoding(func(name string) (string, bool) {
			_, val, ok := sess.Get(name)
			return val, ok
		})
		var cells [][]byte
		for i := range n {
			var err error
			if cells, err = res.row(portal.RowPos+i, cells[:0]); err != nil {
				return &extendedMessageError{Code: errcodes.Code(execErrCode(err)), Message: execErrMsg(err), Routine: "postmaster.handleExecuteFrame"}, nil
			}
			if err := w.WriteDataRow(convertCells(cells, enc)); err != nil {
				return nil, err
			}
		}
		portal.RowPos += n
	}
	if suspended {
		return nil, w.WritePortalSuspended()
	}
	return nil, w.WriteCommandComplete(tagWithRows(res.CommandTag, n))
}

// tagWithRows puts the number of rows that this Execute has sent into the tag of a
// statement which has one (PortalRun).
func tagWithRows(tag string, n int) string {
	if i := strings.LastIndexByte(tag, ' '); i >= 0 {
		if _, err := strconv.Atoi(tag[i+1:]); err == nil {
			return tag[:i+1] + strconv.Itoa(n)
		}
	}
	return tag
}

// count is the number of rows that were kept.
func (res *extendedQueryResult) count() int {
	if res.store != nil {
		return res.store.Count()
	}
	return len(res.Rows)
}

// row returns the cells of row i. Those of a kept row may be converted in place.
func (res *extendedQueryResult) row(i int, cells [][]byte) ([][]byte, error) {
	if res.store == nil {
		return append(cells, res.Rows[i]...), nil
	}
	row, err := res.store.Row(i)
	if err != nil {
		return nil, err
	}
	for _, d := range row {
		switch {
		case d.IsNull():
			cells = append(cells, nil)
		case len(d.BytesValue()) == 0:
			cells = append(cells, []byte{})
		default:
			cells = append(cells, d.BytesValue())
		}
	}
	return cells, nil
}

// dropPortal is PortalDrop. The end of the plan can fail: that of a foreign scan
// closes a remote cursor.
func (state *extendedState) dropPortal(name string) error {
	p := state.portals[name]
	if p == nil {
		return nil
	}
	delete(state.portals, name)
	if p.Result != nil {
		p.Result.store.Close()
	}
	if p.cur != nil && !p.cur.closed {
		return state.connTx.cursorClose(portalCursorName(name))
	}
	return nil
}

// portalError is the error of a message that dropped a portal, nil if err is.
func portalError(err error, routine string) *extendedMessageError {
	if err == nil {
		return nil
	}
	e := newExtendedQueryError(err)
	return &extendedMessageError{Code: e.Code, Message: e.Message, Detail: e.Detail, Hint: e.Hint, Context: e.Context, Object: e.Object, Routine: routine}
}

func (state *extendedState) dropPortals() {
	for name := range state.portals {
		_ = state.dropPortal(name) // the transaction has closed it
	}
}

// endPortals drops the portals if the transaction they belong to is over.
func (state *extendedState) endPortals() {
	if len(state.portals) > 0 && (state.connTx == nil || !state.connTx.InExplicit()) {
		state.dropPortals()
	}
}
