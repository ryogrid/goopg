package postmaster

import (
	"context"
	"fmt"
	"slices"

	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/libpq"
	"github.com/goopg/goopg/internal/parser"
)

func isCursorStmt(stmt parser.Stmt) bool {
	switch stmt.(type) {
	case *parser.DeclareCursorStmt, *parser.FetchStmt, *parser.CloseStmt:
		return true
	}
	return false
}

// declareCursor is PerformCursorOpen. sql is the query string dc is part of.
func (s *Server) declareCursor(ectx *executor.Context, connTx *connTxState, dc *parser.DeclareCursorStmt, sql string) error {
	// Without WITH HOLD the cursor would go at the end of this statement's
	// transaction.
	if err := checkCursorOptions(dc); err != nil {
		return err
	}
	if dc.Options&parser.CursorHold == 0 && ectx.InTransactionBlock != nil && !ectx.InTransactionBlock() {
		return &executor.ExecError{Code: "25P01", Message: "DECLARE CURSOR can only be used in transaction blocks"}
	}
	if _, dup := connTx.cursorLookup(dc.Name); dup {
		return &executor.ExecError{Code: "42P03", Message: fmt.Sprintf("cursor \"%s\" already exists", dc.Name)}
	}
	connTx.cursorDeclare(dc.Name, sql, dc.Options)
	// The snapshot, the relation locks and the errors of planning are those of the
	// DECLARE (PortalStart). M0118-0008.
	if cur, found := connTx.cursorLookup(dc.Name); found {
		if err := s.openCursor(ectx, cur, dc.Query, connTx.SessCtx); err != nil {
			connTx.cursorClose(dc.Name)
			return err
		}
	}
	return nil
}

// checkCursorOptions has the errors of transformDeclareCursorStmt.
func checkCursorOptions(dc *parser.DeclareCursorStmt) error {
	has := func(o parser.CursorOptions) bool { return dc.Options&o != 0 }
	if has(parser.CursorScroll) && has(parser.CursorNoScroll) {
		return &executor.ExecError{Code: "42P11", Message: "cannot specify both SCROLL and NO SCROLL"}
	}
	if has(parser.CursorAsensitive) && has(parser.CursorInsensitive) {
		return &executor.ExecError{Code: "42P11", Message: "cannot specify both ASENSITIVE and INSENSITIVE"}
	}
	if has(parser.CursorBinary) {
		return &executor.ExecError{Code: "0A000", Message: "DECLARE BINARY CURSOR is not supported"}
	}
	sel, ok := dc.Query.(*parser.SelectStmt)
	if !ok {
		return nil
	}
	if sel.With != nil && slices.ContainsFunc(sel.With.CTEs, func(cte *parser.CommonTableExpr) bool { return cte.DMLBody != nil }) {
		return &executor.ExecError{Code: "0A000", Message: "DECLARE CURSOR must not contain data-modifying statements in WITH"}
	}
	if len(sel.Locking) == 0 {
		return nil
	}
	lock := sel.Locking[0].Strength
	switch {
	case has(parser.CursorHold):
		return &executor.ExecError{Code: "0A000", Message: fmt.Sprintf("DECLARE CURSOR WITH HOLD ... %s is not supported", lock), Detail: "Holdable cursors must be READ ONLY."}
	case has(parser.CursorScroll):
		return &executor.ExecError{Code: "0A000", Message: fmt.Sprintf("DECLARE SCROLL CURSOR ... %s is not supported", lock), Detail: "Scrollable cursors must be READ ONLY."}
	case has(parser.CursorInsensitive):
		return &executor.ExecError{Code: "42P11", Message: fmt.Sprintf("DECLARE INSENSITIVE CURSOR ... %s is not valid", lock), Detail: "Insensitive cursors must be READ ONLY."}
	}
	return nil
}

func undefinedCursor(name string) error {
	return &executor.ExecError{Code: "34000", Message: fmt.Sprintf("cursor \"%s\" does not exist", name)}
}

// closeCursor is PerformPortalClose; it returns the command tag.
func closeCursor(connTx *connTxState, name string) (string, error) {
	if name == "" {
		if err := connTx.pinnedCursors(); err != nil {
			return "", err
		}
		connTx.cursorClose("")
		return "CLOSE CURSOR ALL", nil
	}
	cur, found := connTx.cursorLookup(name)
	if !found {
		return "", undefinedCursor(name)
	}
	if err := pinnedCursor(name, cur); err != nil {
		return "", err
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
func (s *Server) extendedCursorStmt(ctx context.Context, w *libpq.FrameWriter, ectx *executor.Context, connTx *connTxState, stmt parser.Stmt, sql string, limit int32) (*extendedQueryResult, error) {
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
		rows, n, err := cur.fetch(ctx, ectx, x)
		if err != nil {
			return nil, err
		}
		if x.Move {
			return &extendedQueryResult{CommandTag: fmt.Sprintf("MOVE %d", n)}, nil
		}
		res := &extendedQueryResult{Fields: s.cursorFields(cur, ectx.CurrentDatabaseOid), CommandTag: fmt.Sprintf("FETCH %d", n)}
		out := newResultRows(ectx, w, cur.Schema, limit > 0)
		for i := range rows.n {
			row, err := rows.row(i)
			if err == nil {
				err = out.put(row)
			}
			if err != nil {
				out.store.Close()
				return nil, err
			}
		}
		if res.store = out.store; res.store == nil {
			res.sent = out.n
		}
		return res, nil
	}
	return nil, fmt.Errorf("unexpected statement %T", stmt)
}
