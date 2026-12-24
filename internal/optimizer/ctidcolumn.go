package optimizer

import (
	"reflect"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// M0146-0238 — `ctid` as a column of the scan that reads it.
//
// A `*CTIDExpr` reads the block/offset the heap scan stamps into its own
// slot (MaterializedSlot.hasCTID). That side channel belongs to ONE scanned
// row, so it survives only on plans where the expression is evaluated
// directly over that scan: a join's merged row, a WindowAgg's buffered rows
// and a semi-join's outer side all carry no TID, and `a.ctid` read NULL
// there. PG has no such channel: ctid is system attribute -1 of the
// relation, a Var the scan emits like any other column, which a join or a
// window passes up unchanged.
//
// The planner reproduces that for the statements that need it: when a
// SELECT reads `ctid` and is more than one plain relation scanned directly
// (a join, a window stage, or a WHERE sublink that may become a join), each
// base-table scan the reference can name is wrapped in a Project that
// appends the row's ctid as a trailing column (wrapWithCtid), and the
// reference resolves to that column like `tableoid` does for a partition
// leaf (resolveCtidForBinding). A lone relation keeps the side channel, so
// its TID scans and index paths are untouched.
//
// Only a relation has a ctid: a FROM subquery, a CTE, a view, a function
// or a VALUES list does not (PG's scanNSItemForColumn looks system columns
// up only for RTE_RELATION), so a reference to one is 42703, and a bare
// `ctid` beside a LATERAL subquery names the one relation, not an ambiguity.

// ctidNeed records which relations of the statement being planned get a
// ctid column: every one (`all`, a bare `ctid` was read) or those whose
// reference name is in `quals`.
type ctidNeed struct {
	all   bool
	quals map[string]bool
}

// wants reports whether the relation referenced as `ref` (its alias, or its
// name when it has none) gets a ctid column.
func (n *ctidNeed) wants(ref string) bool {
	if n == nil {
		return false
	}
	return n.all || n.quals[strings.ToLower(ref)]
}

// statementCtidNeed decides the ctid columns of s's FROM clause. nil means
// none: s reads no ctid, or reads it from a single relation planned as a
// bare scan (pulled forces the wrap — s is a sublink body being spliced
// into its parent's join).
func statementCtidNeed(s *parser.SelectStmt, pulled bool) *ctidNeed {
	if s == nil || len(s.FromExprs) == 0 && len(s.From) == 0 {
		return nil
	}
	if !pulled && singleScanStatement(s) {
		return nil
	}
	n := &ctidNeed{}
	collectCtidRefs(reflect.ValueOf(s), "ctid", n, 0)
	if !n.all && len(n.quals) == 0 {
		return nil
	}
	return n
}

// collectCtidRefs records every reference to the system column col reachable from v — the
// statement's own clauses, its sublinks (a correlated `t.ctid` inside one
// names this level's t) and its FROM subqueries. A subquery's own reference
// over-states the need, which costs only a wrapped scan.
func collectCtidRefs(v reflect.Value, col string, n *ctidNeed, depth int) {
	if depth > 128 || !v.IsValid() {
		return
	}
	switch v.Kind() {
	case reflect.Interface:
		if !v.IsNil() {
			collectCtidRefs(v.Elem(), col, n, depth+1)
		}
	case reflect.Ptr:
		if v.IsNil() || !v.CanInterface() {
			return
		}
		if cr, ok := v.Interface().(*parser.ColumnRef); ok {
			if strings.EqualFold(cr.Column, col) {
				if cr.Table == "" {
					n.all = true
				} else {
					if n.quals == nil {
						n.quals = map[string]bool{}
					}
					n.quals[strings.ToLower(cr.Table)] = true
				}
			}
			return
		}
		collectCtidRefs(v.Elem(), col, n, depth+1)
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			if f := v.Field(i); f.CanInterface() {
				collectCtidRefs(f, col, n, depth+1)
			}
		}
	case reflect.Slice, reflect.Array:
		for i := 0; i < v.Len(); i++ {
			collectCtidRefs(v.Index(i), col, n, depth+1)
		}
	case reflect.Map:
		iter := v.MapRange()
		for iter.Next() {
			collectCtidRefs(iter.Value(), col, n, depth+1)
		}
	}
}

// singleScanStatement reports a statement whose ctid reads are evaluated
// directly over its one relation's scan: one plain FROM item, no join, no
// window stage, and no WHERE sublink a pull-up could turn into a join.
func singleScanStatement(s *parser.SelectStmt) bool {
	var base parser.RangeVar
	switch {
	case len(s.FromExprs) == 1 && len(s.FromExprs[0].Joins) == 0:
		base = s.FromExprs[0].Base
	case len(s.FromExprs) == 0 && len(s.From) == 1:
		base = s.From[0] // the flattened list a FromExprs-less statement keeps
	default:
		return false
	}
	if base.Subquery != nil || base.TableFunc != nil {
		return false
	}
	if needsWindowStage(s) {
		return false
	}
	return !whereHasPullableSublink(s.Where)
}

// whereHasPullableSublink reports an EXISTS or IN/ANY (subquery) among the
// AND/OR/NOT structure of a WHERE clause — the sublinks the pull-up may
// turn into a semi or anti join. Over-reporting only costs a wrapped scan.
func whereHasPullableSublink(e parser.Expr) bool {
	switch x := e.(type) {
	case *parser.BinaryOp:
		if x.Op == parser.OpAnd || x.Op == parser.OpOr {
			return whereHasPullableSublink(x.Left) || whereHasPullableSublink(x.Right)
		}
	case *parser.UnaryOp:
		if x.Op == parser.OpNot {
			return whereHasPullableSublink(x.Operand)
		}
	case *parser.ExistsExpr:
		return true
	case *parser.InExpr:
		return x.Subquery != nil
	}
	return false
}

// wrapWithCtid wraps a base-table scan in a Project that copies its row and
// appends the scanned row's ctid, evaluated directly over the scan where
// the TID side channel is still the row's own.
func wrapWithCtid(child Node, sourceIdx int16, pos int) Node {
	in := child.Output()
	targets := make([]Expr, len(in)+1)
	for i, c := range in {
		targets[i] = &ColumnRef{pos: pos, Index: i, Name: c.Name, Type: c.Type, SourceTableIdx: c.SourceTableIdx}
	}
	targets[len(in)] = &CTIDExpr{pos: pos}
	out := make(Schema, len(in)+1)
	copy(out, in)
	out[len(in)] = SchemaColumn{Name: "ctid", Type: catalog.Type{Name: "tid"}, SourceTableIdx: sourceIdx}
	return &Project{pos: pos, Child: child, Targets: targets, schema: out}
}

// bindingIsRelation reports a binding that names a relation, the only range
// entry with system columns.
func bindingIsRelation(b rangeBinding) bool {
	return catalog.HasSystemColumns(b.table) && !b.cteRef && !b.view
}

// resolveCtidForBinding is a `ctid` reference to binding b: its ctid column
// when the scan carries one, else the scan's TID side channel.
func resolveCtidForBinding(b rangeBinding, level, pos int) Expr {
	if b.ctidColIdx > 0 {
		idx := b.offset + b.ctidColIdx
		typ := catalog.Type{Name: "tid"}
		if level == 0 {
			return &ColumnRef{pos: pos, Index: idx, Name: "ctid", Type: typ, SourceTableIdx: b.sourceIdx}
		}
		return &OuterColumnRef{pos: pos, Level: level, Index: idx, Name: "ctid", Type: typ, SourceTableIdx: b.sourceIdx}
	}
	if level > 0 {
		return &OuterColumnRef{pos: pos, Level: level, Index: CTIDIndex, Name: "ctid", Type: catalog.Type{Name: "tid"}, SourceTableIdx: b.sourceIdx}
	}
	return &CTIDExpr{pos: pos}
}

// CTIDIndex is the Index of an OuterColumnRef that reads the ctid the outer row
// carries beside its columns (SelfItemPointerAttributeNumber).
const CTIDIndex = -1

// readsCtid is the first expression in e, outside of its sublinks, that is the
// ctid of a relation of ctx.
func readsCtid(e Expr, ctx *resolveContext) (found Expr) {
	walkExprTree(e, func(x Expr) {
		is := func(b rangeBinding) bool {
			c, ok := x.(*ColumnRef)
			return ok && b.ctidColIdx > 0 && c.Index == b.offset+b.ctidColIdx
		}
		if _, own := x.(*CTIDExpr); found == nil && (own || slices.ContainsFunc(ctx.bindings, is)) {
			found = x
		}
	})
	return found
}

// foreignCtidWants reports whether the statement reads ctid of a foreign table
// with this alias or name. Such a scan always returns it as a column, also when
// it is the only relation: the wrapper has to know before it plans the scan.
func (s *rtableScope) foreignCtidWants(alias, name string) bool {
	if s == nil || s.ctidStmt == nil {
		return false
	}
	n := &ctidNeed{}
	collectCtidRefs(reflect.ValueOf(s.ctidStmt), "ctid", n, 0)
	if alias == "" {
		alias = name
	}
	return n.wants(alias)
}

// tableoidWants reports whether the statement reads tableoid of a table with
// this alias or name.
func (s *rtableScope) tableoidWants(alias, name string) bool {
	if s == nil || s.ctidStmt == nil {
		return false
	}
	if s.tableoidStmt != s.ctidStmt {
		s.tableoidStmt, s.tableoid = s.ctidStmt, &ctidNeed{}
		collectCtidRefs(reflect.ValueOf(s.ctidStmt), "tableoid", s.tableoid, 0)
	}
	if alias == "" {
		alias = name
	}
	return s.tableoid.wants(alias)
}

// addTableoidColumn makes tableoid a column of a scan on the nullable side of an
// outer join: only so is it NULL in a row that the join did not find. Elsewhere
// it is a constant (resolveTableoidForBinding).
func addTableoidColumn(n Node, b *rangeBinding, sourceIdx int16, pos int) Node {
	oid := b.table.OID
	if b.singleLeafOID != 0 {
		oid = b.singleLeafOID
	}
	b.tableOidColIdx = len(n.Output())
	if fs, ok := n.(*ForeignScan); ok {
		// The wrapper knows the column, so that a join of the scan can still be
		// done by the remote server.
		fs.addTableoidColumn(sourceIdx)
		return fs
	}
	return wrapWithTableoid(n, oid, sourceIdx, pos)
}

// takeNullable tells whether the FROM item planned now is on the nullable side
// of an outer join. What is planned inside it is not.
func (s *rtableScope) takeNullable() bool {
	if s == nil {
		return false
	}
	n := s.nullable
	s.nullable = false
	return n
}

// setCtidStmt makes s the statement foreignCtidWants reads, until the returned
// function is called.
func (sc *rtableScope) setCtidStmt(s parser.Stmt) func() {
	if sc == nil {
		return func() {}
	}
	saved := sc.ctidStmt
	sc.ctidStmt = s
	return func() { sc.ctidStmt = saved }
}
