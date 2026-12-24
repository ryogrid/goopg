package postgresfdw

import (
	"fmt"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/libpq/client"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/rexpr"
	"github.com/goopg/goopg/internal/storage"
)

// Port of the parts of postgres_fdw.c that modify foreign tables. Rows are
// identified by their ctid, which the FOR UPDATE of the scan keeps valid.

// maxQueryParams is PQ_QUERY_PARAM_MAX_LIMIT.
const maxQueryParams = 65535

// tableOption reads an option that a table can override.
func tableOption(srv *catalog.ForeignServer, tbl *catalog.Table, name string) (string, bool) {
	if v, ok := option(tbl.ForeignOptions, name); ok {
		return v, true
	}
	return option(srv.Options, name)
}

func tableBool(srv *catalog.ForeignServer, tbl *catalog.Table, name string) (bool, error) {
	v, ok := tableOption(srv, tbl, name)
	if !ok {
		return true, nil
	}
	return optionBool(name, v)
}

// IsForeignRelUpdatable is postgresIsForeignRelUpdatable.
func (Routine) IsForeignRelUpdatable(srv *catalog.ForeignServer, tbl *catalog.Table) (ins, upd, del bool, err error) {
	ok, err := tableBool(srv, tbl, "updatable")
	return ok, ok, ok, err
}

// modifyPrivate is ForeignTarget.FdwPrivate.
type modifyPrivate struct {
	sql            string
	targetAttrs    []int
	valuesEndLen   int
	retrievedAttrs []int
	batchSize      int
}

func modifyTarget(t *optimizer.ForeignTarget) *ModifyTarget {
	event := map[optimizer.ForeignOp]string{optimizer.ForeignInsert: "insert", optimizer.ForeignUpdate: "update", optimizer.ForeignDelete: "delete"}[t.Op]
	m := &ModifyTarget{RTIndex: t.RTIndex, Table: t.Table, AfterRowTrigger: optimizer.HasRowTrigger(t.Table, catalog.TriggerAfter, event)}
	for i, used := range t.Returned {
		if used {
			attno := ctidAttNo
			if i < len(t.Table.Columns) {
				attno = t.Table.Columns[i].Ordinal + 1
			}
			m.Returning = append(m.Returning, &rexpr.Var{RTIndex: t.RTIndex, AttNo: attno})
		}
	}
	return m
}

func attnos(tbl *catalog.Table, columns []int) []int {
	out := make([]int, len(columns))
	for i, c := range columns {
		out[i] = tbl.Columns[c].Ordinal + 1
	}
	return out
}

// PlanForeignModify is postgresPlanForeignModify.
func (Routine) PlanForeignModify(env *optimizer.FdwEnv, t *optimizer.ForeignTarget) error {
	cat := rexpr.NewCatalog(env.Cat)
	priv := &modifyPrivate{}
	m := modifyTarget(t)
	switch t.Op {
	case optimizer.ForeignInsert:
		priv.targetAttrs = attnos(t.Table, t.UpdatedColumns)
		stmt, err := DeparseInsertSQL(cat, m, priv.targetAttrs, t.DoNothing)
		if err != nil {
			return err
		}
		priv.sql, priv.retrievedAttrs, priv.valuesEndLen = stmt.SQL, stmt.RetrievedAttrs, stmt.ValuesEndLen
		priv.batchSize = batchSize(t)
	case optimizer.ForeignUpdate:
		// The trigger could change any column.
		columns := t.UpdatedColumns
		if optimizer.HasRowTrigger(t.Table, catalog.TriggerBefore, "update") {
			columns = nil
			for i, c := range t.Table.Columns {
				if !c.Dropped {
					columns = append(columns, i)
				}
			}
		}
		priv.targetAttrs = attnos(t.Table, columns)
		stmt, err := DeparseUpdateSQL(cat, m, priv.targetAttrs)
		if err != nil {
			return err
		}
		priv.sql, priv.retrievedAttrs = stmt.SQL, stmt.RetrievedAttrs
	default:
		stmt, err := DeparseDeleteSQL(cat, m)
		if err != nil {
			return err
		}
		priv.sql, priv.retrievedAttrs = stmt.SQL, stmt.RetrievedAttrs
	}
	t.FdwPrivate = priv
	return nil
}

// batchSize is postgresGetForeignModifyBatchSize, except for the limit set by
// the number of parameters.
func batchSize(t *optimizer.ForeignTarget) int {
	// Rows are needed back one by one, or something has to happen between them.
	if t.HasReturning || t.CheckOptions || optimizer.HasRowTrigger(t.Table, catalog.TriggerBefore, "insert") ||
		optimizer.HasRowTrigger(t.Table, catalog.TriggerAfter, "insert") {
		return 1
	}
	if v, ok := tableOption(t.Server, t.Table, "batch_size"); ok {
		if n, ok := parseInt(v); ok {
			return n
		}
	}
	return 1
}

// ExplainForeignModify is postgresExplainForeignModify.
func (Routine) ExplainForeignModify(t *optimizer.ForeignTarget, es *executor.ForeignExplain) error {
	priv, ok := t.FdwPrivate.(*modifyPrivate)
	if !ok {
		return internalError("the change of foreign table \"%s\" was not planned by postgres_fdw", t.Table.Name)
	}
	if es.Verbose {
		es.Text("Remote SQL", priv.sql)
		if priv.batchSize > 0 {
			es.Integer("Batch Size", int64(priv.batchSize))
		}
	}
	return nil
}

// resultRows makes rows of the results of a statement with RETURNING
// (make_tuple_from_result_row).
type resultRows struct {
	table *catalog.Table
	input *executor.ForeignInput
	attrs []int // of each result column, the index into Table.Columns, attrCtid or attrCopy
	rows  []returnedRow
	scan  *optimizer.ForeignScan // of a direct modification
}

// returnedRow is the row of a relation that is joined to the target of a direct
// modification, and the columns that take its fields.
type returnedRow struct {
	rtindex int
	fields  []int
}

// newResultRows takes the rows for the wholeRowAttNo in retrieved.
func newResultRows(ctx *executor.Context, tbl *catalog.Table, retrieved []int, rows ...returnedRow) (*resultRows, error) {
	r := &resultRows{table: tbl, input: executor.NewForeignInput(ctx, tbl.Columns), rows: rows}
	for _, attno := range retrieved {
		i := attrCtid
		if attno == wholeRowAttNo {
			i = attrCopy
		} else if attno != ctidAttNo {
			i = slices.IndexFunc(tbl.Columns, func(c catalog.Column) bool { return c.Ordinal == attno-1 && !c.Dropped })
			if i < 0 {
				return nil, internalError("remote query result does not match the foreign table")
			}
		}
		r.attrs = append(r.attrs, i)
	}
	return r, nil
}

// row has the columns of the table and then the ctid; it is NULL where nothing
// was retrieved.
func (r *resultRows) row(res *client.Result, n int) (executor.Row, storage.ItemPointer, error) {
	var tid storage.ItemPointer
	ncols := len(r.table.Columns)
	row := make(executor.Row, ncols+1)
	cells := res.Row(n)
	if len(cells) != len(r.attrs) {
		return nil, tid, internalError("remote query result does not match the foreign table")
	}
	rows := r.rows
	for j, i := range r.attrs {
		if i == attrCopy {
			if err := setFields(r.input, row, rows[0].fields, cells[j]); err != nil {
				return nil, tid, executor.WithErrorContext(err, rowContext(r.scan, rows[0].rtindex))
			}
			rows = rows[1:]
			continue
		}
		var err error
		name := "ctid"
		if i >= 0 {
			name = r.table.Columns[i].Name
			row[i], err = r.input.Value(i, cells[j])
		} else if cells[j] != nil {
			if tid, err = executor.ParseTID(string(cells[j])); err == nil {
				row[ncols] = executor.NewStringDatum(string(cells[j]))
			}
		}
		if err != nil {
			return nil, tid, executor.WithErrorContext(err, fmt.Sprintf("column \"%s\" of foreign table \"%s\"", name, r.table.Name))
		}
	}
	return row, tid, nil
}

// modifyState is PgFdwModifyState.
type modifyState struct {
	ctx  *executor.Context
	t    *optimizer.ForeignTarget
	priv *modifyPrivate
	conn *RemoteConn

	params   []int // the columns sent, as indexes into Table.Columns
	name     string
	sql      string // as prepared, for numRows rows
	numRows  int
	returned *resultRows
}

// BeginForeignModify is postgresBeginForeignModify and create_foreign_modify,
// and also postgresBeginForeignInsert.
func (Routine) BeginForeignModify(ctx *executor.Context, t *optimizer.ForeignTarget) (executor.ForeignModifyState, error) {
	priv, ok := t.FdwPrivate.(*modifyPrivate)
	if !ok {
		return nil, internalError("the change of foreign table \"%s\" was not planned by postgres_fdw", t.Table.Name)
	}
	s := &modifyState{ctx: ctx, t: t, priv: priv, sql: priv.sql, numRows: 1}
	for i, c := range t.Table.Columns {
		if slices.Contains(priv.targetAttrs, c.Ordinal+1) && !c.Dropped && !isGenerated(t.Table, c.Ordinal+1) {
			s.params = append(s.params, i)
		}
	}
	var err error
	if len(priv.retrievedAttrs) > 0 {
		if s.returned, err = newResultRows(ctx, t.Table, priv.retrievedAttrs); err != nil {
			return nil, err
		}
	}
	user := ctx.FdwUserOID(t.PrivilegeCheckRole, t.PrivilegeCheckRoleSet)
	if s.conn, err = GetConnectionFor(ctx, t.Server.OID, user, true); err != nil {
		return nil, err
	}
	return s, nil
}

// BatchSize is postgresGetForeignModifyBatchSize.
func (s *modifyState) BatchSize() int {
	switch {
	case len(s.priv.targetAttrs) == 0:
		return 1 // INSERT ... DEFAULT VALUES has one row
	case len(s.params) > 0:
		return max(1, min(s.priv.batchSize, maxQueryParams/len(s.params)))
	}
	return max(1, s.priv.batchSize)
}

// Insert is postgresExecForeignInsert and postgresExecForeignBatchInsert.
func (s *modifyState) Insert(rows []executor.Row) ([]executor.Row, error) {
	if len(rows) != s.numRows {
		// The statement has a place for each value.
		if err := s.deallocate(); err != nil {
			return nil, err
		}
		s.sql, s.numRows = s.priv.sql, len(rows)
		if s.numRows > 1 {
			s.sql = RebuildInsertSQL(s.t.Table, s.priv.sql, s.priv.targetAttrs, s.priv.valuesEndLen, len(s.params), s.numRows-1)
		}
	}
	vals := make([]*string, 0, len(rows)*len(s.params))
	for _, row := range rows {
		var err error
		if vals, err = s.appendValues(vals, row); err != nil {
			return nil, err
		}
	}
	res, n, err := s.execute(vals)
	if err != nil {
		return nil, err
	}
	if s.returned == nil {
		out := make([]executor.Row, 0, n)
		for _, row := range rows[:min(n, len(rows))] {
			out = append(out, append(row[:len(row):len(row)], executor.NullDatum))
		}
		return out, nil
	}
	row, err := s.returnedRow(res, n, nil)
	if row == nil {
		return nil, err
	}
	return []executor.Row{row}, nil
}

// Update is postgresExecForeignUpdate.
func (s *modifyState) Update(row executor.Row, tid executor.Datum) (executor.Row, error) {
	ctid := tid.Format()
	vals, err := s.appendValues([]*string{&ctid}, row)
	if err != nil {
		return nil, err
	}
	res, n, err := s.execute(vals)
	if err != nil {
		return nil, err
	}
	return s.returnedRow(res, n, row)
}

// Delete is postgresExecForeignDelete.
func (s *modifyState) Delete(tid executor.Datum) (executor.Row, error) {
	ctid := tid.Format()
	res, n, err := s.execute([]*string{&ctid})
	if err != nil {
		return nil, err
	}
	return s.returnedRow(res, n, make(executor.Row, len(s.t.Table.Columns)))
}

// appendValues is convert_prep_stmt_params.
func (s *modifyState) appendValues(vals []*string, row executor.Row) ([]*string, error) {
	for _, i := range s.params {
		if row[i].IsNull() {
			vals = append(vals, nil)
			continue
		}
		text, err := executor.ForeignOutput(s.ctx, s.t.Table.Columns[i].Type, row[i])
		if err != nil {
			return nil, err
		}
		vals = append(vals, &text)
	}
	return vals, nil
}

// returnedRow is the row that a statement for one row gave back, or passed, the
// row sent, if it has no RETURNING.
func (s *modifyState) returnedRow(res *client.Result, n int, passed executor.Row) (executor.Row, error) {
	if n == 0 {
		return nil, nil
	}
	if s.returned == nil {
		return append(passed[:len(passed):len(passed)], executor.NullDatum), nil
	}
	row, _, err := s.returned.row(res, 0)
	return row, err
}

// execute is the common part of execute_foreign_modify. It returns the result
// and the number of rows changed.
func (s *modifyState) execute(vals []*string) (*client.Result, int, error) {
	if err := s.conn.ProcessPending(s.ctx); err != nil {
		return nil, 0, err
	}
	if s.name == "" {
		if err := s.prepare(); err != nil {
			return nil, 0, err
		}
	}
	if s.conn.SendQueryPrepared(s.name, vals) != nil {
		return nil, 0, s.conn.ReportError(nil, s.sql)
	}
	res, err := s.conn.LastResult(s.ctx)
	if err != nil {
		return nil, 0, err
	}
	if s.returned != nil {
		if res == nil || res.Status != client.TuplesOK {
			return nil, 0, s.conn.ReportError(res, s.sql)
		}
		return res, res.NumRows(), nil
	}
	if res == nil || res.Status != client.CommandOK {
		return nil, 0, s.conn.ReportError(res, s.sql)
	}
	return res, int(res.RowsAffected()), nil
}

// prepare is prepare_foreign_modify. The types of the parameters are left to the
// remote server, which takes them from the columns.
func (s *modifyState) prepare() error {
	name := fmt.Sprintf("pgsql_fdw_prep_%d", s.conn.GetPrepStmtNumber())
	if s.conn.SendPrepare(name, s.sql, nil) != nil {
		return s.conn.ReportError(nil, s.sql)
	}
	res, err := s.conn.LastResult(s.ctx)
	if err != nil {
		return err
	}
	if res == nil || res.Status != client.CommandOK {
		return s.conn.ReportError(res, s.sql)
	}
	s.name = name
	return nil
}

// deallocate is deallocate_query.
func (s *modifyState) deallocate() error {
	if s.name == "" {
		return nil
	}
	sql := "DEALLOCATE " + s.name
	s.name = ""
	res, err := s.conn.ExecQuery(s.ctx, sql)
	if err != nil {
		return err
	}
	if res == nil || res.Status != client.CommandOK {
		return s.conn.ReportError(res, sql)
	}
	return nil
}

// End is postgresEndForeignModify. If another part of the query has failed, the
// end of the transaction deallocates the statement.
func (s *modifyState) End() error {
	if stmtContext(s.ctx).Err() != nil || !s.conn.usable() {
		return nil
	}
	return s.deallocate()
}

// ---- direct modification ----

// directPrivate is the FdwPrivate of a scan that runs an UPDATE or DELETE.
type directPrivate struct {
	sql            string
	retrievedAttrs []int
	rows           []returnedRow // for the wholeRowAttNo in retrievedAttrs
	paramTypes     []catalog.Type
}

// PlanDirectModify is postgresPlanDirectModify.
func (Routine) PlanDirectModify(env *optimizer.FdwEnv, t *optimizer.ForeignTarget, d *optimizer.ForeignDirect) (*optimizer.ForeignPlan, error) {
	from, ok := d.Scan.FdwPrivate.(*scanPrivate)
	if !ok || from.rel == nil || len(from.rel.localConds) > 0 {
		return nil, nil
	}
	p := from.rel
	var values []rexpr.Node
	var set []int
	for i, c := range t.SetColumns {
		if t.Table.Columns[c].GeneratedAlways {
			continue // DEFAULT, which rewriteTargetListIU leaves out
		}
		set = append(set, c)
		n, reason := p.scope.ResolveAssigned(d.Values[i], t.Table, c)
		if reason != "" || !IsForeignExpr(p.cat, p.rel, n) {
			return nil, nil
		}
		values = append(values, n)
	}
	conds := from.remoteConds
	var returning []rexpr.TargetEntry
	if !canTakeOut(p.rel, t.RTIndex) {
		return nil, nil
	}
	if p.rel.Kind == JoinRel {
		conds = p.rel.RemoteConds
		for _, c := range d.Joined {
			if c.RowOf != nil {
				returning = append(returning, rexpr.TargetEntry{Expr: wholeRow(c.RowOf.RTIndex)})
				continue
			}
			n, reason := p.scope.Resolve(c.Ref)
			if _, isVar := n.(*rexpr.Var); reason != "" || !isVar {
				return nil, nil
			}
			returning = append(returning, rexpr.TargetEntry{Expr: n})
		}
	}
	params := &Params{}
	var stmt SelectStmt
	var err error
	if t.Op == optimizer.ForeignUpdate {
		stmt, err = DeparseDirectUpdateSQL(p.cat, p.rel, modifyTarget(t), attnos(t.Table, set), values, conds, returning, params)
	} else {
		stmt, err = DeparseDirectDeleteSQL(p.cat, p.rel, modifyTarget(t), conds, returning, params)
	}
	if err != nil {
		return nil, err
	}
	priv := &directPrivate{sql: stmt.SQL, retrievedAttrs: stmt.RetrievedAttrs}
	if p.rel.Kind == JoinRel {
		for i, c := range d.Joined {
			priv.retrievedAttrs[i] = c.Place + 1
			if c.RowOf != nil {
				priv.retrievedAttrs[i] = wholeRowAttNo
				priv.rows = append(priv.rows, returnedRow{c.RowOf.RTIndex, c.Fields})
			}
		}
	}
	plan := &optimizer.ForeignPlan{FdwPrivate: priv}
	plan.FdwExprs, priv.paramTypes, err = p.paramExprs(params)
	return plan, err
}

// canTakeOut says that the target can be taken out of the joins of rel, which
// leaves the conditions of inner joins to WHERE. The planner offers no other joins
// of it.
func canTakeOut(rel *RelInfo, target int) bool {
	if rel.Kind != JoinRel || !rel.member(target) {
		return rel.Kind == BaseRel || rel.Kind == JoinRel
	}
	if rel.Outer.member(target) {
		return (rel.JoinType == JoinInner || rel.JoinType == JoinLeft && rel.Outer.Kind == JoinRel) && !rel.MakeOuterSubquery && canTakeOut(rel.Outer, target)
	}
	return rel.JoinType == JoinInner && !rel.MakeInnerSubquery && canTakeOut(rel.Inner, target)
}

// directState is PgFdwDirectModifyState.
type directState struct {
	ctx  *executor.Context
	scan *optimizer.ForeignScan
	t    *optimizer.ForeignTarget
	priv *directPrivate
	conn *RemoteConn

	returned  *resultRows
	ran       bool
	res       *client.Result
	processed int64
	next      int64
}

// BeginDirectModify is postgresBeginDirectModify.
func (Routine) BeginDirectModify(ctx *executor.Context, scan *optimizer.ForeignScan, t *optimizer.ForeignTarget) (executor.ForeignDirectState, error) {
	priv, ok := scan.FdwPrivate.(*directPrivate)
	if !ok {
		return nil, internalError("the change of foreign table \"%s\" was not planned by postgres_fdw", scan.Table.Name)
	}
	s := &directState{ctx: ctx, scan: scan, t: t, priv: priv}
	var err error
	if len(priv.retrievedAttrs) > 0 {
		if s.returned, err = newResultRows(ctx, scan.Table, priv.retrievedAttrs, priv.rows...); err != nil {
			return nil, err
		}
		s.returned.scan = scan
	}
	user := ctx.FdwUserOID(scan.PrivilegeCheckRole, scan.PrivilegeCheckRoleSet)
	if s.conn, err = GetConnectionFor(ctx, scan.Server.OID, user, false); err != nil {
		return nil, err
	}
	return s, nil
}

// Next is postgresIterateDirectModify and get_returning_data.
func (s *directState) Next() (executor.Row, storage.ItemPointer, error) {
	var tid storage.ItemPointer
	if !s.ran {
		s.ran = true
		if err := s.execute(); err != nil {
			return nil, tid, err
		}
	}
	if !s.t.HasReturning || s.next >= s.processed {
		return nil, tid, executor.EOF
	}
	s.next++
	ncols := len(s.scan.Table.Columns) // for a join also those of other tables
	if s.returned == nil {
		// RETURNING needs no column.
		return make(executor.Row, ncols), tid, nil
	}
	row, tid, err := s.returned.row(s.res, int(s.next-1))
	if err != nil {
		return nil, tid, err
	}
	return row[:ncols], tid, nil
}

// execute is execute_dml_stmt.
func (s *directState) execute() error {
	vals, err := executor.EvalForeignExprs(s.ctx, s.scan)
	if err != nil {
		return err
	}
	params, err := paramTexts(s.ctx, s.priv.paramTypes, vals)
	if err != nil {
		return err
	}
	if err := s.conn.ProcessPending(s.ctx); err != nil {
		return err
	}
	if s.conn.SendQueryParams(s.priv.sql, nil, params) != nil {
		return s.conn.ReportError(nil, s.priv.sql)
	}
	res, err := s.conn.LastResult(s.ctx)
	if err != nil {
		return err
	}
	want := client.CommandOK
	if s.returned != nil {
		want = client.TuplesOK
	}
	if res == nil || res.Status != want {
		return s.conn.ReportError(res, s.priv.sql)
	}
	s.res = res
	if s.returned != nil {
		s.processed = int64(res.NumRows())
	} else {
		s.processed = res.RowsAffected()
	}
	return nil
}

// ReScan is never asked for: the command runs once.
func (s *directState) ReScan() error {
	return internalError("a direct modification cannot be run again")
}

func (s *directState) Processed() int64 { return s.processed }

// End is postgresEndDirectModify.
func (s *directState) End() error {
	s.res = nil
	return nil
}

// ---- TRUNCATE ----

// ExecForeignTruncate is postgresExecForeignTruncate.
func (Routine) ExecForeignTruncate(ctx *executor.Context, srv *catalog.ForeignServer, tbls []*catalog.Table, cascade, restartSeqs bool) error {
	for _, tbl := range tbls {
		ok, err := tableBool(srv, tbl, "truncatable")
		if err != nil {
			return err
		}
		if !ok {
			return &executor.ExecError{Code: "55000", Message: fmt.Sprintf("foreign table \"%s\" does not allow truncates", tbl.Name)}
		}
	}
	conn, err := GetConnectionFor(ctx, srv.OID, ctx.FdwUserOID(0, false), false)
	if err != nil {
		return err
	}
	return conn.DoSQLCommand(ctx, DeparseTruncateSQL(tbls, cascade, restartSeqs))
}

var (
	_ optimizer.FdwModifyPlanRoutine = Routine{}
	_ executor.FdwModifyRoutine      = Routine{}
)
