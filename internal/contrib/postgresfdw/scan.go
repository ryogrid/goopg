package postgresfdw

import (
	"fmt"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/libpq/client"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/storage"
)

// Port of the execution part of postgres_fdw.c for scans. The rows of a scan
// come through a cursor on the remote server, so that several scans can share a
// connection.

// scanState is PgFdwScanState.
type scanState struct {
	ctx  *executor.Context
	scan *optimizer.ForeignScan
	priv *scanPrivate
	conn *RemoteConn

	cursor remoteCursor
	// declared is cursor_exists. Unlike cursor.open it stays when a rollback on
	// the remote server closes the cursor. The next FETCH fails then: with a new
	// cursor the scan would return rows again.
	declared bool
	// params are the values the cursor was made with; stale says that they have
	// to be read again before the next row.
	params []*string
	stale  bool

	input *executor.ForeignInput
	attrs []int // of each result column, the index into Table.Columns, or one of attrCtid, attrCopy
	// copyAt has the index into the row for each attrCopy, or -1.
	copyAt []int

	reuse bool
	row   executor.Row // if reuse is set
	cells [][]byte

	batch     *client.Result
	next      int
	fetchCt2  int // Min(# of fetches done, 2)
	eofRemote bool
	failed    bool // the abort of the transaction closes the cursor

	pending *pendingFetch // set if the scan is asynchronous
}

const (
	attrCtid = -1
	attrCopy = -2 // of a whole row
)

// BeginForeignScan is postgresBeginForeignScan.
func (Routine) BeginForeignScan(ctx *executor.Context, scan *optimizer.ForeignScan) (executor.ForeignScanState, error) {
	priv, ok := scan.FdwPrivate.(*scanPrivate)
	if !ok {
		return nil, internalError("the scan of foreign table \"%s\" was not planned by postgres_fdw", scan.Table.Name)
	}
	s := &scanState{ctx: ctx, scan: scan, priv: priv, stale: true}
	for _, attno := range priv.retrievedAttrs {
		i := attrCtid
		if attno == wholeRowAttNo {
			i = attrCopy
			at := slices.IndexFunc(scan.RowCopies(), func(r *optimizer.ForeignScan) bool { return r.RTIndex == priv.rowCopies[len(s.copyAt)] })
			if at >= 0 {
				at += len(scan.Table.Columns)
			} else if priv.rowColumns[priv.rowCopies[len(s.copyAt)]] == nil {
				return nil, internalError("no relation has the row of a remote query result")
			}
			s.copyAt = append(s.copyAt, at)
		} else if attno != ctidAttNo {
			i = slices.IndexFunc(scan.Table.Columns, func(c catalog.Column) bool { return c.Ordinal == attno-1 && !c.Dropped })
			if i < 0 {
				return nil, internalError("remote query result does not match the foreign table")
			}
		}
		s.attrs = append(s.attrs, i)
	}
	s.input = executor.NewForeignInput(ctx, scan.Table.Columns)
	// The user is found now, and not when planning, as the plan does not have to
	// be made by the role that runs it.
	user := ctx.FdwUserOID(scan.PrivilegeCheckRole, scan.PrivilegeCheckRoleSet)
	um, err := userMapping(ctx, scan.Server.OID, user)
	if err != nil {
		return nil, err
	}
	conn, err := getConnection(ctx, um, false, scan.Async)
	if err != nil {
		return nil, err
	}
	if e := conn.entry(); e != nil {
		e.unasked = false
	}
	s.conn = conn
	s.cursor.number = conn.GetCursorNumber()
	return s, nil
}

// Continue has the scan use the cursor number of ended, as
// postgresReScanForeignScan does.
func (s *scanState) Continue(ended executor.ForeignScanState) {
	if e, ok := ended.(*scanState); ok && e.conn == s.conn && !e.cursor.open {
		if c := s.conn.cache; c.cursorNumber == s.cursor.number {
			c.cursorNumber--
		}
		s.cursor.number = e.cursor.number
	}
}

// Next is postgresIterateForeignScan.
func (s *scanState) Next() (executor.Row, storage.ItemPointer, error) {
	row, tid, err := s.nextRow()
	if err != nil && err != executor.EOF && err != executor.ErrNoAsyncRow {
		s.failed = true
	}
	return row, tid, err
}

func (s *scanState) nextRow() (executor.Row, storage.ItemPointer, error) {
	if s.pending != nil && !s.hasRow() {
		return nil, storage.ItemPointer{}, executor.ErrNoAsyncRow
	}
	if s.stale {
		if err := s.readParams(); err != nil {
			return nil, storage.ItemPointer{}, err
		}
	}
	if !s.declared {
		if err := s.createCursor(); err != nil {
			return nil, storage.ItemPointer{}, err
		}
	}
	if !s.hasRow() {
		// No point in another fetch if we already detected EOF, though.
		if !s.eofRemote {
			if err := s.fetchMoreData(); err != nil {
				return nil, storage.ItemPointer{}, err
			}
		}
		if !s.hasRow() {
			return nil, storage.ItemPointer{}, executor.EOF
		}
	}
	s.next++
	return s.makeRow(s.batch, s.next-1)
}

func (s *scanState) hasRow() bool { return s.batch != nil && s.next < s.batch.NumRows() }

// readParams is process_query_params. Upstream is told whether a parameter may
// have changed since the cursor was made; here the values are compared.
func (s *scanState) readParams() error {
	s.stale = false
	if len(s.scan.FdwExprs) == 0 {
		return nil
	}
	vals, err := executor.EvalForeignExprs(s.ctx, s.scan)
	if err != nil {
		return err
	}
	params, err := paramTexts(s.ctx, s.priv.paramTypes, vals)
	if err != nil {
		return err
	}
	same := slices.EqualFunc(params, s.params, func(a, b *string) bool {
		return a == b || a != nil && b != nil && *a == *b
	})
	s.params = params
	if !s.cursor.open {
		s.forget()
		return nil
	}
	if !same {
		return s.restart(fmt.Sprintf("CLOSE c%d", s.cursor.number))
	}
	return s.rewind()
}

// paramTexts writes parameter values as text.
func paramTexts(ctx *executor.Context, types []catalog.Type, vals []executor.Datum) ([]*string, error) {
	params := make([]*string, len(vals))
	for i, d := range vals {
		if d.IsNull() {
			continue
		}
		text, err := executor.ForeignOutput(ctx, types[i], d)
		if err != nil {
			return nil, err
		}
		params[i] = &text
	}
	return params, nil
}

// ReScan is postgresReScanForeignScan. With parameters the work is left to the
// next Next, which knows them.
func (s *scanState) ReScan() error {
	if s.fetching() {
		if err := s.fetchEnd(s.ctx); err != nil {
			return err
		}
	}
	if len(s.scan.FdwExprs) > 0 {
		s.stale = true
		return nil
	}
	if !s.cursor.open {
		// Nothing was read yet, or the cursor went with its transaction.
		s.forget()
		return nil
	}
	return s.rewind()
}

// rewind goes back to the first row. If only one batch was fetched it is still
// here.
func (s *scanState) rewind() error {
	if s.fetchCt2 <= 1 {
		s.next = 0
		return nil
	}
	// Since version 15 only a scrollable cursor can be rewound, and nothing
	// tells whether this one is.
	if s.conn.ServerVersion() < 150000 {
		return s.restart(fmt.Sprintf("MOVE BACKWARD ALL IN c%d", s.cursor.number))
	}
	return s.restart(fmt.Sprintf("CLOSE c%d", s.cursor.number))
}

func (s *scanState) restart(sql string) error {
	res, err := s.conn.ExecQuery(s.ctx, sql)
	if err != nil {
		return err
	}
	if res == nil || res.Status != client.CommandOK {
		return s.conn.ReportError(res, sql)
	}
	if sql[0] == 'C' {
		s.conn.removeCursor(&s.cursor)
	}
	s.forget()
	s.declared = s.cursor.open
	return nil
}

// forget has the scan start with a new cursor.
func (s *scanState) forget() {
	s.declared, s.batch, s.next, s.fetchCt2, s.eofRemote = false, nil, 0, 0, false
}

// createCursor is create_cursor.
func (s *scanState) createCursor() error {
	if err := s.conn.ProcessPending(s.ctx); err != nil {
		return err
	}
	if err := s.declareBegin(); err != nil {
		return err
	}
	return s.declareEnd(s.ctx)
}

func (s *scanState) declareBegin() error {
	sql := fmt.Sprintf("DECLARE c%d CURSOR FOR\n%s", s.cursor.number, s.priv.sql)
	// The types are not sent: the query has a cast on each parameter where the
	// remote server could infer another type.
	if s.conn.SendQueryParams(sql, nil, s.params) != nil {
		return s.conn.ReportError(nil, sql)
	}
	return nil
}

func (s *scanState) declareEnd(ctx *executor.Context) error {
	res, err := s.conn.LastResult(ctx)
	if err != nil {
		return err
	}
	if res == nil || res.Status != client.CommandOK {
		return s.conn.ReportError(res, s.priv.sql)
	}
	s.conn.addCursor(&s.cursor)
	s.forget()
	s.declared = true
	return nil
}

// fetchMoreData is fetch_more_data.
func (s *scanState) fetchMoreData() error {
	s.batch = nil
	res, err := s.conn.ExecQuery(s.ctx, s.fetchSQL())
	if err != nil {
		return err
	}
	return s.storeBatch(res)
}

func (s *scanState) fetchSQL() string {
	return fmt.Sprintf("FETCH %d FROM c%d", s.priv.fetchSize, s.cursor.number)
}

func (s *scanState) storeBatch(res *client.Result) error {
	// On error, report the original query, not the FETCH.
	if res == nil || res.Status != client.TuplesOK {
		return s.conn.ReportError(res, s.priv.sql)
	}
	s.batch, s.next = res, 0
	s.fetchCt2 = min(s.fetchCt2+1, 2)
	s.eofRemote = res.NumRows() < s.priv.fetchSize
	return nil
}

// ReuseRow implements executor.RowReusingScan.
func (s *scanState) ReuseRow() { s.reuse = true }

// makeRow is make_tuple_from_result_row.
func (s *scanState) makeRow(res *client.Result, n int) (executor.Row, storage.ItemPointer, error) {
	var tid storage.ItemPointer
	row := s.row
	if row == nil {
		row = make(executor.Row, len(s.scan.Table.Columns)+len(s.scan.RowCopies())) // all NULL
		if s.reuse {
			s.row = row // the same cells are set for each row, the others stay NULL
		}
	}
	s.cells = res.AppendRow(s.cells[:0], n)
	cells := s.cells
	want := len(s.attrs)
	for _, m := range s.priv.rowMarks {
		want = max(want, m.cell+1)
	}
	// Without columns the query returns one NULL.
	if len(s.attrs) > 0 && len(cells) != want {
		return nil, tid, internalError("remote query result does not match the foreign table")
	}
	copies := 0
	for j, i := range s.attrs {
		var err error
		if i >= 0 {
			err = s.input.Read(&row[i], i, cells[j])
		} else if i == attrCopy {
			if at := s.copyAt[copies]; at >= 0 {
				if row[at] = executor.NullDatum; cells[j] != nil {
					row[at] = executor.NewStringDatum(string(cells[j]))
				}
			}
			if cols := s.priv.rowColumns[s.priv.rowCopies[copies]]; cols != nil {
				if err := setFields(s.input, row, cols, cells[j]); err != nil {
					return nil, tid, executor.WithErrorContext(err, rowContext(s.scan, s.priv.rowCopies[copies]))
				}
			}
			copies++
		} else if cells[j] != nil {
			tid, err = executor.ParseTID(string(cells[j]))
		}
		if err != nil {
			return nil, tid, executor.WithErrorContext(err, s.columnContext(i, j))
		}
	}
	for _, m := range s.priv.rowMarks {
		if cells[m.cell] == nil {
			for _, i := range m.cols {
				row[i] = executor.NullExtendedDatum()
			}
		}
	}
	return row, tid, nil
}

// setFields puts the fields of a row that came as one value into its columns.
func setFields(input *executor.ForeignInput, row executor.Row, cols []int, value []byte) error {
	if value == nil {
		for _, i := range cols {
			row[i] = executor.NullExtendedDatum()
		}
		return nil
	}
	fields, nulls, err := executor.RecordFields(string(value))
	if err != nil {
		return err
	}
	if len(fields) != len(cols) {
		return internalError("remote query result does not match the foreign table")
	}
	for f, i := range cols {
		var text []byte
		if !nulls[f] {
			text = []byte(fields[f])
		}
		if row[i], err = input.Value(i, text); err != nil {
			return err
		}
	}
	return nil
}

// rowContext is conversion_error_callback for the row of a relation of a join.
func rowContext(scan *optimizer.ForeignScan, rtindex int) string {
	name := ""
	for _, r := range scan.Rels {
		if r.RTIndex == rtindex {
			if name = r.Alias; name == "" {
				name = r.Table.Name
			}
		}
	}
	return fmt.Sprintf("whole-row reference to foreign table \"%s\"", name)
}

// columnContext is conversion_error_callback for the result's column j, which
// goes to column i.
func (s *scanState) columnContext(i, j int) string {
	scan := s.scan
	if s.scan.Rels != nil && i >= 0 {
		if scan, i = s.scan.RelColumn(i); scan == nil {
			return fmt.Sprintf("processing expression at position %d in select list", j+1)
		}
	}
	rel, col := scan.Alias, "ctid"
	if rel == "" {
		rel = scan.Table.Name
	}
	if i >= 0 {
		if c := scan.Output()[i]; c.Alias != "" {
			col = c.Alias
		} else {
			col = c.Name
		}
	}
	return fmt.Sprintf("column \"%s\" of foreign table \"%s\"", col, rel)
}

// End is postgresEndForeignScan. After an error the abort of the transaction
// closes the cursor.
func (s *scanState) End() error {
	if !s.cursor.open && !s.fetching() || s.ctx.StatementFailed() || stmtContext(s.ctx).Err() != nil {
		return nil
	}
	if s.pending != nil && s.pending.err != nil {
		return s.pending.err
	}
	if s.failed {
		return nil
	}
	if err := s.conn.ProcessPending(s.ctx); err != nil {
		return err
	}
	if !s.conn.usable() {
		return nil
	}
	sql := fmt.Sprintf("CLOSE c%d", s.cursor.number)
	if s.pending != nil {
		return s.closeBegin(sql)
	}
	res, err := s.conn.ExecQuery(s.ctx, sql)
	if err != nil {
		return err
	}
	if res == nil || res.Status != client.CommandOK {
		return s.conn.ReportError(res, sql)
	}
	s.conn.removeCursor(&s.cursor)
	return nil
}
