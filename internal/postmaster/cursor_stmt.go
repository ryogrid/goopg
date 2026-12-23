package postmaster

import (
	"context"
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/libpq"
	"github.com/goopg/goopg/internal/parser"
)

// moveAsFetch returns the FETCH that visits the rows a MOVE skips. The grammar
// takes MOVE for a statement without effect; it differs from FETCH in the keyword only (gram.y FetchStmt).
func moveAsFetch(sql string) (string, bool) {
	if leadingKeyword(sql) != "MOVE" {
		return sql, false
	}
	i := 0
	for !strings.EqualFold(sql[i:i+len("MOVE")], "MOVE") { // comments and blanks
		i = max(skipQuoted(sql, i), i+1)
	}
	return sql[:i] + "FETCH" + sql[i+len("MOVE"):], true
}

// parseWithMove is parser.Parse for a query that may be a single MOVE.
func parseWithMove(sql string) (stmts []parser.Stmt, move bool, err error) {
	stmts, err = parser.Parse(sql)
	if err != nil || len(stmts) != 1 {
		return stmts, false, err
	}
	if _, noop := stmts[0].(*parser.CompatNoopStmt); !noop {
		return stmts, false, nil
	}
	if fetch, ok := moveAsFetch(sql); ok {
		if ms, merr := parser.Parse(fetch); merr == nil && len(ms) == 1 {
			return ms, true, nil
		}
	}
	return stmts, false, nil
}

func isCursorStmt(stmt parser.Stmt) bool {
	switch stmt.(type) {
	case *parser.DeclareCursorStmt, *parser.FetchStmt, *parser.CloseStmt:
		return true
	}
	return false
}

// declareCursor is PerformCursorOpen. sql is the query string stmt is part of.
func (s *Server) declareCursor(ectx *executor.Context, connTx *connTxState, dc *parser.DeclareCursorStmt, sql string) error {
	// Without WITH HOLD the cursor would go at the end of this statement's
	// transaction.
	opts := parser.ReadCursorOptions(sql, dc.Pos())
	if err := checkCursorLocking(dc.Query, opts); err != nil {
		return err
	}
	if !opts.Hold && ectx.InTransactionBlock != nil && !ectx.InTransactionBlock() {
		return &executor.ExecError{Code: "25P01", Message: "DECLARE CURSOR can only be used in transaction blocks"}
	}
	if _, dup := connTx.cursorLookup(dc.Name); dup {
		return &executor.ExecError{Code: "42P03", Message: fmt.Sprintf("cursor \"%s\" already exists", dc.Name)}
	}
	connTx.cursorDeclare(dc.Name, sql, opts.Hold)
	// The plan is opened here and not at the first FETCH: the snapshot and the
	// relation locks are those of the DECLARE (PortalStart), and so are the
	// errors. M0118-0008.
	if cur, found := connTx.cursorLookup(dc.Name); found {
		if err := s.openCursor(ectx, cur, dc.Name, connTx.SessCtx); err != nil {
			connTx.cursorClose(dc.Name)
			return err
		}
	}
	return nil
}

// checkCursorLocking refuses the options that need a read-only query, if the
// query locks its rows (transformDeclareCursorStmt).
func checkCursorLocking(query parser.Stmt, opts parser.CursorOptions) error {
	sel, ok := query.(*parser.SelectStmt)
	if !ok || len(sel.Locking) == 0 {
		return nil
	}
	lock := sel.Locking[0].Strength
	switch {
	case opts.Hold:
		return &executor.ExecError{Code: "0A000", Message: fmt.Sprintf("DECLARE CURSOR WITH HOLD ... %s is not supported", lock), Detail: "Holdable cursors must be READ ONLY."}
	case opts.Scroll:
		return &executor.ExecError{Code: "0A000", Message: fmt.Sprintf("DECLARE SCROLL CURSOR ... %s is not supported", lock), Detail: "Scrollable cursors must be READ ONLY."}
	}
	return nil
}

func undefinedCursor(name string) error {
	return &executor.ExecError{Code: "34000", Message: fmt.Sprintf("cursor \"%s\" does not exist", name)}
}

// closeCursor is PerformPortalClose; it returns the command tag.
func closeCursor(connTx *connTxState, name string) (string, error) {
	if name == "" {
		connTx.cursorClose("")
		return "CLOSE CURSOR ALL", nil
	}
	if _, found := connTx.cursorLookup(name); !found {
		return "", undefinedCursor(name)
	}
	connTx.cursorClose(name)
	return "CLOSE CURSOR", nil
}

// cursorFields is the row description of a cursor, nil if it has none.
func (s *Server) cursorFields(cur *cursorEntry, dbOid uint32) []libpq.FieldDescription {
	if cur.Schema == nil {
		return nil
	}
	fields := make([]libpq.FieldDescription, len(cur.Schema))
	for i, sc := range cur.Schema {
		fields[i] = wireFieldDescription(s.cfg.Catalog, dbOid, sc.Name, sc.Type)
		fields[i].TableOID, fields[i].ColumnAttNum = sc.OrigTable, uint16(sc.OrigCol) // resorigtbl / resorigcol (M0149-0001h1a40)
		setWireTypeOverride(&fields[i], sc.WireTypeOID)
	}
	return fields
}

// extendedCursorStmt runs DECLARE, FETCH, MOVE or CLOSE for an Execute.
func (s *Server) extendedCursorStmt(ctx context.Context, ectx *executor.Context, connTx *connTxState, stmt parser.Stmt, sql string, move bool) (*extendedQueryResult, error) {
	switch x := stmt.(type) {
	case *parser.DeclareCursorStmt:
		return &extendedQueryResult{CommandTag: "DECLARE CURSOR"}, s.declareCursor(ectx, connTx, x, sql)
	case *parser.CloseStmt:
		tag, err := closeCursor(connTx, x.Name)
		return &extendedQueryResult{CommandTag: tag}, err
	case *parser.FetchStmt:
		cur, found := connTx.cursorLookup(x.CursorName)
		if !found {
			return nil, undefinedCursor(x.CursorName)
		}
		rows, err := fetchCursorRows(ctx, ectx, cur, x.Count, x.Forward)
		if err != nil {
			return nil, err
		}
		if move {
			return &extendedQueryResult{CommandTag: fmt.Sprintf("MOVE %d", len(rows))}, nil
		}
		res := &extendedQueryResult{Fields: s.cursorFields(cur, ectx.CurrentDatabaseOid), CommandTag: fmt.Sprintf("FETCH %d", len(rows))}
		for _, row := range rows {
			cells := make([][]byte, len(row))
			for i, d := range row {
				if !d.IsNull() {
					cells[i] = s.cursorCell([]byte{}, d, cur, i, ectx)
				}
			}
			res.Rows = append(res.Rows, cells)
		}
		return res, nil
	}
	return nil, fmt.Errorf("unexpected statement %T", stmt)
}

// cursorCell appends the output text of column i of a cursor's row.
func (s *Server) cursorCell(dst []byte, d executor.Datum, cur *cursorEntry, i int, ectx *executor.Context) []byte {
	if i >= len(cur.Schema) {
		return d.AppendValueText(dst)
	}
	return s.appendSessionCellText(dst, d, cur.Schema[i].Type, ectx)
}
