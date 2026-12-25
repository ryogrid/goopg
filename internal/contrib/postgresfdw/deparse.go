package postgresfdw

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser/sqlkeywords"
	"github.com/goopg/goopg/internal/rexpr"
)

// The functions here have the names and the output of those in deparse.c.

const (
	relAliasPrefix         = "r"
	subqueryRelAliasPrefix = "s"
	subqueryColAliasPrefix = "c"

	blockSize = 8192
)

// SortKey is one ORDER BY item: the path key's expression as computable from
// the relation, and the sort operator of its operator family.
type SortKey struct {
	Expr       rexpr.Node
	SortOp     uint32
	NullsFirst bool
}

// Params collects the expressions that become parameters of the remote query,
// $1 first. A nil *Params writes placeholders instead, for a remote EXPLAIN.
type Params struct{ List []rexpr.Node }

// deparser is deparse_expr_cxt. The first error sticks.
type deparser struct {
	strings.Builder
	cat    *rexpr.Catalog
	rel    *RelInfo // the relation being planned
	scan   *RelInfo // the relation in the FROM clause
	params *Params
	err    error
}

func newDeparser(cat *rexpr.Catalog, rel *RelInfo, params *Params) *deparser {
	return &deparser{cat: cat, rel: rel, scan: rel.scanRel(), params: params}
}

// sub returns a deparser with its own buffer for the same query.
func (d *deparser) sub(rel *RelInfo) *deparser { return newDeparser(d.cat, rel, d.params) }

func (d *deparser) fail(msg string) {
	if d.err == nil {
		d.err = errors.New("postgres_fdw: " + msg)
	}
}

func (d *deparser) printf(format string, args ...any) { fmt.Fprintf(d, format, args...) }

func (d *deparser) result() (string, error) {
	if d.err != nil {
		return "", d.err
	}
	return d.String(), nil
}

func quote(s string) string { return sqlkeywords.QuoteIdentifier(s) }

// option returns the value of a "name=value" option list entry.
func option(opts []string, name string) (string, bool) {
	for _, o := range opts {
		if k, v, ok := strings.Cut(o, "="); ok && k == name {
			return v, true
		}
	}
	return "", false
}

// SelectStmt is what DeparseSelectStmtForRel returns.
type SelectStmt struct {
	SQL string
	// RetrievedAttrs numbers the result's columns: attribute numbers for a base
	// relation, 1..n for joins and upper relations.
	RetrievedAttrs []int
}

// DeparseSelectStmtForRel is deparseSelectStmtForRel. tlist is used for joins
// and upper relations only; remoteConds are the conditions of a scan or join,
// or the HAVING conditions of an upper relation.
func DeparseSelectStmtForRel(cat *rexpr.Catalog, rel *RelInfo, tlist []rexpr.TargetEntry, remoteConds []rexpr.Node,
	sortKeys []SortKey, hasLimit bool, params *Params) (SelectStmt, error) {
	d := newDeparser(cat, rel, params)
	attrs := d.selectStmtForRel(tlist, remoteConds, sortKeys, hasLimit, false)
	sql, err := d.result()
	return SelectStmt{SQL: sql, RetrievedAttrs: attrs}, err
}

func (d *deparser) selectStmtForRel(tlist []rexpr.TargetEntry, remoteConds []rexpr.Node, sortKeys []SortKey, hasLimit, isSubquery bool) []int {
	attrs := d.selectSQL(tlist, isSubquery)
	quals := remoteConds
	if d.rel.Kind == UpperRel {
		quals = d.rel.Outer.RemoteConds
	}
	d.fromExpr(quals)
	if d.rel.Kind == UpperRel {
		d.groupByClause(tlist)
		if len(remoteConds) > 0 {
			d.WriteString(" HAVING ")
			d.conditions(remoteConds)
		}
	}
	d.orderByClause(sortKeys)
	if hasLimit {
		d.limitClause()
	}
	d.lockingClause()
	return attrs
}

func (d *deparser) selectSQL(tlist []rexpr.TargetEntry, isSubquery bool) []int {
	d.WriteString("SELECT ")
	switch {
	case isSubquery:
		d.subqueryTargetList()
		return nil
	case d.rel.Kind != BaseRel:
		return d.explicitTargetList(tlist, false)
	}
	return d.targetList(d.rel.Table, d.rel.RTIndex, false, d.rel.AttrsUsed, false)
}

func (d *deparser) fromExpr(quals []rexpr.Node) {
	d.WriteString(" FROM ")
	var additional []string
	d.fromExprForRel(d.scan, d.scan.Kind != BaseRel, 0, nil, &additional)
	d.whereClause(quals, additional)
}

// targetList is deparseTargetList: the listed columns in catalog order.
func (d *deparser) targetList(tbl *catalog.Table, rtindex int, isReturning bool, used AttrSet, qualify bool) []int {
	var attrs []int
	sep := func() {
		if len(attrs) > 0 {
			d.WriteString(", ")
		} else if isReturning {
			d.WriteString(" RETURNING ")
		}
	}
	columns := tbl.Columns
	if byNumber := func(a, b catalog.Column) int { return a.Ordinal - b.Ordinal }; !slices.IsSortedFunc(columns, byNumber) {
		// A partition that is read in the order of its parent's columns.
		columns = slices.SortedFunc(slices.Values(columns), byNumber)
	}
	for _, c := range columns {
		attno := c.Ordinal + 1
		if c.Dropped || !used[0] && !used[attno] {
			continue
		}
		sep()
		d.columnRef(tbl, rtindex, attno, qualify)
		attrs = append(attrs, attno)
	}
	if used[ctidAttNo] {
		sep()
		if qualify {
			d.printf("%s%d.", relAliasPrefix, rtindex)
		}
		d.WriteString("ctid")
		attrs = append(attrs, ctidAttNo)
	}
	if len(attrs) == 0 && !isReturning {
		d.WriteString("NULL")
	}
	return attrs
}

func (d *deparser) lockingClause() {
	for _, relid := range d.scan.Relids() {
		// A sub-query's own SELECT locks its relations.
		if slices.Contains(d.scan.LowerSubqueryRels, relid) {
			continue
		}
		lock := ""
		if slices.Contains(d.rel.ResultRels, relid) {
			lock = " FOR UPDATE"
		} else {
			switch d.rel.RowMarks[relid] {
			case LockForKeyShare, LockForShare:
				lock = " FOR SHARE"
			case LockForNoKeyUpdate, LockForUpdate:
				lock = " FOR UPDATE"
			}
		}
		if lock == "" {
			continue
		}
		d.WriteString(lock)
		if d.scan.Kind == JoinRel {
			d.printf(" OF %s%d", relAliasPrefix, relid)
		}
	}
}

// whereClause is appendWhereClause.
func (d *deparser) whereClause(quals []rexpr.Node, additional []string) {
	if len(quals) == 0 && len(additional) == 0 {
		return
	}
	d.WriteString(" WHERE ")
	d.conditions(quals)
	for i, c := range additional {
		if i > 0 || len(quals) > 0 {
			d.WriteString(" AND ")
		}
		d.WriteString(c)
	}
}

// conditions is appendConditions.
func (d *deparser) conditions(quals []rexpr.Node) {
	for i, q := range quals {
		if i > 0 {
			d.WriteString(" AND ")
		}
		d.WriteByte('(')
		d.expr(q)
		d.WriteByte(')')
	}
}

// JoinTypeName is get_jointype_name.
func JoinTypeName(t JoinType) string {
	return [...]string{"INNER", "LEFT", "RIGHT", "FULL", "SEMI"}[t]
}

// explicitTargetList is deparseExplicitTargetList.
func (d *deparser) explicitTargetList(tlist []rexpr.TargetEntry, isReturning bool) []int {
	var attrs []int
	for i, t := range tlist {
		if i > 0 {
			d.WriteString(", ")
		} else if isReturning {
			d.WriteString(" RETURNING ")
		}
		d.expr(t.Expr)
		attrs = append(attrs, i+1)
	}
	if len(tlist) == 0 && !isReturning {
		d.WriteString("NULL")
	}
	return attrs
}

func (d *deparser) subqueryTargetList() {
	for i, n := range d.rel.Target {
		if i > 0 {
			d.WriteString(", ")
		}
		d.expr(n)
	}
	if len(d.rel.Target) == 0 {
		d.WriteString("NULL")
	}
}

// fromExprForRel is deparseFromExprForRel. ignoreRel is the target of a direct
// UPDATE or DELETE, 0 for none: it is left out, and the conditions it was
// joined by go to ignoreConds.
func (d *deparser) fromExprForRel(rel *RelInfo, useAlias bool, ignoreRel int, ignoreConds *[]rexpr.Node, additional *[]string) {
	if rel.Kind == BaseRel {
		d.relation(rel.Table)
		if useAlias {
			d.printf(" %s%d", relAliasPrefix, rel.RTIndex)
		}
		return
	}
	outerIsTarget, innerIsTarget := false, false
	joinClauses := rel.JoinClauses
	if ignoreRel > 0 && rel.member(ignoreRel) {
		if rel.JoinType == JoinInner {
			*ignoreConds = append(*ignoreConds, joinClauses...)
			joinClauses = nil
		}
		outerIsTarget = rel.Outer.Kind == BaseRel && rel.Outer.RTIndex == ignoreRel
		innerIsTarget = !outerIsTarget && rel.Inner.Kind == BaseRel && rel.Inner.RTIndex == ignoreRel
	}
	var outerSQL, innerSQL string
	var addOuter, addInner []string
	if !outerIsTarget {
		outerSQL = d.rangeTblRef(rel.Outer, rel.MakeOuterSubquery, ignoreRel, ignoreConds, &addOuter)
		if innerIsTarget {
			d.WriteString(outerSQL)
			*additional = append(*additional, addOuter...)
			return
		}
	}
	innerSQL = d.rangeTblRef(rel.Inner, rel.MakeInnerSubquery, ignoreRel, ignoreConds, &addInner)
	if rel.JoinType == JoinSemi {
		e := d.sub(rel)
		e.WriteString("EXISTS (SELECT NULL FROM " + innerSQL)
		e.whereClause(joinClauses, addInner)
		e.WriteByte(')')
		if e.err != nil {
			d.err = e.err
		}
		addInner = nil
		*additional = append(*additional, e.String())
	}
	if outerIsTarget {
		d.WriteString(innerSQL)
		*additional = append(*additional, addInner...)
		return
	}
	if rel.JoinType == JoinSemi {
		d.WriteString(outerSQL)
	} else {
		d.printf("(%s %s JOIN %s ON ", outerSQL, JoinTypeName(rel.JoinType), innerSQL)
		if len(joinClauses) > 0 {
			e := d.sub(rel)
			e.conditions(joinClauses)
			if e.err != nil {
				d.err = e.err
			}
			d.WriteString("(" + e.String() + ")")
		} else {
			d.WriteString("(TRUE)")
		}
		d.WriteByte(')')
	}
	*additional = append(append(*additional, addOuter...), addInner...)
}

// rangeTblRef is deparseRangeTblRef.
func (d *deparser) rangeTblRef(rel *RelInfo, makeSubquery bool, ignoreRel int, ignoreConds *[]rexpr.Node, additional *[]string) string {
	e := d.sub(rel)
	if makeSubquery {
		e.WriteByte('(')
		e.selectStmtForRel(nil, rel.RemoteConds, nil, false, true)
		e.printf(") %s%d", subqueryRelAliasPrefix, rel.RelationIndex)
		for i := range rel.Target {
			if i == 0 {
				e.WriteByte('(')
			} else {
				e.WriteString(", ")
			}
			e.printf("%s%d", subqueryColAliasPrefix, i+1)
		}
		if len(rel.Target) > 0 {
			e.WriteByte(')')
		}
	} else {
		e.fromExprForRel(rel, true, ignoreRel, ignoreConds, additional)
	}
	if e.err != nil {
		d.err = e.err
	}
	return e.String()
}

// ModifyTarget is the relation of an INSERT, UPDATE or DELETE and what the
// statement returns.
type ModifyTarget struct {
	RTIndex int
	Table   *catalog.Table
	// AfterRowTrigger: a local AFTER ROW trigger for the command exists, so the
	// whole row is fetched.
	AfterRowTrigger bool
	// WithCheckOptions and Returning name the columns to fetch back.
	WithCheckOptions []rexpr.Node
	Returning        []rexpr.Node
}

// InsertStmt is what DeparseInsertSQL returns. ValuesEndLen is the length of
// the statement up to the end of the VALUES list, for RebuildInsertSQL.
type InsertStmt struct {
	SQL            string
	RetrievedAttrs []int
	ValuesEndLen   int
}

func column(tbl *catalog.Table, attno int) *catalog.Column {
	for i := range tbl.Columns {
		if tbl.Columns[i].Ordinal+1 == attno {
			return &tbl.Columns[i]
		}
	}
	return nil
}

func isGenerated(tbl *catalog.Table, attno int) bool {
	c := column(tbl, attno)
	return c != nil && c.GeneratedAlways
}

// valuesRow writes "(…)" for one row and returns the next parameter number.
func (d *deparser) valuesRow(tbl *catalog.Table, targetAttrs []int, pindex int) int {
	d.WriteByte('(')
	for i, attno := range targetAttrs {
		if i > 0 {
			d.WriteString(", ")
		}
		if isGenerated(tbl, attno) {
			d.WriteString("DEFAULT")
		} else {
			d.WriteByte('$')
			d.WriteString(strconv.Itoa(pindex))
			pindex++
		}
	}
	d.WriteByte(')')
	return pindex
}

// DeparseInsertSQL is deparseInsertSql.
func DeparseInsertSQL(cat *rexpr.Catalog, t *ModifyTarget, targetAttrs []int, doNothing bool) (InsertStmt, error) {
	d := &deparser{cat: cat}
	d.WriteString("INSERT INTO ")
	d.relation(t.Table)
	if len(targetAttrs) > 0 {
		d.WriteByte('(')
		for i, attno := range targetAttrs {
			if i > 0 {
				d.WriteString(", ")
			}
			d.columnRef(t.Table, t.RTIndex, attno, false)
		}
		d.WriteString(") VALUES ")
		d.valuesRow(t.Table, targetAttrs, 1)
	} else {
		d.WriteString(" DEFAULT VALUES")
	}
	end := d.Len()
	if doNothing {
		d.WriteString(" ON CONFLICT DO NOTHING")
	}
	attrs := d.returningList(t)
	sql, err := d.result()
	return InsertStmt{SQL: sql, RetrievedAttrs: attrs, ValuesEndLen: end}, err
}

// RebuildInsertSQL is rebuildInsertSql: the statement with numRows further rows
// in its VALUES list. numParams is the number of parameters of one row.
func RebuildInsertSQL(tbl *catalog.Table, origQuery string, targetAttrs []int, valuesEndLen, numParams, numRows int) string {
	d := &deparser{}
	d.WriteString(origQuery[:valuesEndLen])
	pindex := numParams + 1
	for i := 0; i < numRows; i++ {
		d.WriteString(", ")
		pindex = d.valuesRow(tbl, targetAttrs, pindex)
	}
	d.WriteString(origQuery[valuesEndLen:])
	return d.String()
}

// DeparseUpdateSQL is deparseUpdateSql: one row by ctid, which is $1.
func DeparseUpdateSQL(cat *rexpr.Catalog, t *ModifyTarget, targetAttrs []int) (SelectStmt, error) {
	d := &deparser{cat: cat}
	d.WriteString("UPDATE ")
	d.relation(t.Table)
	d.WriteString(" SET ")
	pindex := 2
	for i, attno := range targetAttrs {
		if i > 0 {
			d.WriteString(", ")
		}
		d.columnRef(t.Table, t.RTIndex, attno, false)
		if isGenerated(t.Table, attno) {
			d.WriteString(" = DEFAULT")
		} else {
			d.printf(" = $%d", pindex)
			pindex++
		}
	}
	d.WriteString(" WHERE ctid = $1")
	attrs := d.returningList(t)
	sql, err := d.result()
	return SelectStmt{SQL: sql, RetrievedAttrs: attrs}, err
}

// DeparseDeleteSQL is deparseDeleteSql.
func DeparseDeleteSQL(cat *rexpr.Catalog, t *ModifyTarget) (SelectStmt, error) {
	d := &deparser{cat: cat}
	d.WriteString("DELETE FROM ")
	d.relation(t.Table)
	d.WriteString(" WHERE ctid = $1")
	attrs := d.returningList(t)
	sql, err := d.result()
	return SelectStmt{SQL: sql, RetrievedAttrs: attrs}, err
}

// DeparseDirectUpdateSQL is deparseDirectUpdateSql: the whole UPDATE runs
// remotely. rel is the target's scan or its join with other foreign tables;
// values are the new values of targetAttrs. For a join returning is the target
// list to fetch, otherwise t.Returning names the columns.
func DeparseDirectUpdateSQL(cat *rexpr.Catalog, rel *RelInfo, t *ModifyTarget, targetAttrs []int, values, remoteConds []rexpr.Node,
	returning []rexpr.TargetEntry, params *Params) (SelectStmt, error) {
	if len(targetAttrs) != len(values) {
		return SelectStmt{}, errors.New("postgres_fdw: UPDATE columns and values differ in number")
	}
	d := newDeparser(cat, rel, params)
	d.WriteString("UPDATE ")
	d.relation(t.Table)
	if rel.Kind == JoinRel {
		d.printf(" %s%d", relAliasPrefix, t.RTIndex)
	}
	d.WriteString(" SET ")
	for i, attno := range targetAttrs {
		if i > 0 {
			d.WriteString(", ")
		}
		d.columnRef(t.Table, t.RTIndex, attno, false)
		d.WriteString(" = ")
		d.expr(values[i])
	}
	return d.directModifyTail(" FROM ", t, remoteConds, returning)
}

// DeparseDirectDeleteSQL is deparseDirectDeleteSql.
func DeparseDirectDeleteSQL(cat *rexpr.Catalog, rel *RelInfo, t *ModifyTarget, remoteConds []rexpr.Node,
	returning []rexpr.TargetEntry, params *Params) (SelectStmt, error) {
	d := newDeparser(cat, rel, params)
	d.WriteString("DELETE FROM ")
	d.relation(t.Table)
	if rel.Kind == JoinRel {
		d.printf(" %s%d", relAliasPrefix, t.RTIndex)
	}
	return d.directModifyTail(" USING ", t, remoteConds, returning)
}

func (d *deparser) directModifyTail(from string, t *ModifyTarget, remoteConds []rexpr.Node, returning []rexpr.TargetEntry) (SelectStmt, error) {
	var additional []string
	if d.rel.Kind == JoinRel {
		var ignored []rexpr.Node
		d.WriteString(from)
		d.fromExprForRel(d.rel, true, t.RTIndex, &ignored, &additional)
		remoteConds = slices.Concat(remoteConds, ignored)
	}
	d.whereClause(remoteConds, additional)
	var attrs []int
	if d.rel.Kind == JoinRel {
		attrs = d.explicitTargetList(returning, true)
	} else {
		attrs = d.returningList(&ModifyTarget{RTIndex: t.RTIndex, Table: t.Table, Returning: t.Returning})
	}
	sql, err := d.result()
	return SelectStmt{SQL: sql, RetrievedAttrs: attrs}, err
}

// returningList is deparseReturningList.
func (d *deparser) returningList(t *ModifyTarget) []int {
	used := AttrSet{}
	if t.AfterRowTrigger {
		used[0] = true
	}
	for _, n := range slices.Concat(t.WithCheckOptions, t.Returning) {
		PullVarattnos(used, n, t.RTIndex)
	}
	if len(used) == 0 {
		return nil
	}
	return d.targetList(t.Table, t.RTIndex, true, used, false)
}

func relationName(tbl *catalog.Table) string {
	d := &deparser{}
	d.relation(tbl)
	return d.String()
}

// DeparseAnalyzeSizeSQL is deparseAnalyzeSizeSql.
func DeparseAnalyzeSizeSQL(tbl *catalog.Table) string {
	return fmt.Sprintf("SELECT pg_catalog.pg_relation_size(%s::pg_catalog.regclass) / %d", StringLiteral(relationName(tbl)), blockSize)
}

// DeparseAnalyzeInfoSQL is deparseAnalyzeInfoSql.
func DeparseAnalyzeInfoSQL(tbl *catalog.Table) string {
	return "SELECT reltuples, relkind FROM pg_catalog.pg_class WHERE oid = " + StringLiteral(relationName(tbl)) + "::pg_catalog.regclass"
}

// SamplingMethod is PgFdwSamplingMethod without "auto", which the caller
// resolves.
type SamplingMethod uint8

const (
	SampleOff SamplingMethod = iota
	SampleRandom
	SampleSystem
	SampleBernoulli
)

// DeparseAnalyzeSQL is deparseAnalyzeSql.
func DeparseAnalyzeSQL(tbl *catalog.Table, method SamplingMethod, frac float64) SelectStmt {
	d := &deparser{}
	d.WriteString("SELECT ")
	attrs := d.targetList(tbl, 0, false, AttrSet{0: true}, false)
	d.WriteString(" FROM ")
	d.relation(tbl)
	switch method {
	case SampleRandom:
		d.printf(" WHERE pg_catalog.random() < %f", frac)
	case SampleSystem:
		d.printf(" TABLESAMPLE SYSTEM(%f)", 100*frac)
	case SampleBernoulli:
		d.printf(" TABLESAMPLE BERNOULLI(%f)", 100*frac)
	}
	return SelectStmt{SQL: d.String(), RetrievedAttrs: attrs}
}

// DeparseTruncateSQL is deparseTruncateSql.
func DeparseTruncateSQL(tbls []*catalog.Table, cascade, restartSeqs bool) string {
	names := make([]string, len(tbls))
	for i, t := range tbls {
		names[i] = relationName(t)
	}
	identity, behavior := "CONTINUE", "RESTRICT"
	if restartSeqs {
		identity = "RESTART"
	}
	if cascade {
		behavior = "CASCADE"
	}
	return "TRUNCATE " + strings.Join(names, ", ") + " " + identity + " IDENTITY " + behavior
}

// columnRef is deparseColumnRef.
func (d *deparser) columnRef(tbl *catalog.Table, rtindex, attno int, qualify bool) {
	rel := ""
	if qualify {
		rel = fmt.Sprintf("%s%d.", relAliasPrefix, rtindex)
	}
	switch {
	case attno == ctidAttNo:
		d.WriteString(rel + "ctid")
	case attno < 0:
		// The remote value would not mean anything here.
		val := uint32(0)
		if attno == tableOidAttNo {
			val = tbl.OID
		}
		if qualify {
			d.printf("CASE WHEN (%s*)::text IS NOT NULL THEN %d END", rel, val)
		} else {
			d.printf("%d", val)
		}
	case attno == 0:
		if qualify {
			d.printf("CASE WHEN (%s*)::text IS NOT NULL THEN ", rel)
		}
		d.WriteString("ROW(")
		d.targetList(tbl, rtindex, false, AttrSet{0: true}, qualify)
		d.WriteByte(')')
		if qualify {
			d.WriteString(" END")
		}
	default:
		c := column(tbl, attno)
		if c == nil {
			d.fail(fmt.Sprintf("no column %d in %s", attno, tbl.Name))
			return
		}
		name, ok := option(c.FDWOptions, "column_name")
		if !ok {
			name = c.Name
		}
		d.WriteString(rel + quote(name))
	}
}

// relation is deparseRelation.
func (d *deparser) relation(tbl *catalog.Table) {
	schema, ok := option(tbl.ForeignOptions, "schema_name")
	if !ok {
		if schema = tbl.Schema; schema == "" {
			schema = "public"
		}
	}
	name, ok := option(tbl.ForeignOptions, "table_name")
	if !ok {
		name = tbl.Name
	}
	d.WriteString(quote(schema) + "." + quote(name))
}

// StringLiteral is deparseStringLiteral.
func StringLiteral(s string) string {
	out := "'" + strings.ReplaceAll(s, "'", "''") + "'"
	if strings.Contains(s, `\`) {
		out = "E" + strings.ReplaceAll(out, `\`, `\\`)
	}
	return out
}

// expr is deparseExpr.
func (d *deparser) expr(n rexpr.Node) {
	switch x := n.(type) {
	case nil:
	case *rexpr.Var:
		d.varRef(x)
	case *rexpr.Const:
		d.constant(x, 0)
	case *rexpr.Param:
		d.remoteParam(x)
	case *rexpr.SubscriptingRef:
		d.subscriptingRef(x)
	case *rexpr.FuncExpr:
		d.funcExpr(x)
	case *rexpr.OpExpr:
		d.opExpr(x)
	case *rexpr.DistinctExpr:
		d.WriteByte('(')
		d.expr(x.Args[0])
		d.WriteString(" IS DISTINCT FROM ")
		d.expr(x.Args[1])
		d.WriteByte(')')
	case *rexpr.ScalarArrayOpExpr:
		d.WriteByte('(')
		d.expr(x.Args[0])
		d.WriteByte(' ')
		d.operatorName(x.Op)
		if x.UseOr {
			d.WriteString(" ANY (")
		} else {
			d.WriteString(" ALL (")
		}
		d.expr(x.Args[1])
		d.WriteString("))")
	case *rexpr.RelabelType:
		d.expr(x.Arg)
		if x.Format != rexpr.ImplicitCast {
			d.WriteString("::" + d.cat.FormatType(x.TypeOID, x.TypeMod))
		}
	case *rexpr.BoolExpr:
		d.boolExpr(x)
	case *rexpr.NullTest:
		d.nullTest(x)
	case *rexpr.CaseExpr:
		d.caseExpr(x)
	case *rexpr.ArrayExpr:
		d.WriteString("ARRAY[")
		d.list(x.Elems)
		d.WriteByte(']')
		if len(x.Elems) == 0 {
			d.WriteString("::" + d.cat.FormatType(x.TypeOID, -1))
		}
	case *rexpr.Aggref:
		d.aggref(x)
	default:
		d.fail(fmt.Sprintf("unsupported expression type for deparse: %T", n))
	}
}

func (d *deparser) list(ns []rexpr.Node) {
	for i, n := range ns {
		if i > 0 {
			d.WriteString(", ")
		}
		d.expr(n)
	}
}

// varRef is deparseVar.
func (d *deparser) varRef(v *rexpr.Var) {
	if relno, colno, ok := d.subqueryVar(v, d.scan); ok {
		d.printf("%s%d.%s%d", subqueryRelAliasPrefix, relno, subqueryColAliasPrefix, colno)
		return
	}
	if base := d.scan.base(v.RTIndex); base != nil {
		d.columnRef(base.Table, v.RTIndex, v.AttNo, d.scan.Kind != BaseRel)
		return
	}
	d.remoteParam(v)
}

// remoteParam is printRemoteParam and printRemotePlaceholder with the lookup in
// the parameter list.
func (d *deparser) remoteParam(n rexpr.Node) {
	typ := d.cat.FormatType(n.Type(), n.Typmod())
	if d.params == nil {
		d.printf("((SELECT null::%s)::%s)", typ, typ)
		return
	}
	i := slices.IndexFunc(d.params.List, func(p rexpr.Node) bool { return rexpr.Equal(p, n) })
	if i < 0 {
		i = len(d.params.List)
		d.params.List = append(d.params.List, n)
	}
	d.printf("$%d::%s", i+1, typ)
}

// constant is deparseConst. showType is 0 for a label where the literal alone
// would be read as another type, positive for always, -1 for never and -2 for
// a label unless the literal is a string.
func (d *deparser) constant(c *rexpr.Const, showType int) {
	label := "::" + d.cat.FormatType(c.TypeOID, c.TypeMod)
	if c.IsNull {
		d.WriteString("NULL")
		if showType >= 0 {
			d.WriteString(label)
		}
		return
	}
	isFloat, isString := false, false
	switch c.TypeOID {
	case int2OID, int4OID, int8OID, oidOID, float4OID, float8OID, numericOID:
		if strings.Trim(c.Value, "0123456789+-eE.") != "" { // NaN, Infinity
			d.WriteString("'" + c.Value + "'")
			break
		}
		if c.Value[0] == '+' || c.Value[0] == '-' {
			d.WriteString("(" + c.Value + ")")
		} else {
			d.WriteString(c.Value)
		}
		isFloat = strings.ContainsAny(c.Value, "eE.")
	case bitOID, varbitOID:
		d.WriteString("B'" + c.Value + "'")
	case boolOID:
		if c.Value == "t" {
			d.WriteString("true")
		} else {
			d.WriteString("false")
		}
	default:
		d.WriteString(StringLiteral(c.Value))
		isString = true
	}
	if showType == -1 {
		return
	}
	need := true
	switch c.TypeOID {
	case boolOID, int4OID, unknownOID:
		need = false
	case numericOID:
		need = !isFloat || c.TypeMod >= 0
	default:
		if showType == -2 {
			need = !isString
		}
	}
	if need || showType > 0 {
		d.WriteString(label)
	}
}

func (d *deparser) subscriptingRef(x *rexpr.SubscriptingRef) {
	d.WriteByte('(')
	if _, ok := x.Expr.(*rexpr.Var); ok {
		d.expr(x.Expr)
	} else {
		d.WriteByte('(')
		d.expr(x.Expr)
		d.WriteByte(')')
	}
	for i, up := range x.Upper {
		d.WriteByte('[')
		if i < len(x.Lower) {
			d.expr(x.Lower[i])
			d.WriteByte(':')
		}
		d.expr(up)
		d.WriteByte(']')
	}
	d.WriteByte(')')
}

func (d *deparser) funcExpr(x *rexpr.FuncExpr) {
	switch x.Format {
	case rexpr.ImplicitCast:
		d.expr(x.Args[0])
		return
	case rexpr.ExplicitCast:
		d.expr(x.Args[0])
		d.WriteString("::" + d.cat.FormatType(x.TypeOID, x.TypeMod))
		return
	}
	d.functionName(x.Func)
	d.WriteByte('(')
	for i, a := range x.Args {
		if i > 0 {
			d.WriteString(", ")
		}
		if x.Variadic && i == len(x.Args)-1 {
			d.WriteString("VARIADIC ")
		}
		d.expr(a)
	}
	d.WriteByte(')')
}

func (d *deparser) opExpr(x *rexpr.OpExpr) {
	right := x.Args[len(x.Args)-1]
	suppressRight := false
	d.WriteByte('(')
	if len(x.Args) == 2 {
		left := x.Args[0]
		leftConst, isLeftConst := left.(*rexpr.Const)
		suppressLeft := false
		// The server resolves an unlabelled literal beside a column to the
		// column's type.
		if left.Type() == right.Type() {
			if isLeftConst {
				suppressLeft = d.isPlainForeignVar(right)
			} else if _, ok := right.(*rexpr.Const); ok {
				suppressRight = d.isPlainForeignVar(left)
			}
		}
		if suppressLeft {
			d.constant(leftConst, -2)
		} else {
			d.expr(left)
		}
		d.WriteByte(' ')
	}
	d.operatorName(x.Op)
	d.WriteByte(' ')
	if suppressRight {
		d.constant(right.(*rexpr.Const), -2)
	} else {
		d.expr(right)
	}
	d.WriteByte(')')
}

func (d *deparser) isPlainForeignVar(n rexpr.Node) bool {
	if r, ok := n.(*rexpr.RelabelType); ok && r.Format == rexpr.ImplicitCast {
		n = r.Arg
	}
	v, ok := n.(*rexpr.Var)
	return ok && d.scan.member(v.RTIndex)
}

func (d *deparser) operatorName(oid uint32) {
	o := d.cat.Oper(oid)
	switch {
	case o == nil:
		d.fail(fmt.Sprintf("cache lookup failed for operator %d", oid))
	case o.Schema != "":
		d.printf("OPERATOR(%s.%s)", quote(o.Schema), o.Name)
	default:
		d.WriteString(o.Name)
	}
}

// functionName is appendFunctionName.
func (d *deparser) functionName(oid uint32) {
	p := d.cat.Proc(oid)
	if p == nil {
		d.fail(fmt.Sprintf("cache lookup failed for function %d", oid))
		return
	}
	if p.Schema != "" {
		d.WriteString(quote(p.Schema) + ".")
	}
	d.WriteString(quote(p.Name))
}

func (d *deparser) boolExpr(x *rexpr.BoolExpr) {
	if x.Op == rexpr.NotExpr {
		d.WriteString("(NOT ")
		d.expr(x.Args[0])
		d.WriteByte(')')
		return
	}
	op := " AND "
	if x.Op == rexpr.OrExpr {
		op = " OR "
	}
	d.WriteByte('(')
	for i, a := range x.Args {
		if i > 0 {
			d.WriteString(op)
		}
		d.expr(a)
	}
	d.WriteByte(')')
}

func (d *deparser) nullTest(x *rexpr.NullTest) {
	d.WriteByte('(')
	d.expr(x.Arg)
	switch {
	case (x.IsRow || !d.cat.IsRowType(x.Arg.Type())) && x.IsNull:
		d.WriteString(" IS NULL)")
	case x.IsRow || !d.cat.IsRowType(x.Arg.Type()):
		d.WriteString(" IS NOT NULL)")
	case x.IsNull:
		d.WriteString(" IS NOT DISTINCT FROM NULL)")
	default:
		d.WriteString(" IS DISTINCT FROM NULL)")
	}
}

func (d *deparser) caseExpr(x *rexpr.CaseExpr) {
	d.WriteString("(CASE")
	if x.Arg != nil {
		d.WriteByte(' ')
		d.expr(x.Arg)
	}
	for _, w := range x.Whens {
		d.WriteString(" WHEN ")
		if x.Arg == nil {
			d.expr(w.Cond)
		} else if op, ok := w.Cond.(*rexpr.OpExpr); ok && len(op.Args) == 2 {
			d.expr(op.Args[1])
		} else {
			d.fail("unexpected CASE comparison")
		}
		d.WriteString(" THEN ")
		d.expr(w.Result)
	}
	if x.Default != nil {
		d.WriteString(" ELSE ")
		d.expr(x.Default)
	}
	d.WriteString(" END)")
}

func (d *deparser) aggref(x *rexpr.Aggref) {
	d.functionName(x.Func)
	d.WriteByte('(')
	if len(x.Distinct) > 0 {
		d.WriteString("DISTINCT ")
	}
	if x.Kind != 'n' {
		d.list(x.DirectArgs)
		d.WriteString(") WITHIN GROUP (ORDER BY ")
		d.aggOrderBy(x.Order, x.Args)
	} else {
		if x.Star {
			d.WriteByte('*')
		}
		first := true
		for i, t := range x.Args {
			if t.Junk {
				continue
			}
			if !first {
				d.WriteString(", ")
			}
			first = false
			if x.Variadic && i == len(x.Args)-1 {
				d.WriteString("VARIADIC ")
			}
			d.expr(t.Expr)
		}
		if len(x.Order) > 0 {
			d.WriteString(" ORDER BY ")
			d.aggOrderBy(x.Order, x.Args)
		}
	}
	if x.Filter != nil {
		d.WriteString(") FILTER (WHERE ")
		d.expr(x.Filter)
	}
	d.WriteByte(')')
}

// aggOrderBy is appendAggOrderBy.
func (d *deparser) aggOrderBy(order []rexpr.SortGroupClause, tlist []rexpr.TargetEntry) {
	for i, s := range order {
		if i > 0 {
			d.WriteString(", ")
		}
		if n := d.sortGroupClause(s.Ref, tlist, false); n != nil {
			d.orderBySuffix(s.SortOp, n.Type(), s.NullsFirst)
		}
	}
}

// orderBySuffix is appendOrderBySuffix.
func (d *deparser) orderBySuffix(sortOp, typ uint32, nullsFirst bool) {
	lt, _, gt, ok := d.cat.SortOperators(typ)
	switch {
	case ok && sortOp == lt:
		d.WriteString(" ASC")
	case ok && sortOp == gt:
		d.WriteString(" DESC")
	default:
		d.WriteString(" USING ")
		d.operatorName(sortOp)
	}
	if nullsFirst {
		d.WriteString(" NULLS FIRST")
	} else {
		d.WriteString(" NULLS LAST")
	}
}

// groupByClause is appendGroupByClause.
func (d *deparser) groupByClause(tlist []rexpr.TargetEntry) {
	for i, g := range d.rel.GroupClause {
		if i == 0 {
			d.WriteString(" GROUP BY ")
		} else {
			d.WriteString(", ")
		}
		d.sortGroupClause(g.Ref, tlist, true)
	}
}

// orderByClause is appendOrderByClause. A constant needs no sorting, and the
// server would read it as a column number.
func (d *deparser) orderByClause(keys []SortKey) {
	sep := " ORDER BY "
	for _, k := range keys {
		if _, ok := k.Expr.(*rexpr.Const); ok {
			continue
		}
		d.WriteString(sep)
		sep = ", "
		d.expr(k.Expr)
		d.orderBySuffix(k.SortOp, k.Expr.Type(), k.NullsFirst)
	}
}

// limitClause is appendLimitClause.
func (d *deparser) limitClause() {
	if d.rel.LimitCount != nil {
		d.WriteString(" LIMIT ")
		d.expr(d.rel.LimitCount)
	}
	if d.rel.LimitOffset != nil {
		d.WriteString(" OFFSET ")
		d.expr(d.rel.LimitOffset)
	}
}

// sortGroupClause is deparseSortGroupClause.
func (d *deparser) sortGroupClause(ref int, tlist []rexpr.TargetEntry, forceColno bool) rexpr.Node {
	t := sortGroupTarget(ref, tlist)
	if t == nil {
		d.fail("ORDER/GROUP BY expression not found in targetlist")
		return nil
	}
	if forceColno {
		d.printf("%d", slices.IndexFunc(tlist, func(e rexpr.TargetEntry) bool { return e.Ref == ref })+1)
		return t.Expr
	}
	switch x := t.Expr.(type) {
	case *rexpr.Const:
		d.constant(x, 1) // unlabelled it would be a column number
	case *rexpr.Var:
		d.expr(x)
	default:
		d.WriteByte('(')
		d.expr(x)
		d.WriteByte(')')
	}
	return t.Expr
}

// subqueryVar is is_subquery_var: the sub-query and column aliases of a column
// that a sub-query in the FROM clause produces.
func (d *deparser) subqueryVar(v *rexpr.Var, rel *RelInfo) (relno, colno int, ok bool) {
	if rel.Kind != JoinRel || !slices.Contains(rel.LowerSubqueryRels, v.RTIndex) {
		return 0, 0, false
	}
	side, made := rel.Inner, rel.MakeInnerSubquery
	if rel.Outer.member(v.RTIndex) {
		side, made = rel.Outer, rel.MakeOuterSubquery
	}
	if !made {
		return d.subqueryVar(v, side)
	}
	i := slices.IndexFunc(side.Target, func(n rexpr.Node) bool {
		t, ok := n.(*rexpr.Var)
		return ok && t.RTIndex == v.RTIndex && t.AttNo == v.AttNo
	})
	if i < 0 {
		d.fail("unexpected expression in subquery output")
	}
	return side.RelationIndex, i + 1, true
}

// Type OIDs deparseConst treats specially.
const (
	boolOID    = 16
	int8OID    = 20
	int2OID    = 21
	int4OID    = 23
	textOID    = 25
	oidOID     = 26
	float4OID  = 700
	float8OID  = 701
	unknownOID = 705
	bitOID     = 1560
	varbitOID  = 1562
	numericOID = 1700
)
