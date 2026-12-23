// Package analyzer performs semantic validation on parsed SQL trees.
//
// v0 keeps this intentionally small: name resolution plus lightweight
// expression type checks across DML/SELECT statements.
package analyzer

import (
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// AnalyzeError is a structured analyzer failure with SQLSTATE-style code.
type AnalyzeError struct {
	Pos     int
	Code    string
	Message string
	Hint    string // optional hint; propagated to PlanError.Hint by toPlanError. M0097-0004.
	Detail  string // optional errdetail; propagated to PlanError.Detail by toPlanError.
}

func (e *AnalyzeError) Error() string {
	if e.Code == "" {
		return fmt.Sprintf("analyzer error: %s (byte %d)", e.Message, e.Pos)
	}
	return fmt.Sprintf("%s: %s (byte %d)", e.Code, e.Message, e.Pos)
}

func analyzeError(pos int, code, msg string) *AnalyzeError {
	return &AnalyzeError{Pos: pos, Code: code, Message: msg}
}

func analyzeErrorWithHint(pos int, code, msg, hint string) *AnalyzeError {
	return &AnalyzeError{Pos: pos, Code: code, Message: msg, Hint: hint}
}

// pgTimeName returns the PostgreSQL display name for a time/timestamp type
// as used in "operator is not unique" error messages. M0097-0004.
func pgTimeName(typName string) string {
	switch strings.ToLower(typName) {
	case "time":
		return "time without time zone"
	case "timetz":
		return "time with time zone"
	case "timestamp":
		return "timestamp without time zone"
	case "timestamptz":
		return "timestamp with time zone"
	case "date":
		return "date"
	}
	return typName
}

type scope struct {
	rels []scopeRel
	// parent is the lexical-scope parent for correlated
	// subqueries — set when analyzing a subquery's inner
	// SELECT so column refs that don't resolve locally walk
	// up. nil for the top-level SELECT.
	parent *scope
	// cat is the catalog. Threaded via the scope so the
	// SubqueryExpr / ExistsExpr / InExpr handlers can recurse
	// into analyzeSelectWithParent without re-piping cat as a
	// separate parameter through every helper.
	cat catalog.Catalog
	// ctes maps CTE name → synthetic *catalog.Table built from
	// the inner SELECT's target list. Populated by analyzeWith
	// when a statement carries a WITH clause; consulted by
	// resolveTable before falling through to the catalog. The
	// scope chain is walked head-first so an inner WITH shadows
	// an outer-scope CTE of the same name (mirrors PostgreSQL).
	// nil for pre-M0016 callers — every existing test path goes
	// straight through to lookupTable. See M0016-0001.
	ctes map[string]*catalog.Table
}

// scopeRelIsRelation reports a range entry that names a relation, the only one
// with system columns (PG's scanNSItemForColumn looks system columns up only for
// RTE_RELATION): a FROM subquery, CTE, view or function has none. M0146-0238;
// the planner's twin is bindingIsRelation.
func scopeRelIsRelation(r scopeRel) bool {
	return catalog.HasSystemColumns(r.table)
}

type scopeRel struct {
	table *catalog.Table
	alias string
	// qualifiedOnly hides this rel from the unqualified
	// column-resolution path. Used by ON CONFLICT DO UPDATE
	// (M0017-0001 step 2) to wire `excluded` into the scope as a
	// pseudo-table without creating a bare-`col` ambiguity with
	// the target table — `excluded.col` resolves only via the
	// fully-qualified path. Mirrors upstream's name-resolution
	// rule for the EXCLUDED pseudo-relation.
	qualifiedOnly bool
	// rowVersion marks `old` and `new` of RETURNING, which have a ctid.
	rowVersion bool
	// blockOriginalName, when set alongside an alias, causes a
	// deferred error when the underlying table name is used as a
	// qualifier — only the alias is valid. The error is deferred
	// (not immediate) so a qualifiedOnly binding with the same name
	// (e.g. the excluded pseudo-table) can still match first.
	blockOriginalName bool
	// usingHidden lists column names hidden from unqualified lookup
	// because they appear in a JOIN USING clause. The left table's
	// copy of these columns is canonical. M0097-0003.
	usingHidden []string
	joined      *joinedRels // of the first relation of a FROM item
}

// OuterScopeCarrier is implemented by the planner's per-statement catalog
// wrapper (optimizer.stmtCatalog). Its slot holds the lexical-scope channel
// the planner sets before invoking Analyze on a subquery's inner SELECT; nil
// for top-level statements. It was a package-level variable, which sessions
// planning concurrently swapped under each other (P0-E8) — PostgreSQL keeps
// the equivalent per query, as ParseState.parentParseState.
type OuterScopeCarrier interface {
	AnalyzerOuterScopeSlot() *any
}

// outerScopeSlot finds cat's OuterScopeCarrier slot, peeling wrapper
// catalogs; nil when cat carries none (a top-level Analyze from DDL).
func outerScopeSlot(cat catalog.Catalog) *any {
	type unwrapper interface {
		Unwrap() catalog.Catalog
	}
	for i := 0; cat != nil && i < 16; i++ {
		if c, ok := cat.(OuterScopeCarrier); ok {
			return c.AnalyzerOuterScopeSlot()
		}
		u, ok := cat.(unwrapper)
		if !ok {
			return nil
		}
		cat = u.Unwrap()
	}
	return nil
}

// outerScopeOf is the lexical-scope parent cat's statement set for the next
// Analyze call, or nil.
func outerScopeOf(cat catalog.Catalog) *scope {
	if slot := outerScopeSlot(cat); slot != nil {
		if sc, ok := (*slot).(*scope); ok {
			return sc
		}
	}
	return nil
}

// OuterRelation describes one FROM-clause range variable in
// an outer scope. The planner constructs these from its
// resolveContext bindings before recursively planning a
// subquery.
type OuterRelation struct {
	Table *catalog.Table
	Alias string
}

// OuterScope is an opaque handle to a lexical-scope parent
// chain the planner threads into the analyzer for correlated
// subquery analysis. Constructed via NewOuterScope; consumed
// via SetOuterScope.
type OuterScope struct{ inner *scope }

// NewOuterScope builds an OuterScope from a flat list of
// FROM-clause relations and an enclosing scope (or nil for
// the outermost level). The cat is captured so the analyzer
// can recurse into nested subqueries from this level.
func NewOuterScope(cat catalog.Catalog, rels []OuterRelation, parent *OuterScope) *OuterScope {
	rs := make([]scopeRel, len(rels))
	for i, r := range rels {
		rs[i] = scopeRel{table: r.Table, alias: r.Alias}
	}
	s := &scope{rels: rs, cat: cat}
	if parent != nil {
		s.parent = parent.inner
	}
	return &OuterScope{inner: s}
}

// WithCTEs adds the CTEs that the planner has planned already.
func (o *OuterScope) WithCTEs(ctes map[string]*catalog.Table) *OuterScope {
	o.inner.ctes = ctes
	return o
}

// Enter is the scope of s, a query level below o (nil: the statement itself),
// and the relations in its FROM.
func (o *OuterScope) Enter(s *parser.SelectStmt, cat catalog.Catalog) (*OuterScope, []OuterRelation, error) {
	c := &scope{cat: cat}
	if o != nil {
		c.parent = o.inner
	}
	if err := analyzeWith(s.With, c, true); err != nil {
		return nil, nil, err
	}
	rels, err := buildSelectScopeIn(s, c)
	if err != nil {
		return nil, nil, err
	}
	c.rels = rels
	out, err := outerRelations(rels, nil)
	return &OuterScope{inner: c}, out, err
}

// SetOuterScope wires the lexical-scope parent for the next Analyze call
// over cat, on cat's per-statement OuterScopeCarrier slot. Returns a
// restorer; defer it to guarantee cleanup. A cat without a carrier has no
// statement scope to set it on, and the call is a no-op.
func SetOuterScope(cat catalog.Catalog, parent *OuterScope) func() {
	slot := outerScopeSlot(cat)
	if slot == nil {
		return func() {}
	}
	prev := *slot
	if parent != nil {
		*slot = parent.inner
	} else {
		*slot = nil
	}
	return func() { *slot = prev }
}

// Analyze validates one parsed statement semantically.
func Analyze(stmt parser.Stmt, cat catalog.Catalog) error {
	switch s := stmt.(type) {
	case *parser.SelectStmt:
		return analyzeSelect(s, cat)
	case *parser.InsertStmt:
		return analyzeInsert(s, cat)
	case *parser.UpdateStmt:
		return analyzeUpdate(s, cat)
	case *parser.DeleteStmt:
		return analyzeDelete(s, cat)
	default:
		// DDL statements (CreateTableStmt, CreateFunctionStmt,
		// DropFunctionStmt, etc.) flow straight through Plan to the
		// DDL executor. Stage A step 3 dropped the
		// CREATE/DROP FUNCTION rejection that step 1 added — the
		// catalog Routines() registry now backs the executor's
		// CREATE FUNCTION / DROP FUNCTION operators.
		_ = s
		return nil
	}
}

func analyzeSelect(s *parser.SelectStmt, cat catalog.Catalog) error {
	// stmtRoot is true only when this SELECT *is* the statement being
	// analyzed — i.e. no planner-supplied outer scope. It is the sole
	// gate on a data-modifying WITH (analyzeWith / M0125-0051), goopg's
	// analogue of upstream's `pstate->parentParseState == NULL` test in
	// analyzeCTE (postgres/src/backend/parser/parse_cte.c:333).
	outer := outerScopeOf(cat)
	return analyzeSelectStmt(s, cat, outer, outer == nil)
}

// lockingClauseName returns the SQL name of a locking strength (FOR UPDATE, etc.)
// for use in error messages. M0097-0042.
func lockingClauseName(s parser.LockStrength) string {
	switch s {
	case parser.LockStrengthForUpdate:
		return "FOR UPDATE"
	case parser.LockStrengthForNoKeyUpdate:
		return "FOR NO KEY UPDATE"
	case parser.LockStrengthForShare:
		return "FOR SHARE"
	case parser.LockStrengthForKeyShare:
		return "FOR KEY SHARE"
	default:
		return "FOR UPDATE"
	}
}

// analyzeSelectWithParent analyzes a SELECT with the supplied
// scope as lexical-scope parent. Used by SubqueryExpr /
// InExpr / ExistsExpr handlers when recursing into inner
// SELECTs so column refs can resolve against the outer scope.
func analyzeSelectWithParent(s *parser.SelectStmt, cat catalog.Catalog, parent *scope) error {
	// Every caller of this entry point is analyzing a NESTED query
	// (a derived table, a sublink, a CTE body, a set-op arm), so it is
	// never the statement root — a data-modifying WITH found from here
	// is the 0A000 case. M0125-0051.
	return analyzeSelectStmt(s, cat, parent, false)
}

// analyzeSelectStmt is analyzeSelectWithParent plus the statement-root
// flag, which only analyzeSelect (the top-level entry) can set. See
// M0125-0051 / docs/design/0125-0051-data-modifying-cte-top-level-only.md.
func analyzeSelectStmt(s *parser.SelectStmt, cat catalog.Catalog, parent *scope, stmtRoot bool) error {
	// A grouping node has no target list, FROM or WHERE of its own — it stands
	// for the parenthesised operand `( SetOpOperand )` and holds only what was
	// written after the ')'. Analyze the operand; the trailing sort/limit is
	// resolved by the planner's wrapSetOpSortLimit against the operand's output
	// columns, the same way a set-op chain's trailing ORDER BY is. Runs before
	// the SetOp branch so a grouping node that also heads a chain
	// (`(A) UNION B`) analyzes its operand rather than an empty SELECT when
	// that branch clears SetOp and recurses, which lands here exactly once.
	// M0125-0020.
	if s.SetOpOperand != nil && s.SetOp == nil {
		// A parenthesised statement is still the statement root:
		// `(WITH x AS (INSERT … RETURNING) SELECT * FROM x)` is accepted
		// by PG 18.3 (verified), because the grammar's select_with_parens
		// adds no parse-state level. Carry stmtRoot through. M0125-0051.
		return analyzeSelectStmt(s.SetOpOperand, cat, parent, stmtRoot)
	}
	// s.Distinct is now supported via the planner's Distinct node. M0097-0005.
	if s.SetOp != nil {
		// FOR UPDATE/NO KEY UPDATE is not allowed on any branch of a set-op.
		// Check the right branch (directly) and the outer left side. M0097-0042.
		if len(s.SetOp.Right.Locking) > 0 {
			lc := s.SetOp.Right.Locking[0]
			return &AnalyzeError{Pos: -1, Code: "0A000",
				Message: lockingClauseName(lc.Strength) + " is not allowed with UNION/INTERSECT/EXCEPT"}
		}
		if len(s.Locking) > 0 {
			lc := s.Locking[0]
			return &AnalyzeError{Pos: -1, Code: "0A000",
				Message: lockingClauseName(lc.Strength) + " is not allowed with UNION/INTERSECT/EXCEPT"}
		}
		// UNION / INTERSECT / EXCEPT (with optional ALL) are all
		// supported. Analyze the right side first (innermost first),
		// then the left side with SetOp temporarily cleared to avoid
		// infinite recursion. M0097-0024.
		//
		// If the outermost set-op statement carries a WITH clause (e.g.
		// `WITH cte AS (...) SELECT … UNION SELECT FROM cte`), the CTE
		// names must be visible to ALL branches. Build a scope with the
		// CTEs registered BEFORE recursing into the branches so that
		// both the right and left sides can reference them. M0097-0047.
		setOpParent := parent
		if s.With != nil {
			ctxForSetOp := &scope{parent: parent, cat: cat}
			// The WITH written before the whole chain belongs to THIS
			// statement, so a data-modifying CTE in it is legal exactly
			// when this statement is the root. A WITH written inside a
			// parenthesised ARM is a different query level and reaches
			// analyzeWith with stmtRoot=false below. M0125-0051.
			if err := analyzeWith(s.With, ctxForSetOp, stmtRoot); err != nil {
				return err
			}
			setOpParent = ctxForSetOp
		}
		if err := analyzeSelectWithParent(s.SetOp.Right, cat, setOpParent); err != nil {
			return err
		}
		saved := s.SetOp
		s.SetOp = nil
		savedWith := s.With
		s.With = nil // already processed above; don't re-register in the left-branch recursion
		// The ORDER BY reads the result, not the left arm (wrapSetOpSortLimit).
		savedOrder := s.OrderBy
		s.OrderBy = nil
		// The left arm loses root status when it is PARENTHESISED
		// (`(WITH … ) UNION B`): the recursion below descends into
		// s.SetOpOperand, which is its own query level — PG 18.3 rejects
		// a data-modifying WITH written there (verified). An unparenthesised
		// left arm is this same statement, so it keeps stmtRoot. M0125-0051.
		err := analyzeSelectStmt(s, cat, setOpParent, stmtRoot && s.SetOpOperand == nil)
		s.SetOp = saved
		s.With = savedWith
		s.OrderBy = savedOrder
		if err != nil {
			return err
		}
		return nil
	}

	ctx := &scope{parent: parent, cat: cat}
	// CTE definitions are visible to the SELECT body's FROM
	// clause and to subsequent CTEs in the same WITH list. Build
	// the CTE map first so resolveTable can find them when
	// buildSelectScope walks the From list. See
	// docs/design/0016-0001-with-parser-ast-and-name-resolution.md.
	if s.With != nil {
		if err := analyzeWith(s.With, ctx, stmtRoot); err != nil {
			return err
		}
	}
	if len(s.From) > 0 {
		rels, err := buildSelectScopeIn(s, ctx)
		if err != nil {
			return err
		}
		ctx.rels = rels
	} else if len(s.ValuesRows) > 0 && len(s.OrderBy) > 0 {
		// transformValuesClause: the ORDER BY reads the VALUES item.
		tbl, err := synthesizeSubqueryTable(cat, parser.RangeVar{Alias: "*VALUES*", Subquery: &parser.SelectStmt{ValuesRows: s.ValuesRows}}, ctx)
		if err != nil {
			return err
		}
		ctx.rels = []scopeRel{{table: tbl, alias: "*VALUES*"}}
	}

	if err := resolveNamedWindowRefs(s); err != nil {
		return err
	}
	if err := analyzeTargets(s.Targets, ctx); err != nil {
		return err
	}
	if s.Where != nil && exprHasWindowFunc(s.Where) {
		return analyzeError(s.Where.Pos(), "0A000", "window functions are not allowed in WHERE")
	}
	if err := analyzeWhere(s.Where, ctx); err != nil {
		return err
	}
	for _, g := range s.GroupBy {
		// GROUP BY (PG-extension) may reference target-list
		// aliases and positional indices the same way ORDER BY
		// does. TPC-H Q7 leans on this: `extract(year FROM
		// l_shipdate) AS l_year ... GROUP BY l_year`. Run the
		// substitution before type-checking so the alias doesn't
		// trip the undefined-column check.
		expr := parser.SelectListItem(g, s.Targets)
		if exprHasWindowFunc(expr) {
			return analyzeError(expr.Pos(), "0A000", "window functions are not allowed in GROUP BY")
		}
		if _, err := analyzeExpr(expr, ctx); err != nil {
			return err
		}
	}
	if s.Having != nil {
		if exprHasWindowFunc(s.Having) {
			return analyzeError(s.Having.Pos(), "0A000", "window functions are not allowed in HAVING")
		}
		typ, err := analyzeExpr(s.Having, ctx)
		if err != nil {
			return err
		}
		if !isBooleanLike(typ) {
			return analyzeError(s.Having.Pos(), "42804", "HAVING condition must be type boolean")
		}
	}
	for _, sb := range s.OrderBy {
		// SQL ORDER BY may reference target-list aliases or
		// positional indices. Substitute the underlying target
		// expression before type-checking so a bare alias like
		// `ORDER BY revenue DESC` (Q3) doesn't trip the
		// undefined-column check.
		expr := parser.SelectListItem(sb.Expr, s.Targets)
		if expr == sb.Expr && namesStarColumn(expr, s.Targets, ctx) {
			continue
		}
		if _, err := analyzeExpr(expr, ctx); err != nil {
			return err
		}
	}
	if s.Limit != nil {
		// SRFs are rejected before the integer-type check: PG's LIMIT/OFFSET
		// transform (transformLimitClause, parse_clause.c) runs
		// check_srf_call_placement ahead of coerce_to_specific_type, so a
		// set-returning LIMIT expression gets the SRF-placement error even
		// when its result type would otherwise be a valid integer (e.g.
		// generate_series(1,3), which is int8-typed). M0134-0180.
		if exprHasSRF(s.Limit, ctx.cat) {
			return analyzeError(s.Limit.Pos(), "0A000", "set-returning functions are not allowed in LIMIT")
		}
		typ, err := analyzeExpr(s.Limit, ctx)
		if err != nil {
			return err
		}
		if !isIntegerLike(typ) && (typ.IsArray || !isNumericTypeName(typ.Name)) {
			return analyzeError(s.Limit.Pos(), "42804", "argument of LIMIT must be type bigint, not type "+operandTypeDisplayName(s.Limit, typ))
		}
	}
	if s.Offset != nil {
		if exprHasSRF(s.Offset, ctx.cat) {
			return analyzeError(s.Offset.Pos(), "0A000", "set-returning functions are not allowed in OFFSET")
		}
		typ, err := analyzeExpr(s.Offset, ctx)
		if err != nil {
			return err
		}
		if !isIntegerLike(typ) && (typ.IsArray || !isNumericTypeName(typ.Name)) {
			return analyzeError(s.Offset.Pos(), "42804", "argument of OFFSET must be type bigint, not type "+operandTypeDisplayName(s.Offset, typ))
		}
	}
	if len(s.Locking) > 0 {
		if len(s.ValuesRows) > 0 {
			return &AnalyzeError{Pos: -1, Code: "0A000", Message: lockingClauseName(s.Locking[0].Strength) + " cannot be applied to VALUES"}
		}
		if err := analyzeLockingClauses(s, ctx); err != nil {
			return err
		}
	}
	return nil
}

// namesStarColumn reports whether e is the bare name of a column of a `*`.
func namesStarColumn(e parser.Expr, targets []parser.ResTarget, ctx *scope) bool {
	c, ok := e.(*parser.ColumnRef)
	if !ok || c.Table != "" || c.Schema != "" {
		return false
	}
	for _, t := range targets {
		if star, ok := t.Expr.(*parser.StarExpr); ok {
			for _, col := range expandInnerStarColumns(star, ctx) {
				if col.Name == c.Column {
					return true
				}
			}
		}
	}
	return false
}

// analyzeLockingClauses is transformLockingClause (analyze.c).
func analyzeLockingClauses(s *parser.SelectStmt, ctx *scope) error {
	for _, lc := range s.Locking {
		// SKIP LOCKED and WITH TIES cannot be combined. M0097-0042.
		if s.WithTies && lc.WaitPolicy == parser.LockWaitSkipLocked {
			return &AnalyzeError{Pos: -1, Code: "0A000", Message: "SKIP LOCKED and WITH TIES options cannot be used together"}
		}
	}
	for _, lc := range s.Locking {
		clause := lockingClauseName(lc.Strength)
		if err := CheckSelectLocking(s, lc.Strength, ctx.cat); err != nil {
			return err
		}
		from := lockableItems(s, nil)
		if len(lc.Targets) == 0 {
			for _, rv := range from {
				if rv.Subquery != nil {
					if err := checkLockedSubquery(rv.Subquery, lc.Strength, ctx.cat); err != nil {
						return err
					}
				}
			}
			continue
		}
		for i, name := range lc.Targets {
			pos, qualified := lc.Target(i)
			if qualified {
				return analyzeError(pos, "42601", clause+" must specify unqualified relation names")
			}
			at := slices.IndexFunc(from, func(rv parser.RangeVar) bool { return lockTargetName(rv) == name })
			if at < 0 {
				return analyzeError(pos, "42P01", fmt.Sprintf("relation %q in %s clause not found in FROM clause", name, clause))
			}
			switch rv := from[at]; {
			case rv.Subquery != nil && rv.AliasedJoin():
				return analyzeError(pos, "0A000", clause+" cannot be applied to a join")
			case rv.Subquery != nil:
				if err := checkLockedSubquery(rv.Subquery, lc.Strength, ctx.cat); err != nil {
					return err
				}
			case rv.TableFunc != nil:
				return analyzeError(pos, "0A000", clause+" cannot be applied to a function")
			}
		}
	}
	return nil
}

// CheckSelectLocking is the function of analyze.c. Its errors have no position.
func CheckSelectLocking(s *parser.SelectStmt, strength parser.LockStrength, cat catalog.Catalog) error {
	clause := lockingClauseName(strength)
	not := func(what string) error {
		return &AnalyzeError{Pos: -1, Code: "0A000", Message: clause + " is not allowed with " + what}
	}
	has := func(f func(parser.Expr) bool) bool {
		return slices.ContainsFunc(s.Targets, func(t parser.ResTarget) bool { return f(t.Expr) })
	}
	switch {
	case s.SetOp != nil:
		return not("UNION/INTERSECT/EXCEPT")
	case s.Distinct || len(s.DistinctOn) > 0:
		return not("DISTINCT clause")
	case len(s.GroupBy) > 0 || s.GroupingSets != nil:
		return not("GROUP BY clause")
	case s.Having != nil:
		return not("HAVING clause")
	case has(targetHasBareAggregate):
		return not("aggregate functions")
	case has(exprHasWindowFunc) || slices.ContainsFunc(s.OrderBy, func(o parser.SortBy) bool { return exprHasWindowFunc(o.Expr) }):
		return not("window functions")
	case has(func(e parser.Expr) bool { return exprHasSRF(e, cat) }):
		return not("set-returning functions in the target list")
	}
	return nil
}

// checkLockedSubquery applies the locking clause to a subquery and those in it.
func checkLockedSubquery(s *parser.SelectStmt, strength parser.LockStrength, cat catalog.Catalog) error {
	if s.SetOpOperand != nil && s.SetOp == nil {
		return checkLockedSubquery(s.SetOpOperand, strength, cat)
	}
	if err := CheckSelectLocking(s, strength, cat); err != nil {
		return err
	}
	for _, rv := range lockableItems(s, nil) {
		if rv.Subquery != nil {
			if err := checkLockedSubquery(rv.Subquery, strength, cat); err != nil {
				return err
			}
		}
	}
	return nil
}

// lockableItems adds the FROM items of s to list, with those of a join in
// parentheses in its place.
func lockableItems(s *parser.SelectStmt, list []parser.RangeVar) []parser.RangeVar {
	for _, rv := range s.From {
		if rv.GroupedJoinUnaliased {
			list = lockableItems(rv.Subquery, list)
		} else {
			list = append(list, rv)
		}
	}
	return list
}

// lockTargetName is the name that FOR UPDATE OF finds rv by, or "".
func lockTargetName(rv parser.RangeVar) string {
	switch {
	case rv.Alias != "" && !(rv.Subquery != nil && strings.HasPrefix(rv.Alias, "__sq_")):
		return rv.Alias
	case rv.Subquery != nil:
		return ""
	}
	return rv.Name
}

// targetHasBareAggregate reports whether expr contains a call to a
// standard PostgreSQL aggregate function that is not itself a window
// function (OVER-less). Used by analyzeLockingClauses to reject
// `SELECT count(*) FROM t FOR UPDATE`-style queries the way upstream's
// CheckSelectLocking does via qry->hasAggs — mirrors
// parser.exprContainsAggregateCall / planner.isAggregateFunc; kept
// local since the analyzer does not otherwise know "aggregate" as a
// category. M0021-0002.
func targetHasBareAggregate(e parser.Expr) bool {
	switch x := e.(type) {
	case *parser.FuncCall:
		if x.Over == nil && isAnalyzerAggregateName(x.Name.Name) {
			return true
		}
		for _, a := range x.Args {
			if targetHasBareAggregate(a) {
				return true
			}
		}
	case *parser.BinaryOp:
		return targetHasBareAggregate(x.Left) || targetHasBareAggregate(x.Right)
	case *parser.UnaryOp:
		return targetHasBareAggregate(x.Operand)
	case *parser.CastExpr:
		return targetHasBareAggregate(x.Operand)
	case *parser.IsNullExpr:
		return targetHasBareAggregate(x.Operand)
	case *parser.IsBoolExpr:
		return targetHasBareAggregate(x.Operand)
	case *parser.IndirectionStar:
		return targetHasBareAggregate(x.Source)
	case *parser.FieldSelect:
		return targetHasBareAggregate(x.Arg)
	}
	return false
}

// isAnalyzerAggregateName mirrors parser.isParserAggregateName /
// planner.isAggregateFunc's standard-aggregate name set.
func isAnalyzerAggregateName(name string) bool {
	switch strings.ToLower(name) {
	case "count", "sum", "avg", "min", "max",
		"var_pop", "var_samp", "variance", "stddev_pop", "stddev_samp", "stddev",
		"corr", "covar_pop", "covar_samp",
		"regr_count", "regr_sxx", "regr_syy", "regr_sxy",
		"regr_avgx", "regr_avgy", "regr_r2", "regr_slope", "regr_intercept",
		"bool_and", "bool_or", "every",
		"bit_and", "bit_or", "bit_xor",
		"string_agg", "array_agg", "json_agg", "jsonb_agg",
		"json_object_agg", "jsonb_object_agg",
		"xmlagg", "any_value",
		"percentile_cont", "percentile_disc", "mode",
		"rank", "dense_rank", "cume_dist", "percent_rank":
		return true
	}
	return false
}

func analyzeInsert(s *parser.InsertStmt, cat catalog.Catalog) error {
	// Build CTE scope so the INSERT's SELECT body (including subqueries)
	// can reference modifying CTEs by name. M0100-0010.
	var cteCtx *scope
	if s.With != nil {
		cteCtx = &scope{cat: cat}
		// A WITH on the INSERT being analyzed is a root WITH exactly when
		// no planner-supplied outer scope is in force. M0125-0051.
		if err := analyzeWith(s.With, cteCtx, outerScopeOf(cat) == nil); err != nil {
			return err
		}
	}
	tbl, err := lookupTable(cat, s.Target)
	if err != nil {
		return err
	}
	// INSERT … SELECT: analyze the SELECT sub-statement and skip VALUES checks.
	// Pass cteCtx as parent so the SELECT sees modifying CTE names.
	if s.Select != nil {
		return analyzeSelectWithParent(s.Select, cat, cteCtx)
	}
	if len(s.Rows) == 0 {
		return analyzeError(s.Pos(), "42601", "INSERT requires at least one row")
	}
	// transformInsertStmt (analyze.c): a single VALUES row is transformed as
	// a target list, so a set-returning function in it expands to rows as
	// in a SELECT list (ProjectSet) — `INSERT INTO t VALUES
	// (generate_series(1, 3))` inserts three. goopg plans that row as
	// INSERT … SELECT <row>. A multi-row VALUES list is a VALUES RTE, where
	// set-returning functions are not allowed. A row with DEFAULT stays a
	// VALUES row (SetToDefault has no SELECT-list form here). M0149-0023c.
	if len(s.Rows) == 1 {
		row := s.Rows[0]
		hasSRF, hasDefault := false, false
		for _, e := range row {
			if _, ok := e.(*parser.DefaultMarker); ok {
				hasDefault = true
			} else if exprHasSRF(e, cat) {
				hasSRF = true
			}
		}
		if hasSRF && !hasDefault {
			sel := parser.NewSelectStmt(s.Pos())
			for _, e := range row {
				sel.Targets = append(sel.Targets, parser.NewResTarget(e.Pos(), "", e))
			}
			s.Select, s.Rows = sel, nil
			return analyzeSelectWithParent(s.Select, cat, cteCtx)
		}
	} else {
		for _, row := range s.Rows {
			if len(row) != len(s.Rows[0]) && len(row) > 0 {
				return analyzeError(row[0].Pos(), "42601", "VALUES lists must all be the same length")
			}
			for _, e := range row {
				if exprHasSRF(e, cat) {
					return analyzeError(e.Pos(), "0A000", "set-returning functions are not allowed in VALUES")
				}
			}
		}
	}

	targetCols, err := resolveInsertTargetColumns(tbl, cat, s)
	if err != nil {
		return err
	}
	if n := len(s.Rows[0]); len(s.Columns) == 0 && n < len(targetCols) {
		targetCols = targetCols[:n]
	}
	for _, row := range s.Rows {
		if len(row) != len(targetCols) {
			return analyzeError(s.Pos(), "42601", fmt.Sprintf("INSERT row has %d values, target expects %d", len(row), len(targetCols)))
		}
		for i, e := range row {
			typ, err := analyzeExpr(e, nil)
			if err != nil {
				return err
			}
			if err := castAssignmentError(e, targetCols[i].Name, targetCols[i].Type); err != nil {
				return err
			}
			if !isAssignable(typ, targetCols[i].Type) {
				return analyzeError(e.Pos(), "42804", fmt.Sprintf("column %q has type %q but expression has type %q", targetCols[i].Name, targetCols[i].Type.Name, typ.Name))
			}
		}
	}
	if s.OnConflict != nil {
		if err := analyzeOnConflict(s.OnConflict, tbl, cat, s.Target.Alias); err != nil {
			return err
		}
	}
	return nil
}

// analyzeOnConflict validates an `ON CONFLICT …` clause against the
// INSERT target's catalog metadata (M0017-0001 step 2). The shapes
// the parser accepts but Stage A doesn't yet support — `ON
// CONstrengthAINT name` and `ON CONFLICT DO UPDATE` without a target —
// are rejected here with deterministic SQLSTATE codes so callers
// see the same diagnostic regardless of when feature gating moves
// (Stage B, planner step, etc.).
//
// For `DO UPDATE SET …`, expressions on the RHS of each assignment
// (and the optional `WHERE` predicate) are analyzed against a scope
// that includes both the target table (resolvable bare or by its
// table name / alias) and the `excluded` pseudo-table — the
// inserted-row "view" upstream exposes via the EXCLUDED keyword.
// The pseudo-table is registered as `qualifiedOnly` so bare column
// references continue to resolve unambiguously to the target side.
func analyzeOnConflict(oc *parser.OnConflictClause, tbl *catalog.Table, cat catalog.Catalog, targetAlias string) error {
	// `ON CONFLICT DO UPDATE …` requires a conflict target. Mirrors
	// upstream's "ON CONFLICT DO UPDATE requires inference
	// specification or constraint name" diagnostic (42601 there).
	if oc.Action == parser.OnConflictUpdate && oc.Target == nil {
		return analyzeErrorWithHint(oc.Pos(), "42601",
			"ON CONFLICT DO UPDATE requires inference specification or constraint name",
			"For example, ON CONFLICT (column_name).")
	}

	// Validate the conflict target shape:
	//   - column-list form: each named column must exist on the
	//     target table; the planner picks the unique-arbiter index
	//     in M0017-0002.
	//   - constraint-name form (M0017 Stage B): the named constraint
	//     must exist, must be a unique index, and must belong to
	//     the target table. Mirrors upstream's
	//     "constraint X for table Y does not exist" / "is not a
	//     unique constraint" diagnostics.
	if oc.Target != nil {
		switch {
		case oc.Target.Constraint != "":
			idx, ok := cat.LookupIndex(parser.ObjectName{Name: oc.Target.Constraint})
			if !ok {
				return analyzeError(oc.Target.Pos(), "42704",
					fmt.Sprintf("constraint %q for table %q does not exist", oc.Target.Constraint, tbl.Name))
			}
			if idx.Table != tbl {
				return analyzeError(oc.Target.Pos(), "42704",
					fmt.Sprintf("constraint %q does not belong to table %q", oc.Target.Constraint, tbl.Name))
			}
			if !idx.Unique && !idx.IsExclusion {
				return analyzeError(oc.Target.Pos(), "42P10",
					fmt.Sprintf("constraint %q is not a unique constraint", oc.Target.Constraint))
			}
			// M0134-0005af: an exclusion constraint IS a legal ON CONFLICT
			// arbiter (PG oracle execIndexing.c:592-596,
			// ExecCheckIndexConstraints: `!ii_Unique && !ii_ExclusionOps` is
			// the only skip condition), but neither kind may be deferrable —
			// keyed on indimmediate (execIndexing.c:604-610), which is false
			// for ANY DEFERRABLE constraint, not just INITIALLY DEFERRED ones
			// (index.c:1049, 2080-2082). M0134-0161 corrected this: the old
			// InitiallyDeferred key let a plain `DEFERRABLE` constraint
			// through as an arbiter, which PG 18.3 rejects (oracle-verified).
			if !idx.IsImmediate() {
				// Pos: 0 — PG raises this at execution time
				// (ExecCheckIndexConstraints, execIndexing.c) with no
				// errposition, so the transcript has no "LINE N:" annotation.
				return analyzeError(0, "55000",
					"ON CONFLICT does not support deferrable unique constraints/exclusion constraints as arbiters")
			}
		default:
			if len(oc.Target.Columns) == 0 {
				return analyzeError(oc.Target.Pos(), "42601",
					"ON CONFLICT target requires at least one column")
			}
			for _, col := range oc.Target.Columns {
				if col == "" {
					// Expression column (e.g. lower(key)) — existence
					// check deferred to the planner's arbiter-index
					// resolution.
					continue
				}
				if _, ok := lookupColumn(tbl, col); !ok {
					// PG uses the bare "column X does not exist" form
					// for conflict-inference columns (no "of relation").
					ae := analyzeError(oc.Target.Pos(), "42703",
						fmt.Sprintf("column %q does not exist", col))
					// Add a "did you mean" hint suggesting similar column names from
					// both the target table and the excluded pseudo-table (like PG).
					if h := suggestConflictColumnHint(tbl.Columns, tbl.Name, col); h != "" {
						ae.Hint = h
					}
					return ae
				}
			}
		}
	}

	if oc.Action != parser.OnConflictUpdate {
		return nil
	}

	// Build the DO UPDATE scope:
	//   - target table — primary, bare refs resolve here. Carries
	//     the user-provided alias (if any) so `t.col` works for
	//     `INSERT INTO foo AS t … DO UPDATE SET … = t.col`.
	//   - excluded — pseudo-table with the same column shape;
	//     qualifiedOnly so bare refs don't become ambiguous.
	primaryAlias := targetAlias
	if primaryAlias == "" {
		primaryAlias = tbl.Name
	}
	primaryRel := scopeRel{table: tbl, alias: primaryAlias}
	if targetAlias != "" {
		// When the target has an alias the original table name must
		// not qualify the primary rel — only the alias is valid.
		// Deferred (not immediate) so a qualifiedOnly binding with
		// the same name (the excluded pseudo-table) can still match.
		primaryRel.blockOriginalName = true
	}
	ctx := &scope{
		cat: cat,
		rels: []scopeRel{
			primaryRel,
			{table: tbl, alias: "excluded", qualifiedOnly: true},
		},
	}
	for _, assign := range oc.UpdateSet {
		if len(assign.Columns) > 0 {
			// Multi-column tuple form: validate each target column name.
			// RHS expression analysis is deferred to the planner because
			// the RHS may reference CTEs from an outer WITH clause that
			// are not visible in this analyzer scope (they live in the
			// planner's global planCTEs map). The planner validates the
			// RHS via planSelectWithParent / resolveExpr.
			for _, colName := range assign.Columns {
				if _, ok := lookupColumn(tbl, colName); !ok {
					return analyzeError(assign.Pos(), "42703",
						fmt.Sprintf("column %q of relation %q does not exist", colName, tbl.Name))
				}
			}
			continue
		}
		col, ok := lookupColumn(tbl, assign.Column)
		if !ok {
			return analyzeError(assign.Pos(), "42703",
				fmt.Sprintf("column %q of relation %q does not exist", assign.Column, tbl.Name))
		}
		typ, err := analyzeExpr(assign.Expr, ctx)
		if err != nil {
			return err
		}
		if err := castAssignmentError(assign.Expr, col.Name, col.Type); err != nil {
			return err
		}
		if !isAssignable(typ, col.Type) {
			return analyzeError(assign.Expr.Pos(), "42804",
				fmt.Sprintf("column %q has type %q but expression has type %q", col.Name, col.Type.Name, typ.Name))
		}
	}
	if oc.UpdateWhere != nil {
		if err := analyzeWhere(oc.UpdateWhere, ctx); err != nil {
			return err
		}
	}
	return nil
}

func analyzeUpdate(s *parser.UpdateStmt, cat catalog.Catalog) error {
	tbl, err := lookupTable(cat, s.Target)
	if err != nil {
		return err
	}
	ctx := &scope{rels: []scopeRel{{table: tbl, alias: s.Target.Alias}}, cat: cat}
	// Register CTEs first so FROM-clause tables can reference them. M0100-0010.
	if s.With != nil {
		if err := analyzeWith(s.With, ctx, outerScopeOf(cat) == nil); err != nil {
			return err
		}
	}
	// Add FROM-clause tables to scope so WHERE / SET expressions can reference
	// their columns (e.g. `UPDATE t SET i = b.j FROM other b WHERE ...`). M0097-0065.
	// Use resolveTable (CTE-aware) so modifying CTEs in WITH are found.
	for _, rv := range s.From {
		if grouped, err := groupedJoinRels(rv, ctx); err != nil {
			return err
		} else if grouped != nil {
			ctx.rels = append(ctx.rels, grouped...)
			continue
		}
		fromTbl, err := resolveTable(ctx, rv)
		if err != nil {
			return err
		}
		alias := rv.Alias
		if alias == "" {
			alias = rv.Name
		}
		ctx.rels = append(ctx.rels, scopeRel{table: fromTbl, alias: alias})
	}
	if err := checkCurrentOf(s.CurrentOf, tbl); err != nil {
		return err
	}
	if err := analyzeWhere(s.Where, ctx); err != nil {
		return err
	}
	for _, assign := range s.Set {
		if len(assign.Columns) > 0 {
			// Multi-column tuple form: (c1, c2, …) = (e1, e2, …).
			// Validate each target column and analyse the RHS expression.
			for _, colName := range assign.Columns {
				if _, ok := lookupColumn(tbl, colName); !ok {
					return analyzeError(assign.Pos(), "42703", fmt.Sprintf("column %q of relation %q does not exist", colName, tbl.Name))
				}
			}
			if _, err := analyzeExpr(assign.Expr, ctx); err != nil {
				return err
			}
			continue
		}
		col, ok := lookupColumn(tbl, assign.Column)
		if !ok {
			return analyzeError(assign.Pos(), "42703", fmt.Sprintf("column %q of relation %q does not exist", assign.Column, tbl.Name))
		}
		typ, err := analyzeExpr(assign.Expr, ctx)
		if err != nil {
			return err
		}
		if err := castAssignmentError(assign.Expr, col.Name, col.Type); err != nil {
			return err
		}
		if !isAssignable(typ, col.Type) {
			return analyzeError(assign.Expr.Pos(), "42804", fmt.Sprintf("column %q has type %q but expression has type %q", col.Name, col.Type.Name, typ.Name))
		}
	}
	return nil
}

func analyzeDelete(s *parser.DeleteStmt, cat catalog.Catalog) error {
	tbl, err := lookupTable(cat, s.Target)
	if err != nil {
		return err
	}
	ctx := &scope{rels: []scopeRel{{table: tbl, alias: s.Target.Alias}}, cat: cat}
	// Register CTEs first so USING-clause tables can reference them. M0100-0010.
	if s.With != nil {
		if err := analyzeWith(s.With, ctx, outerScopeOf(cat) == nil); err != nil {
			return err
		}
	}
	// Add USING-clause tables to scope so WHERE / RETURNING expressions
	// can reference their columns. Mirrors analyzeUpdate's FROM handling.
	// M0097-0076. Use resolveTable (CTE-aware) so modifying CTEs in WITH are found.
	for _, rv := range s.Using {
		if grouped, err := groupedJoinRels(rv, ctx); err != nil {
			return err
		} else if grouped != nil {
			ctx.rels = append(ctx.rels, grouped...)
			continue
		}
		useTbl, err := resolveTable(ctx, rv)
		if err != nil {
			return err
		}
		alias := rv.Alias
		if alias == "" {
			alias = rv.Name
		}
		ctx.rels = append(ctx.rels, scopeRel{table: useTbl, alias: alias})
	}
	if err := checkCurrentOf(s.CurrentOf, tbl); err != nil {
		return err
	}
	if err := analyzeWhere(s.Where, ctx); err != nil {
		return err
	}
	for _, name := range []string{"old", "new"} {
		if !slices.ContainsFunc(ctx.rels, func(r scopeRel) bool { return r.alias == name || r.alias == "" && r.table.Name == name }) {
			ctx.rels = append(ctx.rels, scopeRel{table: tbl, alias: name, qualifiedOnly: true, rowVersion: true})
		}
	}
	return analyzeTargets(s.Returning, ctx)
}

// checkCurrentOf is rewriteTargetView's rule for WHERE CURRENT OF.
func checkCurrentOf(cursor string, tbl *catalog.Table) error {
	if cursor != "" && tbl.View != nil && !tbl.IsMatView {
		return analyzeError(0, "0A000", "WHERE CURRENT OF on a view is not implemented")
	}
	return nil
}

func analyzeWhere(where parser.Expr, ctx *scope) error {
	if where == nil {
		return nil
	}
	typ, err := analyzeExpr(where, ctx)
	if err != nil {
		return err
	}
	if !isBooleanLike(typ) {
		return analyzeError(where.Pos(), "42804", "WHERE condition must be type boolean")
	}
	return nil
}

func analyzeTargets(targets []parser.ResTarget, ctx *scope) error {
	for _, t := range targets {
		if star, ok := t.Expr.(*parser.StarExpr); ok {
			if err := analyzeStar(star, ctx); err != nil {
				return err
			}
			continue
		}
		if _, err := analyzeExpr(t.Expr, ctx); err != nil {
			return err
		}
	}
	return nil
}

// resolveNamedWindowRefs resolves every window reference in s — both a
// bare `OVER window_name` and a combining `OVER (window_name ...)` /
// `WINDOW w2 AS (w1 ...)` form — against s.WindowClause (M0020 named-window
// slice plus M0122-0004's combining-forms follow-up), merging the
// referenced definition into the referencing WindowDef in place via
// mergeWindowDef. s.WindowClause is processed in order so a later entry may
// reference an earlier one (chained named windows); each entry's Def is
// mutated to hold its final, fully-merged PartitionBy/OrderBy/Frame before
// being registered, so a third-level reference sees the resolved values,
// not the raw parsed ones. Downstream consumers (planner, executor) read
// FuncCall.Over.PartitionBy/OrderBy/Frame directly and need no awareness of
// RefName — this is the only place any reference is resolved. Raises 42704
// ("window %q does not exist") for a name with no matching (already
// registered) WINDOW clause item, and 42P20 for a duplicate name or an
// invalid override (see mergeWindowDef).
func resolveNamedWindowRefs(s *parser.SelectStmt) error {
	defs := make(map[string]*parser.WindowDef, len(s.WindowClause))
	for _, nw := range s.WindowClause {
		lname := strings.ToLower(nw.Name)
		if _, dup := defs[lname]; dup {
			return analyzeError(nw.Def.Pos(), "42P20", fmt.Sprintf("window %q is already defined", nw.Name))
		}
		if nw.Def.RefName != "" {
			// A WINDOW-clause entry may only reference an EARLIER entry in
			// the same clause (mirrors parse_clause.c's transformWindowDefinitions,
			// which looks up refname in the windows already processed) — a
			// forward or self reference reports the same "does not exist"
			// a genuinely undefined name would.
			refwc, ok := defs[strings.ToLower(nw.Def.RefName)]
			if !ok {
				return analyzeError(nw.Def.Pos(), "42704", fmt.Sprintf("window %q does not exist", nw.Def.RefName))
			}
			if err := mergeWindowDef(nw.Def, refwc, true); err != nil {
				return err
			}
		}
		defs[lname] = nw.Def
	}
	for _, rt := range s.Targets {
		if err := resolveWindowRefsInExpr(rt.Expr, defs); err != nil {
			return err
		}
	}
	for _, g := range s.GroupBy {
		if err := resolveWindowRefsInExpr(g, defs); err != nil {
			return err
		}
	}
	if s.Having != nil {
		if err := resolveWindowRefsInExpr(s.Having, defs); err != nil {
			return err
		}
	}
	for _, sb := range s.OrderBy {
		if err := resolveWindowRefsInExpr(sb.Expr, defs); err != nil {
			return err
		}
	}
	return nil
}

// mergeWindowDef applies windef's reference to refwc (SQL:2008 7.11 <window
// clause> syntax rule 10 / general rule 1, parse_clause.c's
// transformWindowDefinitions): windef inherits refwc's PARTITION BY outright
// — declaring its own is a hard error — may add its own ORDER BY only if
// refwc has none, and always keeps its own frame clause (never inherited),
// but refwc having any non-default frame clause is itself an error even
// though windef isn't asking to inherit it (SQL:2008's asymmetric windowing
// rule: "OVER foo" must throw if foo has a frame clause). isNamedWindow
// distinguishes a `WINDOW name AS (...)` entry from an inline `OVER (...)`
// clause, matching upstream's differing wording/hint for the latter's bare
// `OVER (foo)` shape.
func mergeWindowDef(windef *parser.WindowDef, refwc *parser.WindowDef, isNamedWindow bool) error {
	ownOrderBy := len(windef.OrderBy) > 0
	ownFrame := windef.Frame != nil
	if len(windef.PartitionBy) > 0 {
		return analyzeError(windef.Pos(), "42P20",
			fmt.Sprintf("cannot override PARTITION BY clause of window %q", windef.RefName))
	}
	windef.PartitionBy = refwc.PartitionBy
	if ownOrderBy {
		if len(refwc.OrderBy) > 0 {
			return analyzeError(windef.Pos(), "42P20",
				fmt.Sprintf("cannot override ORDER BY clause of window %q", windef.RefName))
		}
	} else {
		windef.OrderBy = refwc.OrderBy
	}
	if refwc.Frame != nil {
		msg := fmt.Sprintf("cannot copy window %q because it has a frame clause", windef.RefName)
		if isNamedWindow || ownOrderBy || ownFrame {
			return analyzeError(windef.Pos(), "42P20", msg)
		}
		return analyzeErrorWithHint(windef.Pos(), "42P20", msg, "Omit the parentheses in this OVER clause.")
	}
	return nil
}

// resolveWindowRefsInExpr mirrors exprHasWindowFunc's traversal shape
// (pattern_sibling_paths_must_agree) but resolves a bare `OVER name`
// reference against defs instead of merely detecting a window func's
// presence.
func resolveWindowRefsInExpr(e parser.Expr, defs map[string]*parser.WindowDef) error {
	switch x := e.(type) {
	case *parser.BinaryOp:
		if err := resolveWindowRefsInExpr(x.Left, defs); err != nil {
			return err
		}
		return resolveWindowRefsInExpr(x.Right, defs)
	case *parser.UnaryOp:
		return resolveWindowRefsInExpr(x.Operand, defs)
	case *parser.CastExpr:
		return resolveWindowRefsInExpr(x.Operand, defs)
	case *parser.ExtractExpr:
		return resolveWindowRefsInExpr(x.Source, defs)
	case *parser.CaseExpr:
		if x.Operand != nil {
			if err := resolveWindowRefsInExpr(x.Operand, defs); err != nil {
				return err
			}
		}
		for _, w := range x.Whens {
			if err := resolveWindowRefsInExpr(w.When, defs); err != nil {
				return err
			}
			if err := resolveWindowRefsInExpr(w.Then, defs); err != nil {
				return err
			}
		}
		if x.Else != nil {
			return resolveWindowRefsInExpr(x.Else, defs)
		}
		return nil
	case *parser.IsNullExpr:
		return resolveWindowRefsInExpr(x.Operand, defs)
	case *parser.IsBoolExpr:
		return resolveWindowRefsInExpr(x.Operand, defs)
	case *parser.CollateExpr:
		return resolveWindowRefsInExpr(x.Operand, defs)
	case *parser.FieldSelect:
		return resolveWindowRefsInExpr(x.Arg, defs)
	case *parser.IsDistinctFromExpr:
		if err := resolveWindowRefsInExpr(x.Left, defs); err != nil {
			return err
		}
		return resolveWindowRefsInExpr(x.Right, defs)
	case *parser.InExpr:
		if err := resolveWindowRefsInExpr(x.Operand, defs); err != nil {
			return err
		}
		for _, v := range x.List {
			if err := resolveWindowRefsInExpr(v, defs); err != nil {
				return err
			}
		}
		return nil
	case *parser.FuncCall:
		if x.Over != nil && x.Over.RefName != "" {
			def, ok := defs[strings.ToLower(x.Over.RefName)]
			if !ok {
				return analyzeError(x.Over.Pos(), "42704", fmt.Sprintf("window %q does not exist", x.Over.RefName))
			}
			if x.Over.IsBareRef {
				// Bare `OVER name` (no parens) is a transparent alias —
				// parser guarantees no own PartitionBy/OrderBy/Frame, so
				// this reuses def's fully-merged fields wholesale with none
				// of mergeWindowDef's override validation (matches
				// parse_agg.c's transformWindowFuncCall bare-name lookup,
				// which never calls transformWindowDefinitions for this
				// case at all).
				x.Over.PartitionBy = def.PartitionBy
				x.Over.OrderBy = def.OrderBy
				x.Over.Frame = def.Frame
			} else if err := mergeWindowDef(x.Over, def, false); err != nil {
				return err
			}
		}
		for _, a := range x.Args {
			if err := resolveWindowRefsInExpr(a, defs); err != nil {
				return err
			}
		}
		return nil
	default:
		return nil
	}
}

func exprHasWindowFunc(e parser.Expr) bool {
	switch x := e.(type) {
	case *parser.BinaryOp:
		return exprHasWindowFunc(x.Left) || exprHasWindowFunc(x.Right)
	case *parser.UnaryOp:
		return exprHasWindowFunc(x.Operand)
	case *parser.CastExpr:
		return exprHasWindowFunc(x.Operand)
	case *parser.ExtractExpr:
		return exprHasWindowFunc(x.Source)
	case *parser.CaseExpr:
		if x.Operand != nil && exprHasWindowFunc(x.Operand) {
			return true
		}
		for _, w := range x.Whens {
			if exprHasWindowFunc(w.When) || exprHasWindowFunc(w.Then) {
				return true
			}
		}
		if x.Else != nil && exprHasWindowFunc(x.Else) {
			return true
		}
		return false
	case *parser.IsNullExpr:
		return exprHasWindowFunc(x.Operand)
	case *parser.IsBoolExpr:
		return exprHasWindowFunc(x.Operand)
	case *parser.CollateExpr:
		return exprHasWindowFunc(x.Operand)
	case *parser.FieldSelect:
		return exprHasWindowFunc(x.Arg)
	case *parser.IsDistinctFromExpr:
		return exprHasWindowFunc(x.Left) || exprHasWindowFunc(x.Right)
	case *parser.InExpr:
		if exprHasWindowFunc(x.Operand) {
			return true
		}
		for _, v := range x.List {
			if exprHasWindowFunc(v) {
				return true
			}
		}
		return false
	case *parser.FuncCall:
		if x.Over != nil {
			return true
		}
		for _, a := range x.Args {
			if exprHasWindowFunc(a) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

// builtinSRFNames lists the set-returning functions goopg recognizes without
// a catalog lookup. Mirrors internal/executor/operators_ddl_partition.go's
// isBuiltinSRF (a sibling list, not importable here — executor imports
// analyzer, not the reverse — Hard-won Rule #2: keep the two in sync by hand).
var builtinSRFNames = map[string]bool{
	"generate_series": true, "generate_subscripts": true, "unnest": true,
	"json_each": true, "json_each_text": true, "json_array_elements": true,
	"jsonb_each": true, "jsonb_each_text": true, "jsonb_array_elements": true,
	"string_to_table": true, "regexp_split_to_table": true,
	"regexp_matches": true,
}

// exprHasSRF reports whether e contains a set-returning function call
// anywhere in its tree — either one of the builtin SRFs goopg special-cases
// in the SELECT-list ProjectSet path, or a catalog-registered routine with
// ReturnsSet=true. Mirrors exprHasWindowFunc's shape/node coverage. Used to
// port PG's "set-returning functions are not allowed in %s" family
// (postgres/src/backend/parser/parse_expr.c:1770/2263,
// parse_func.c:2500-2680) at the specific call sites goopg rejects them for
// (currently LIMIT/OFFSET only — M0134-0180; the other seven contexts named
// there are deferred, see the deferral ledger).
// ExprHasSRF is exprHasSRF for callers outside the analyzer: the planner's
// port of PG's `query->hasTargetSRFs` test in `query_is_distinct_for`
// (postgres/src/backend/optimizer/plan/analyzejoins.c) asks it of a
// sub-select's target list (M0145-0008ab).
func ExprHasSRF(e parser.Expr, cat catalog.Catalog) bool { return exprHasSRF(e, cat) }

func exprHasSRF(e parser.Expr, cat catalog.Catalog) bool {
	switch x := e.(type) {
	case *parser.BinaryOp:
		return exprHasSRF(x.Left, cat) || exprHasSRF(x.Right, cat)
	case *parser.UnaryOp:
		return exprHasSRF(x.Operand, cat)
	case *parser.CastExpr:
		return exprHasSRF(x.Operand, cat)
	case *parser.ExtractExpr:
		return exprHasSRF(x.Source, cat)
	case *parser.CaseExpr:
		if x.Operand != nil && exprHasSRF(x.Operand, cat) {
			return true
		}
		for _, w := range x.Whens {
			if exprHasSRF(w.When, cat) || exprHasSRF(w.Then, cat) {
				return true
			}
		}
		if x.Else != nil && exprHasSRF(x.Else, cat) {
			return true
		}
		return false
	case *parser.IsNullExpr:
		return exprHasSRF(x.Operand, cat)
	case *parser.IsBoolExpr:
		return exprHasSRF(x.Operand, cat)
	case *parser.CollateExpr:
		return exprHasSRF(x.Operand, cat)
	case *parser.FieldSelect:
		return exprHasSRF(x.Arg, cat)
	case *parser.IsDistinctFromExpr:
		return exprHasSRF(x.Left, cat) || exprHasSRF(x.Right, cat)
	case *parser.InExpr:
		if exprHasSRF(x.Operand, cat) {
			return true
		}
		for _, v := range x.List {
			if exprHasSRF(v, cat) {
				return true
			}
		}
		return false
	case *parser.FuncCall:
		name := strings.ToLower(x.Name.Name)
		if builtinSRFNames[name] {
			return true
		}
		if cat != nil {
			if rs := cat.Routines(); rs != nil {
				for _, r := range rs.LookupByName(x.Name) {
					if r.ReturnsSet {
						return true
					}
				}
			}
		}
		for _, a := range x.Args {
			if exprHasSRF(a, cat) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func analyzeStar(star *parser.StarExpr, ctx *scope) error {
	if ctx == nil || len(ctx.rels) == 0 {
		return analyzeError(star.Pos(), "42601", "SELECT * with no FROM clause")
	}
	if star.Table == "" && star.Schema == "" {
		return nil
	}
	matches := 0
	for _, rel := range ctx.rels {
		if scopeRelMatches(rel, star.Table, star.Schema) {
			matches++
		}
	}
	if matches == 0 {
		return errorMissingRTE(star.Pos(), star.Schema, star.Table, ctx)
	}
	if matches > 1 {
		return analyzeError(star.Pos(), "42702", fmt.Sprintf("table reference %q is ambiguous", star.Table))
	}
	return nil
}

func analyzeExpr(e parser.Expr, ctx *scope) (catalog.Type, error) {
	switch x := e.(type) {
	case *parser.IntegerConst:
		return catalog.Type{Name: "int8"}, nil
	case *parser.NumericConst:
		return catalog.Type{Name: "numeric"}, nil
	case *parser.StringConst:
		// A bare string literal has no type of its own — PostgreSQL types it
		// as the `unknown` pseudo-type (UNKNOWNOID) and resolves it against the
		// context (the other operand of a comparison, the target column of an
		// assignment, a function's parameter type). Mirror that here instead of
		// hard-typing it as `text`, so e.g. `bigint_col = '1'` type-checks: the
		// `unknown` short-circuits in isComparable / isAssignable let the literal
		// coerce to the concrete side, and the runtime (promoteCrossKind /
		// tryParseStringAs) parses the string into that type. Genuine `text`
		// columns stay `text`, so real mismatches like `text_col = 1` still error.
		// Upstream: postgres/src/backend/parser/parse_coerce.c (coerce_type of
		// UNKNOWNOID) and parse_oper.c (oper_select_candidate). Matches the
		// existing NullConst/ParamRef/CastExpr cases, which already return unknown.
		return catalog.Type{Name: "unknown"}, nil
	case *parser.TypedStringLit:
		return catalog.Type{Name: x.Type}, nil
	case *parser.IntervalLit:
		return catalog.Type{Name: "interval"}, nil
	case *parser.ExtractExpr:
		// EXTRACT(field FROM ts) returns numeric upstream
		// (NUMERIC for fractional seconds, integer otherwise).
		// v0 returns int8 — covers year/month/day/etc.; the
		// fractional-second fields (second/millisecond) are
		// listed as deferred in the design doc.
		if _, err := analyzeExpr(x.Source, ctx); err != nil {
			return catalog.Type{}, err
		}
		return catalog.Type{Name: "int8"}, nil
	case *parser.GroupingCall:
		// GROUPING(a, b, ...) — its value depends only on which grouping
		// set produced the current row, so the planner materialises it as an
		// aggregate output column rather than evaluating it per row
		// (M0125-0048). The args still need scope resolution here so an
		// unknown-column reference is caught the same way it would be for a
		// plain SELECT-list column.
		for _, a := range x.Args {
			if _, err := analyzeExpr(a, ctx); err != nil {
				return catalog.Type{}, err
			}
		}
		return catalog.Type{Name: "int4"}, nil
	case *parser.CaseExpr:
		return analyzeCaseExpr(x, ctx)
	case *parser.CollateExpr:
		// CollateExpr is a pass-through; analyze operand for correlated refs. M0097-0127.
		return analyzeExpr(x.Operand, ctx)
	case *parser.ArraySubqueryExpr:
		// Analyze inner SELECT for correlated refs. M0097-0127.
		if ctx != nil && ctx.cat != nil {
			if err := analyzeSelectWithParent(x.Inner, ctx.cat, ctx); err != nil {
				return catalog.Type{}, err
			}
		}
		// The planner knows the element type.
		return catalog.Type{Name: "unknown"}, nil
	case *parser.SubqueryExpr:
		// Recursively analyze the inner SELECT with the current
		// scope as lexical parent so correlated column refs
		// (`o.col` from outer scope) resolve through the
		// scope-chain walker. Result is `unknown` — real
		// type-inference for scalar subqueries waits on the
		// type system. cat is required.
		if ctx != nil && ctx.cat != nil {
			if err := analyzeSelectWithParent(x.Inner, ctx.cat, ctx); err != nil {
				return catalog.Type{}, err
			}
		}
		return catalog.Type{Name: "unknown"}, nil
	case *parser.InExpr:
		// Operand and list/subquery are checked at planner / runtime
		// rather than here — IN's type-coercion rules are
		// upstream's "anyelement = anyelement" generic. v0 just
		// validates each side's expression sub-tree resolves and
		// reports bool.
		if _, err := analyzeExpr(x.Operand, ctx); err != nil {
			return catalog.Type{}, err
		}
		for _, e := range x.List {
			if _, err := analyzeExpr(e, ctx); err != nil {
				return catalog.Type{}, err
			}
		}
		if x.Subquery != nil && ctx != nil && ctx.cat != nil {
			if err := analyzeSelectWithParent(x.Subquery, ctx.cat, ctx); err != nil {
				return catalog.Type{}, err
			}
		}
		return catalog.Type{Name: "bool"}, nil
	case *parser.ExistsExpr:
		if x.Subquery != nil && ctx != nil && ctx.cat != nil {
			if err := analyzeSelectWithParent(x.Subquery, ctx.cat, ctx); err != nil {
				return catalog.Type{}, err
			}
		}
		return catalog.Type{Name: "bool"}, nil
	case *parser.LikeEscapePattern:
		// Only ever appears as a LIKE/ILIKE BinaryOp's Right operand (see
		// parser.LikeEscapePattern doc); walk Pattern/Escape for nested
		// errors and report text so the enclosing OpLike/OpILike arm's
		// isStringLike(rightTyp) check passes. M0134-0070.
		if _, err := analyzeExpr(x.Pattern, ctx); err != nil {
			return catalog.Type{}, err
		}
		if _, err := analyzeExpr(x.Escape, ctx); err != nil {
			return catalog.Type{}, err
		}
		return catalog.Type{Name: "text"}, nil
	case *parser.IsNullExpr:
		// IS [NOT] NULL always returns bool. Recurse into operand to catch errors.
		if _, err := analyzeExpr(x.Operand, ctx); err != nil {
			return catalog.Type{}, err
		}
		return catalog.Type{Name: "bool"}, nil
	case *parser.IsBoolExpr:
		// IS [NOT] TRUE/FALSE/UNKNOWN always returns bool. M0097-0003.
		if _, err := analyzeExpr(x.Operand, ctx); err != nil {
			return catalog.Type{}, err
		}
		return catalog.Type{Name: "bool"}, nil
	case *parser.IsDistinctFromExpr:
		// IS [NOT] DISTINCT FROM always returns bool (null-safe equality).
		if _, err := analyzeExpr(x.Left, ctx); err != nil {
			return catalog.Type{}, err
		}
		if _, err := analyzeExpr(x.Right, ctx); err != nil {
			return catalog.Type{}, err
		}
		return catalog.Type{Name: "bool"}, nil
	case *parser.NullConst:
		return catalog.Type{Name: "unknown"}, nil
	case *parser.BooleanConst:
		return catalog.Type{Name: "bool"}, nil
	case *parser.ParamRef:
		return catalog.Type{Name: "unknown"}, nil
	case *parser.ColumnRef:
		return resolveColumnRefType(x, ctx)
	case *parser.StarExpr:
		if x.Table == "" && x.Schema == "" {
			return catalog.Type{}, analyzeError(x.Pos(), "42601", "'*' is not allowed here")
		}
		// Table-qualified t.* is a whole-row reference; type resolution
		// is deferred to the planner's expandQualifiedStarToRowExpr.
		return catalog.Type{Name: "record"}, nil
	case *parser.CastExpr:
		// transformTypeCast looks the target type up before it transforms
		// the operand; typenameType rejects one that does not exist, for a
		// `::` cast, CAST(... AS ...) and a typed literal alike.
		// M0149-0001h1a85, widened from typed literals once domains over
		// arrays and the information_schema domains resolved (h1a85a).
		if TypeNameExists != nil {
			if cat := scopeCatalog(ctx); cat != nil && !TypeNameExists(cat, x.Type.Schema, x.Type.Name) {
				name := x.Type.Name // TypeNameToString keeps the "[]"
				if x.Type.Schema != "" {
					name = x.Type.Schema + "." + name
				}
				pos := x.TypeNamePos()
				if pos == 0 {
					pos = x.Pos()
				}
				return catalog.Type{}, analyzeError(pos, "42704", fmt.Sprintf("type \"%s\" does not exist", name))
			}
		}
		// v0 treats `expr::type` as a no-op for type-checking. We
		// recurse into the operand so analysis errors inside it
		// surface, but report `unknown` for the cast result so
		// downstream comparison-compatibility checks pass without
		// us implementing a real type lattice. This is good enough
		// for shapes like `oid=$1::pg_catalog.regclass` where the
		// declared target type isn't a goopg-tracked type at all.
		if _, err := analyzeExpr(x.Operand, ctx); err != nil {
			return catalog.Type{}, err
		}
		// M0146-0040: a cast to date IS a date — `'2001-07-15'::date + 30`
		// must take the date_pli arm below and type as date, not fall into
		// the numeric promotion as `unknown + int` (→ int8, which then failed
		// `d <= '…'::date + 30` as "date and int8"). Other targets keep the
		// v0 `unknown` (ledgered: general cast typing).
		if strings.EqualFold(x.Type.Name, "date") && (x.Type.Schema == "" || x.Type.Schema == "pg_catalog") {
			return catalog.Type{Name: "date"}, nil
		}
		// M0149-0001h1a37 sibling, M0149-0001h1a43: a cast to interval IS an
		// interval, so `ts + '1 s'::interval` takes the timestamp ± interval
		// arm instead of failing the numeric-operand check as
		// `timestamp + unknown` (PG: timestamp_pl_interval).
		if strings.EqualFold(x.Type.Name, "interval") && (x.Type.Schema == "" || x.Type.Schema == "pg_catalog") {
			return catalog.Type{Name: "interval"}, nil
		}
		return catalog.Type{Name: "unknown"}, nil
	case *parser.UnaryOp:
		opTyp, err := analyzeExpr(x.Operand, ctx)
		if err != nil {
			return catalog.Type{}, err
		}
		if userOperatorNamed(scopeCatalog(ctx), x.Op) {
			return catalog.Type{Name: "unknown"}, nil
		}
		switch x.Op {
		case parser.OpUnaryNeg:
			// Unary minus accepts numeric operands and also `interval`
			// (interval_um, unimplemented_feat #5(d-iv)); PG has no unary
			// `+ interval` operator, so OpUnaryPos below stays numeric-only.
			if !isNumericLike(opTyp) && !strings.EqualFold(opTyp.Name, "interval") {
				return catalog.Type{}, analyzeError(x.Pos(), "42804", fmt.Sprintf("operator %s requires a numeric operand", x.Op))
			}
			return opTyp, nil
		case parser.OpUnaryPos:
			if !isNumericLike(opTyp) {
				return catalog.Type{}, analyzeError(x.Pos(), "42804", fmt.Sprintf("operator %s requires a numeric operand", x.Op))
			}
			return opTyp, nil
		case parser.OpNot:
			if !isBooleanLike(opTyp) {
				return catalog.Type{}, analyzeError(x.Pos(), "42804", "operator NOT requires a boolean operand")
			}
			return catalog.Type{Name: "bool"}, nil
		default:
			return catalog.Type{Name: "unknown"}, nil
		}
	case *parser.BinaryOp:
		leftTyp, err := analyzeExpr(x.Left, ctx)
		if err != nil {
			return catalog.Type{}, err
		}
		rightTyp, err := analyzeExpr(x.Right, ctx)
		if err != nil {
			return catalog.Type{}, err
		}
		if userOperatorNamed(scopeCatalog(ctx), x.Op) {
			return catalog.Type{Name: "unknown"}, nil // the planner selects one
		}
		switch x.Op {
		case parser.OpAnd, parser.OpOr:
			if !isBooleanLike(leftTyp) || !isBooleanLike(rightTyp) {
				return catalog.Type{}, analyzeError(x.Pos(), "42804", fmt.Sprintf("operator %s requires boolean operands", x.Op))
			}
			return catalog.Type{Name: "bool"}, nil
		case parser.OpEq, parser.OpNe, parser.OpLt, parser.OpLe, parser.OpGt, parser.OpGe:
			if !isComparable(leftTyp, rightTyp) && !xidIntEquality(x.Op, leftTyp, rightTyp) {
				return catalog.Type{}, analyzeErrorWithHint(x.Pos(), "42883", fmt.Sprintf("operator does not exist: %s %s %s",
					operandTypeDisplayName(x.Left, leftTyp), x.Op, operandTypeDisplayName(x.Right, rightTyp)),
					"No operator matches the given name and argument types. You might need to add explicit type casts.")
			}
			return catalog.Type{Name: "bool"}, nil
		case parser.OpAdd, parser.OpSub, parser.OpMul, parser.OpDiv, parser.OpMod:
			if t, handled, err := timeArithResultType(x, leftTyp, rightTyp); handled {
				return t, err
			}
			if t, handled, err := dateTimeLiteralResultType(x, leftTyp, rightTyp); handled {
				return t, err
			}
			// timestamp/date ± interval → timestamp. TPC-H Q1
			// (`l_shipdate <= date '...' - interval '90' day`)
			// hits this; v0 returns the result as `timestamp`
			// since date is internally a timestamp.
			if (x.Op == parser.OpAdd || x.Op == parser.OpSub) &&
				isTimestampLike(leftTyp) && strings.EqualFold(rightTyp.Name, "interval") {
				return catalog.Type{Name: "timestamp"}, nil
			}
			if x.Op == parser.OpAdd &&
				strings.EqualFold(leftTyp.Name, "interval") && isTimestampLike(rightTyp) {
				return catalog.Type{Name: "timestamp"}, nil
			}
			// time + time / timestamp + timestamp → operator error.
			// timetz+timetz: "operator does not exist" (42883) — no such operator in PG.
			// time+time / etc.: "operator is not unique" (42725) — multiple candidates.
			// Note: only trigger when BOTH sides are concrete time/timestamp types
			// (not "unknown", which covers untyped string literals).
			if (x.Op == parser.OpAdd || x.Op == parser.OpSub) &&
				isConcreteTimestampLike(leftTyp) && isConcreteTimestampLike(rightTyp) {
				lname := pgTimeName(leftTyp.Name)
				rname := pgTimeName(rightTyp.Name)
				// timetz has no + or - operator at all (upstream defines neither),
				// so both directions raise "operator does not exist" (42883).
				if strings.EqualFold(leftTyp.Name, "timetz") || strings.EqualFold(rightTyp.Name, "timetz") {
					ae := analyzeError(x.Pos(), "42883",
						fmt.Sprintf("operator does not exist: %s %s %s", lname, x.Op, rname))
					ae.Hint = "No operator matches the given name and argument types. You might need to add explicit type casts."
					return catalog.Type{}, ae
				}
				// Subtraction of two temporal values → interval (timestamp_mi /
				// time_mi), except date − date, which is upstream's integer day
				// count (date_mi). Date datums carry their date subtype, so the
				// executor can honour it (subDateDate, internal/executor/expr.go;
				// M0146-0040 retired the interval divergence).
				if x.Op == parser.OpSub {
					if strings.EqualFold(leftTyp.Name, "date") && strings.EqualFold(rightTyp.Name, "date") {
						return catalog.Type{Name: "int4"}, nil
					}
					return catalog.Type{Name: "interval"}, nil
				}
				// Addition of two temporal values is not defined in PG:
				// "operator is not unique" (42725) — multiple candidates.
				ae := analyzeError(x.Pos(), "42725",
					fmt.Sprintf("operator is not unique: %s %s %s", lname, x.Op, rname))
				ae.Hint = "Could not choose a best candidate operator. You might need to add explicit type casts."
				return catalog.Type{}, ae
			}
			// pg_lsn arithmetic: pg_lsn - pg_lsn → int8;
			// pg_lsn +/- numeric/int* → pg_lsn. M0097-pg_lsn.
			isPgLSN := func(t catalog.Type) bool {
				return strings.EqualFold(t.Name, "pg_lsn")
			}
			if isPgLSN(leftTyp) && isPgLSN(rightTyp) && x.Op == parser.OpSub {
				return catalog.Type{Name: "int8"}, nil
			}
			if isPgLSN(leftTyp) && (isNumericLike(rightTyp) || isUnknownType(rightTyp)) &&
				(x.Op == parser.OpAdd || x.Op == parser.OpSub) {
				return catalog.Type{Name: "pg_lsn"}, nil
			}
			if isPgLSN(rightTyp) && (isNumericLike(leftTyp) || isUnknownType(leftTyp)) &&
				x.Op == parser.OpAdd {
				return catalog.Type{Name: "pg_lsn"}, nil
			}
			// interval ± interval → interval (interval_pl / interval_mi).
			// Executor: addIntervalInterval in internal/executor/expr.go.
			if strings.EqualFold(leftTyp.Name, "interval") && strings.EqualFold(rightTyp.Name, "interval") &&
				(x.Op == parser.OpAdd || x.Op == parser.OpSub) {
				return catalog.Type{Name: "interval"}, nil
			}
			// interval * numeric/int/float and interval / numeric/int/float
			// → interval (interval_mul / interval_div, timestamp.c). PG has
			// no interval-modulo operator, so OpMod falls through to the
			// numeric-operand error below unchanged. Executor: intervalMul /
			// intervalDiv in internal/executor/expr.go. M0134-0035.
			if strings.EqualFold(leftTyp.Name, "interval") && isNumericLike(rightTyp) &&
				(x.Op == parser.OpMul || x.Op == parser.OpDiv) {
				return catalog.Type{Name: "interval"}, nil
			}
			// date ± integer → date (date_pli / date_mii).  PG treats the
			// integer as a day count; executor: addDateTimeInt in expr.go.
			// date - date → integer days (date_mi). M0146-0040: the `-`
			// forms used to fall to the numeric-operand error below.
			if strings.EqualFold(leftTyp.Name, "date") && isIntegerLike(rightTyp) &&
				(x.Op == parser.OpAdd || x.Op == parser.OpSub) {
				return leftTyp, nil
			}
			if strings.EqualFold(leftTyp.Name, "date") && strings.EqualFold(rightTyp.Name, "date") && x.Op == parser.OpSub {
				return catalog.Type{Name: "int4"}, nil
			}
			if isIntegerLike(leftTyp) && strings.EqualFold(rightTyp.Name, "date") && x.Op == parser.OpAdd {
				return rightTyp, nil
			}
			// date + interval → timestamp (date_pl_interval).
			if strings.EqualFold(leftTyp.Name, "date") && strings.EqualFold(rightTyp.Name, "interval") && x.Op == parser.OpAdd {
				return catalog.Type{Name: "timestamp"}, nil
			}
			if strings.EqualFold(leftTyp.Name, "interval") && strings.EqualFold(rightTyp.Name, "date") && x.Op == parser.OpAdd {
				return catalog.Type{Name: "timestamp"}, nil
			}
			// money arithmetic (pg_operator.dat: cash_pl / cash_mi /
			// cash_mul_* / *_mul_cash / cash_div_* / cash_div_cash). The
			// planner rewrites these into the cash_* builtins. M0149-0001k1.
			if t, ok := moneyArithResultType(x.Op, leftTyp, rightTyp); ok {
				return t, nil
			}
			if !isNumericLike(leftTyp) || !isNumericLike(rightTyp) {
				// An interval operand no arm above accepted (interval + int,
				// interval - timestamp): PG finds no operator for the pair
				// (42883, oper_select_candidate), M0149-0001h1a43.
				if (strings.EqualFold(leftTyp.Name, "interval") || strings.EqualFold(rightTyp.Name, "interval")) &&
					!isUnknownType(leftTyp) && !isUnknownType(rightTyp) && !leftTyp.IsArray && !rightTyp.IsArray {
					ae := analyzeError(x.Pos(), "42883", fmt.Sprintf("operator does not exist: %s %s %s",
						operandTypeDisplayName(x.Left, leftTyp), x.Op, operandTypeDisplayName(x.Right, rightTyp)))
					ae.Hint = "No operator matches the given name and argument types. You might need to add explicit type casts."
					return catalog.Type{}, ae
				}
				return catalog.Type{}, analyzeError(x.Pos(), "42804", fmt.Sprintf("operator %s requires numeric operands", x.Op))
			}
			// Return the wider type per the coercion lattice
			// (int2→int4→int8→numeric→float4→float8), so that
			// `int8 + numeric` correctly reports numeric, not int8.
			if promoted := PromoteNumericType(leftTyp, rightTyp); promoted.Name != "" {
				return promoted, nil
			}
			if !isUnknownType(leftTyp) {
				return leftTyp, nil
			}
			return rightTyp, nil
		case parser.OpConcat:
			// Array operands: `||` over arrays is array_cat / array_append /
			// array_prepend (PG pg_operator OIDs 375/349/374), NOT the string
			// concat operator. Both array spellings exist: pg_class.reloptions
			// is catalog.Type{Name:"text[]"} while a user array COLUMN is
			// catalog.Type{Name:"text",IsArray:true}. Return the array side's
			// type so the executor merges; psql \d+'s
			// `c.reloptions || array(select …)` needs this. M0134-0002 C1.
			// Upstream: postgres/src/backend/utils/adt/arrayfuncs.c
			// (array_cat / array_append / array_prepend).
			isArr := func(t catalog.Type) bool { return t.IsArray || strings.HasSuffix(t.Name, "[]") }
			if isArr(leftTyp) {
				return leftTyp, nil
			}
			if isArr(rightTyp) {
				return rightTyp, nil
			}
			// jsonb || jsonb is jsonb_concat (pg_operator 3284, result jsonb);
			// an unknown literal beside jsonb resolves to jsonb. A jsonb
			// beside text instead resolves to anytextcat/textanycat below.
			// M0146-0074.
			isJSONB := func(t catalog.Type) bool { return !t.IsArray && strings.EqualFold(t.Name, "jsonb") }
			if (isJSONB(leftTyp) && (isJSONB(rightTyp) || isUnknownType(rightTyp))) ||
				(isJSONB(rightTyp) && isUnknownType(leftTyp)) {
				return catalog.Type{Name: "jsonb"}, nil
			}
			// bit || bit is bitcat (pg_operator 1683, result bit varying);
			// an unknown literal beside a bit string resolves to it.
			// M0149-0001h1a1.
			isBits := func(t catalog.Type) bool {
				if t.IsArray {
					return false
				}
				switch strings.ToLower(t.Name) {
				case "bit", "varbit", "bit varying":
					return true
				}
				return false
			}
			if (isBits(leftTyp) && (isBits(rightTyp) || isUnknownType(rightTyp))) ||
				(isBits(rightTyp) && isUnknownType(leftTyp)) {
				return catalog.Type{Name: "varbit"}, nil
			}
			// Require at least one string-like (or unknown) operand.
			// When one side is non-string but the other is string-like,
			// PostgreSQL implicitly casts the non-string side to text
			// (e.g. `1 || '/'`). If both sides are non-string, error.
			// Match PG's "operator does not exist: TYPE || TYPE" format. M0097-0063.
			leftStr := isStringLike(leftTyp) || isUnknownType(leftTyp)
			rightStr := isStringLike(rightTyp) || isUnknownType(rightTyp)
			if !leftStr && !rightStr {
				return catalog.Type{}, analyzeError(x.Pos(), "42883",
					fmt.Sprintf("operator does not exist: %s || %s",
						pgDisplayTypeName(leftTyp.Name), pgDisplayTypeName(rightTyp.Name)))
			}
			return catalog.Type{Name: "text"}, nil
		case parser.OpLike, parser.OpNotLike:
			// Both operands must be string-like (text/varchar/char/
			// bpchar/unknown) or both bytea/unknown. PG resolves the
			// string pair to textlike/textnlike and the bytea pair to
			// bytealike (~~(bytea,bytea), pg_operator.dat:2383-2384,
			// like.c:326). Pattern can be a literal or column. M0134-0070.
			leftStr, rightStr := isStringLike(leftTyp), isStringLike(rightTyp)
			leftByt, rightByt := isByteaOrUnknown(leftTyp), isByteaOrUnknown(rightTyp)
			if !((leftStr && rightStr) || (leftByt && rightByt)) {
				op := "~~"
				if x.Op == parser.OpNotLike {
					op = "!~~"
				}
				return catalog.Type{}, analyzeErrorWithHint(x.Pos(), "42883", fmt.Sprintf("operator does not exist: %s %s %s",
					operandTypeDisplayName(x.Left, leftTyp), op, operandTypeDisplayName(x.Right, rightTyp)),
					"No operator matches the given name and argument types. You might need to add explicit type casts.")
			}
			return catalog.Type{Name: "bool"}, nil
		default:
			return catalog.Type{Name: "unknown"}, nil
		}
	case *parser.FuncCall:
		if x.Over != nil {
			return analyzeWindowFuncCall(x, ctx)
		}
		if strings.EqualFold(x.Name.Name, "coalesce") && x.Name.Schema == "" {
			if pos, ok := lastSRFPos(x.Args, scopeCatalog(ctx)); ok {
				return catalog.Type{}, srfNotAllowed(pos, "COALESCE")
			}
		}
		for _, a := range x.Args {
			if _, err := analyzeExpr(a, ctx); err != nil {
				return catalog.Type{}, err
			}
		}
		if x.Operator != nil {
			return catalog.Type{Name: "unknown"}, nil // the planner looks it up
		}
		name := strings.ToLower(x.Name.Name)
		switch name {
		case "count":
			if x.Star {
				if len(x.Args) != 0 {
					return catalog.Type{}, analyzeError(x.Pos(), "42601", "count(*) cannot have extra arguments")
				}
				return catalog.Type{Name: "int8"}, nil
			}
			if len(x.Args) != 1 {
				return catalog.Type{}, analyzeError(x.Pos(), "42601", "count() requires exactly one argument")
			}
			return catalog.Type{Name: "int8"}, nil
		case "sum":
			// Skip argument count check when WITHIN GROUP is present;
			// the planner validates ordered-set aggregate usage. M0097-0035.
			if (x.Star || len(x.Args) != 1) && len(x.WithinGroup) == 0 {
				return catalog.Type{}, analyzeError(x.Pos(), "42601", "sum() requires exactly one argument")
			}
			if len(x.WithinGroup) > 0 {
				return catalog.Type{Name: "unknown"}, nil
			}
			argTyp, err := analyzeExpr(x.Args[0], ctx)
			if err != nil {
				return catalog.Type{}, err
			}
			if !isNumericLike(argTyp) && !isIntervalType(argTyp) {
				return catalog.Type{}, analyzeError(x.Pos(), "42804", "sum() argument must be numeric")
			}
			if argTyp.Name == "unknown" {
				return catalog.Type{Name: "int8"}, nil
			}
			return argTyp, nil
		case "current_date":
			// SQLValueFunction CURRENT_DATE is a date (M0146-0040): typed
			// `unknown`, `current_date + 1` fell into the numeric promotion
			// as int8 and no longer compared with a `'…'::date` operand.
			if len(x.Args) == 0 && x.Name.Schema == "" {
				return catalog.Type{Name: "date"}, nil
			}
			return catalog.Type{Name: "unknown"}, nil
		case "now", "transaction_timestamp", "statement_timestamp", "clock_timestamp", "current_timestamp":
			// pg_proc: these return timestamptz (CURRENT_TIMESTAMP [(n)] is the
			// SQLValueFunction of the same type). Typed `unknown`, `now() -
			// tscol` fell into the numeric-operand check (psql 001_basic's
			// `now() - backend_start`). M0095-0004c3.
			if len(x.Args) <= 1 && (x.Name.Schema == "" || x.Name.Schema == "pg_catalog") {
				return catalog.Type{Name: "timestamptz"}, nil
			}
			return catalog.Type{Name: "unknown"}, nil
		case "localtimestamp":
			if len(x.Args) <= 1 && x.Name.Schema == "" {
				return catalog.Type{Name: "timestamp"}, nil
			}
			return catalog.Type{Name: "unknown"}, nil
		case "current_time":
			if len(x.Args) <= 1 && x.Name.Schema == "" {
				return catalog.Type{Name: "timetz"}, nil
			}
			return catalog.Type{Name: "unknown"}, nil
		case "localtime":
			if len(x.Args) <= 1 && x.Name.Schema == "" {
				return catalog.Type{Name: "time"}, nil
			}
			return catalog.Type{Name: "unknown"}, nil
		default:
			return catalog.Type{Name: "unknown"}, nil
		}
	case *parser.ArraySubscriptExpr:
		// Array element access: expr[index] → element type. For text[] the element is text.
		// When base type is unknown (e.g. a parameter $N), return "unknown" so arithmetic
		// on the subscript passes the type check and is resolved at runtime. M0097-0022.
		baseTyp, err := analyzeExpr(x.Base, ctx)
		if err != nil {
			return catalog.Type{}, err
		}
		if x.IsSlice {
			// expr[lower:upper] slice access (M0134-0079) — either bound
			// may be omitted, so only analyze the ones present, and the
			// result is the array itself (not the element type).
			if x.Index != nil {
				if _, err := analyzeExpr(x.Index, ctx); err != nil {
					return catalog.Type{}, err
				}
			}
			if x.Upper != nil {
				if _, err := analyzeExpr(x.Upper, ctx); err != nil {
					return catalog.Type{}, err
				}
			}
			return baseTyp, nil
		}
		if _, err := analyzeExpr(x.Index, ctx); err != nil {
			return catalog.Type{}, err
		}
		// `a[2][1]` is ONE SubscriptingRef with two subscripts to PG
		// (transformContainerSubscripts): every subscript of a plain
		// element fetch indexes one dimension of the same array, and the
		// result is its element type. goopg nests the subscripts, so the
		// inner one already typed the element; the outer one keeps it
		// (M0149-0001h1a78b).
		if inner, ok := x.Base.(*parser.ArraySubscriptExpr); ok && !inner.IsSlice && !baseTyp.IsArray && !strings.HasSuffix(baseTyp.Name, "[]") && !isUnknownType(baseTyp) {
			if bt, err := analyzeExpr(inner.Base, ctx); err == nil && (bt.IsArray || strings.HasSuffix(bt.Name, "[]")) {
				return baseTyp, nil
			}
		}
		// Infer element type from array type (strip trailing []).
		if strings.HasSuffix(baseTyp.Name, "[]") {
			return catalog.Type{Name: baseTyp.Name[:len(baseTyp.Name)-2]}, nil
		}
		// A user array COLUMN is catalog.Type{Name:<ELEMENT>, IsArray:true} —
		// the element name with a flag, never "elem[]" or "_elem" — so neither
		// the suffix probe above nor the catalog's "_elem" spelling saw it and
		// every such subscript typed as text. That made `a[1] + a[3]` over an
		// int4[] column a 42804 ("operator + requires numeric operands") at
		// analysis time, before the executor could evaluate anything. Sibling
		// of planner exprType's array_subscript arm — the two must agree.
		// M0119-0006.
		if baseTyp.IsArray && baseTyp.Name != "" {
			return catalog.Type{Name: baseTyp.Name, Args: append([]int64(nil), baseTyp.Args...)}, nil
		}
		if strings.HasPrefix(baseTyp.Name, "_") && len(baseTyp.Name) > 1 {
			return catalog.Type{Name: baseTyp.Name[1:]}, nil
		}
		// Unknown base type → return unknown so arithmetic proceeds.
		if baseTyp.Name == "" || strings.EqualFold(baseTyp.Name, "unknown") {
			return catalog.Type{Name: "unknown"}, nil
		}
		// Vector types: subscript returns the scalar element type.
		switch strings.ToLower(baseTyp.Name) {
		case "int2vector":
			return catalog.Type{Name: "int2"}, nil
		case "oidvector":
			return catalog.Type{Name: "oid"}, nil
		case "point":
			// point[i] (0-based) returns the i-th coordinate as float8
			// (point[0]=x, point[1]=y) — PostgreSQL geometric subscripting.
			return catalog.Type{Name: "float8"}, nil
		}
		return catalog.Type{Name: "text"}, nil
	case *parser.IndirectionStar:
		// `(expr).*` — record/composite star expansion. The planner
		// rewrites this into a FROM-clause SRF; the analyzer only
		// needs to type-walk the source so downstream errors surface
		// here. Returns a synthetic "record" type. M0103-0008.
		if _, err := analyzeExpr(x.Source, ctx); err != nil {
			return catalog.Type{}, err
		}
		return catalog.Type{Name: "record"}, nil
	case *parser.FieldSelect:
		// `(expr).field` — walk the operand for analysis errors and
		// correlated references; the field's type is resolved by the planner
		// against the operand's composite type (M0146-0047b), so it is
		// reported as `unknown` here, which the comparability checks accept.
		if _, err := analyzeExpr(x.Arg, ctx); err != nil {
			return catalog.Type{}, err
		}
		return catalog.Type{Name: "unknown"}, nil
	case *parser.RowExpr:
		// Row constructor (a, b, c): validate each element and return text.
		// Used in `(a,b) IN (VALUES ...)` expansion. M0097-0020.
		for _, el := range x.Elems {
			if _, err := analyzeExpr(el, ctx); err != nil {
				return catalog.Type{}, err
			}
		}
		return catalog.Type{Name: "text"}, nil
	case *parser.ArrayConstructorExpr:
		// ARRAY[e1, e2, ...] constructor — walk each element for analysis
		// errors and return a generic text[] type. The planner's resolveExpr
		// converts this to FuncCall{Name:"array_construct"} which the executor
		// evaluates as a {v1,v2,...} text representation. M0097-0065.
		elemTypes := make([]catalog.Type, 0, len(x.Elements))
		for _, el := range x.Elements {
			t, err := analyzeExpr(el, ctx)
			if err != nil {
				return catalog.Type{}, err
			}
			elemTypes = append(elemTypes, t)
		}
		return arrayConstructorType(elemTypes), nil
	default:
		return catalog.Type{}, analyzeError(e.Pos(), "0A000", fmt.Sprintf("unsupported expression %T", e))
	}
}

func analyzeWindowFuncCall(x *parser.FuncCall, ctx *scope) (catalog.Type, error) {
	name := strings.ToLower(x.Name.Name)
	var retType catalog.Type
	switch name {
	case "row_number", "rank", "dense_rank":
		if x.Star || x.Distinct || len(x.Args) != 0 {
			return catalog.Type{}, analyzeError(x.Pos(), "42601", fmt.Sprintf("window function %s() does not accept arguments, DISTINCT, or * in v0", name))
		}
		retType = catalog.Type{Name: "int8"}
	case "lag", "lead":
		if x.Star || x.Distinct {
			return catalog.Type{}, analyzeError(x.Pos(), "42601", fmt.Sprintf("window function %s() does not accept DISTINCT or * in v0", name))
		}
		if len(x.Args) < 1 || len(x.Args) > 3 {
			return catalog.Type{}, analyzeError(x.Pos(), "42601", fmt.Sprintf("window function %s() requires 1 to 3 arguments", name))
		}
		valueTyp, err := analyzeExpr(x.Args[0], ctx)
		if err != nil {
			return catalog.Type{}, err
		}
		retType = valueTyp
		if len(x.Args) >= 2 {
			if _, err := analyzeExpr(x.Args[1], ctx); err != nil {
				return catalog.Type{}, err
			}
		}
		if len(x.Args) >= 3 {
			if _, err := analyzeExpr(x.Args[2], ctx); err != nil {
				return catalog.Type{}, err
			}
		}
	case "sum", "count", "avg", "min", "max":
		// DISTINCT / ORDER BY within the aggregate's argument list are
		// real PostgreSQL restrictions on aggregate window functions, not
		// a v0 gap — see parse_func.c's transformAggregateCall for the
		// exact wording/errcode this mirrors.
		if x.Distinct {
			return catalog.Type{}, analyzeError(x.Pos(), "0A000", "DISTINCT is not implemented for window functions")
		}
		if len(x.OrderBy) > 0 {
			return catalog.Type{}, analyzeError(x.Pos(), "0A000", "aggregate ORDER BY is not implemented for window functions")
		}
		if x.Filter != nil {
			if _, err := analyzeExpr(x.Filter, ctx); err != nil {
				return catalog.Type{}, err
			}
		}
		if x.Star {
			if name != "count" {
				return catalog.Type{}, analyzeError(x.Pos(), "42601", fmt.Sprintf("%s(*) is not supported", name))
			}
			retType = catalog.Type{Name: "int8"}
			break
		}
		if len(x.Args) != 1 {
			return catalog.Type{}, analyzeError(x.Pos(), "42601", fmt.Sprintf("%s() requires exactly one argument", name))
		}
		argTyp, err := analyzeExpr(x.Args[0], ctx)
		if err != nil {
			return catalog.Type{}, err
		}
		switch name {
		case "count":
			retType = catalog.Type{Name: "int8"}
		case "sum":
			if !isNumericLike(argTyp) && !isIntervalType(argTyp) {
				return catalog.Type{}, analyzeError(x.Pos(), "42804", "sum() argument must be numeric")
			}
			if argTyp.Name == "unknown" {
				retType = catalog.Type{Name: "int8"}
			} else {
				retType = argTyp
			}
		case "avg":
			if !isNumericLike(argTyp) && !isIntervalType(argTyp) {
				return catalog.Type{}, analyzeError(x.Pos(), "42804", "avg() argument must be numeric")
			}
			switch strings.ToLower(argTyp.Name) {
			case "interval":
				// interval_avg returns interval (pg_aggregate.dat). M0149-0001h1a79.
				retType = argTyp
			case "float4", "float8", "real", "double precision", "double", "float":
				retType = catalog.Type{Name: "float8"}
			default:
				retType = catalog.Type{Name: "numeric"}
			}
		case "min", "max":
			retType = argTyp
		}
	case "first_value", "last_value":
		if x.Star || x.Distinct || len(x.Args) != 1 {
			return catalog.Type{}, analyzeError(x.Pos(), "42601", fmt.Sprintf("window function %s() requires exactly one argument", name))
		}
		valueTyp, err := analyzeExpr(x.Args[0], ctx)
		if err != nil {
			return catalog.Type{}, err
		}
		retType = valueTyp
	case "nth_value":
		if x.Star || x.Distinct || len(x.Args) != 2 {
			return catalog.Type{}, analyzeError(x.Pos(), "42601", "window function nth_value() requires exactly two arguments")
		}
		valueTyp, err := analyzeExpr(x.Args[0], ctx)
		if err != nil {
			return catalog.Type{}, err
		}
		if _, err := analyzeExpr(x.Args[1], ctx); err != nil {
			return catalog.Type{}, err
		}
		retType = valueTyp
	case "cume_dist", "percent_rank":
		if x.Star || x.Distinct || len(x.Args) != 0 {
			return catalog.Type{}, analyzeError(x.Pos(), "42601", fmt.Sprintf("window function %s() does not accept arguments, DISTINCT, or * in v0", name))
		}
		retType = catalog.Type{Name: "float8"}
	case "ntile":
		if x.Star || x.Distinct || len(x.Args) != 1 {
			return catalog.Type{}, analyzeError(x.Pos(), "42601", "window function ntile() requires exactly one argument")
		}
		if _, err := analyzeExpr(x.Args[0], ctx); err != nil {
			return catalog.Type{}, err
		}
		retType = catalog.Type{Name: "int4"}
	default:
		// PostgreSQL has no window-function allow-list: any ordinary
		// aggregate (pg_aggregate) is usable as a window function —
		// postgres/src/backend/parser/parse_agg.c:transformWindowFuncCall
		// only rejects names that resolve to neither a window function
		// nor an aggregate. Route through the same name set the plain
		// (non-window) aggregate path uses (isAnalyzerAggregateName,
		// analyzer.go:545) and validate args the way that plain path
		// does (analyzeExpr's *parser.FuncCall default arm above: walk
		// args, return "unknown" — the concrete result type is resolved
		// by the executor's aggregate machinery, not the analyzer).
		// DISTINCT/aggregate-ORDER BY are real PG restrictions on
		// aggregates used as window functions (parse_func.c:843-867),
		// not a v0 gap — mirrored here the same way the sum/count/avg/
		// min/max arm above already does. M0134-0022b.
		if !isAnalyzerAggregateName(name) {
			return catalog.Type{}, analyzeError(x.Pos(), "0A000", fmt.Sprintf("window function %q is not supported in v0 analyzer", name))
		}
		if x.Distinct {
			return catalog.Type{}, analyzeError(x.Pos(), "0A000", "DISTINCT is not implemented for window functions")
		}
		if len(x.OrderBy) > 0 {
			return catalog.Type{}, analyzeError(x.Pos(), "0A000", "aggregate ORDER BY is not implemented for window functions")
		}
		if x.Filter != nil {
			if _, err := analyzeExpr(x.Filter, ctx); err != nil {
				return catalog.Type{}, err
			}
		}
		if x.Star {
			if name != "count" {
				return catalog.Type{}, analyzeError(x.Pos(), "42601", fmt.Sprintf("%s(*) is not supported", name))
			}
			retType = catalog.Type{Name: "int8"}
			break
		}
		for _, a := range x.Args {
			if _, err := analyzeExpr(a, ctx); err != nil {
				return catalog.Type{}, err
			}
		}
		retType = catalog.Type{Name: "unknown"}
	}
	for _, pe := range x.Over.PartitionBy {
		if exprHasWindowFunc(pe) {
			return catalog.Type{}, analyzeError(pe.Pos(), "0A000", "nested window functions are not supported")
		}
		if _, err := analyzeExpr(pe, ctx); err != nil {
			return catalog.Type{}, err
		}
	}
	for _, ob := range x.Over.OrderBy {
		if exprHasWindowFunc(ob.Expr) {
			return catalog.Type{}, analyzeError(ob.Expr.Pos(), "0A000", "nested window functions are not supported")
		}
		if _, err := analyzeExpr(ob.Expr, ctx); err != nil {
			return catalog.Type{}, err
		}
	}
	if err := validateWindowFrame(x.Over.Frame, x.Over.Pos(), len(x.Over.OrderBy), ctx); err != nil {
		return catalog.Type{}, err
	}
	return retType, nil
}

// validateWindowFrame validates a parsed window frame clause's mode
// and bound ordering (SQL:2003 <window frame clause>), mirroring
// gram.y's frame_extent/frame_bound reduce-time checks — all
// ERRCODE_WINDOWING_ERROR (42P20) — plus this v0's RANGE-with-offset
// scope limitation (0A000; ROWS, GROUPS, and RANGE with only
// UNBOUNDED/CURRENT ROW bounds are implemented, see
// internal/executor/operators_window.go). Returns nil for a nil frame
// (no explicit frame clause was written — the default frame applies).
// Also type-checks (but does not range-check) any offset expressions;
// the executor mirrors LIMIT's pattern of range/null-checking a
// once-evaluated constant expression at runtime (22004/22013), since
// an offset can't be validated until it's evaluated.
func validateWindowFrame(fr *parser.WindowFrame, pos int, orderByLen int, ctx *scope) error {
	if fr == nil {
		return nil
	}
	switch fr.Mode {
	case parser.FrameModeRows:
		// No additional mode-specific restriction.
	case parser.FrameModeGroups:
		// Per spec (and gram.y's post-parse check in parse_clause.c),
		// GROUPS mode requires an ORDER BY clause in the window
		// definition — its frame bounds are counted in ORDER BY peer
		// groups, which are undefined without one.
		if orderByLen == 0 {
			return analyzeError(pos, "42P20", "GROUPS mode requires an ORDER BY clause")
		}
	case parser.FrameModeRange:
		// RANGE with a value offset bound (RANGE BETWEEN n PRECEDING /
		// FOLLOWING) compares the ORDER BY column value against
		// value±offset, which needs type-aware +/-/< operator lookup on
		// the single ORDER BY column (still deferred — see the ledger).
		// RANGE with only UNBOUNDED and CURRENT ROW bounds is purely
		// peer-based (CURRENT ROW means "the current row and all its
		// ORDER BY peers"), identical to the default frame's semantics
		// and to GROUPS mode's non-offset behavior, so it is supported.
		if fr.StartKind == parser.FrameBoundOffsetPreceding || fr.StartKind == parser.FrameBoundOffsetFollowing ||
			fr.EndKind == parser.FrameBoundOffsetPreceding || fr.EndKind == parser.FrameBoundOffsetFollowing {
			// A RANGE value offset bound (RANGE BETWEEN n PRECEDING /
			// FOLLOWING) compares the ORDER BY column value against
			// value±offset, so the comparison target must be unambiguous:
			// exactly one ORDER BY column is required. parse_clause.c's
			// transformFrameOffset enforces the same check (42P20).
			if orderByLen != 1 {
				return analyzeError(pos, "42P20", "RANGE with offset PRECEDING/FOLLOWING requires exactly one ORDER BY column")
			}
		}
	default:
		return analyzeError(pos, "0A000", "unsupported window frame mode")
	}
	if fr.StartKind == parser.FrameBoundUnboundedFollowing {
		return analyzeError(pos, "42P20", "frame start cannot be UNBOUNDED FOLLOWING")
	}
	if fr.HasBetween {
		if fr.EndKind == parser.FrameBoundUnboundedPreceding {
			return analyzeError(pos, "42P20", "frame end cannot be UNBOUNDED PRECEDING")
		}
		if fr.StartKind == parser.FrameBoundCurrentRow && fr.EndKind == parser.FrameBoundOffsetPreceding {
			return analyzeError(pos, "42P20", "frame starting from current row cannot have preceding rows")
		}
		if fr.StartKind == parser.FrameBoundOffsetFollowing && (fr.EndKind == parser.FrameBoundOffsetPreceding || fr.EndKind == parser.FrameBoundCurrentRow) {
			return analyzeError(pos, "42P20", "frame starting from following row cannot have preceding rows")
		}
	} else if fr.StartKind == parser.FrameBoundOffsetFollowing {
		return analyzeError(pos, "42P20", "frame starting from following row cannot end with current row")
	}
	if fr.StartOffset != nil {
		if _, err := analyzeExpr(fr.StartOffset, ctx); err != nil {
			return err
		}
	}
	if fr.EndOffset != nil {
		if _, err := analyzeExpr(fr.EndOffset, ctx); err != nil {
			return err
		}
	}
	return nil
}

func resolveColumnRefType(x *parser.ColumnRef, ctx *scope) (catalog.Type, error) {
	if ctx == nil {
		return catalog.Type{}, analyzeError(x.Pos(), "42703", fmt.Sprintf("column %q does not exist", x.Column))
	}
	// Walk lexical scopes — local first, then parent chain
	// for correlated subqueries.
	for cur := ctx; cur != nil; cur = cur.parent {
		ty, ok, err := resolveColumnRefTypeAt(x, cur)
		if err != nil {
			return catalog.Type{}, err
		}
		if ok {
			return ty, nil
		}
	}
	// Not a column at any level: a bare name may still name a relation
	// (whole-row reference), innermost first. M0146-0047c.
	if x.Table == "" && x.Schema == "" {
		for cur := ctx; cur != nil; cur = cur.parent {
			if ty, ok := wholeRowTypeAt(x, cur); ok {
				return ty, nil
			}
		}
	}
	if x.Table != "" {
		return catalog.Type{}, errorMissingRTE(x.Pos(), x.Schema, x.Table, ctx)
	}
	ae := analyzeError(x.Pos(), "42703", fmt.Sprintf("column %q does not exist", x.Column))
	// Unqualified miss: PG's errorMissingColumn (parse_relation.c) still
	// scans the local FROM-clause namespace for a near-miss and hints with
	// the RTE-qualified name of the match, even though the original
	// reference carried no qualifier — e.g. `SELECT real_nam` against
	// `FROM t AS x(real_name)` hints `"x.real_name"`. Mirrors the planner's
	// suggestColumnHintAllBindings (Hard-won Rule #2). M0134-0120.
	if x.Schema == "" && ctx != nil {
		if hint := suggestAnalyzerColumnHintAllRels(ctx, x.Column); hint != "" {
			ae.Hint = hint
		}
	}
	return catalog.Type{}, ae
}

// suggestAnalyzerColumnHintAllRels scans the local (non-qualifiedOnly)
// FROM-clause relations of ctx for a column whose name is within edit
// distance 1 of want, returning the first match's suggestAnalyzerColumnHint
// text. Returns "" when nothing close enough is found. M0134-0120.
func suggestAnalyzerColumnHintAllRels(ctx *scope, want string) string {
	for _, r := range ctx.rels {
		if r.qualifiedOnly {
			continue
		}
		qualifier := r.alias
		if qualifier == "" {
			qualifier = r.table.Name
		}
		if hint := suggestAnalyzerColumnHint(r.table.Columns, qualifier, want); hint != "" {
			return hint
		}
	}
	return ""
}

// resolveColumnRefTypeAt tries to resolve x at a single scope
// level. Returns (type, true, nil) on hit, (_, false, nil) on
// miss (caller walks up), or an error for in-scope ambiguity /
// missing-column-on-matched-relation.
func resolveColumnRefTypeAt(x *parser.ColumnRef, ctx *scope) (catalog.Type, bool, error) {
	if len(ctx.rels) == 0 {
		return catalog.Type{}, false, nil
	}
	if x.Table != "" || x.Schema != "" {
		matches := make([]scopeRel, 0, 1)
		var deferredBlockErr error
		for _, rel := range ctx.rels {
			if rel.qualifiedOnly {
				// Pseudo-tables (e.g. ON CONFLICT's
				// `excluded`) reach name resolution
				// only via their alias — never via the
				// underlying table's catalog name —
				// because the alias is the user-facing
				// identity. Otherwise a target table
				// named `t` plus an `excluded` rel
				// pointing at the same `*catalog.Table`
				// would make `t.col` ambiguous.
				if rel.alias != "" && strings.EqualFold(x.Table, rel.alias) &&
					(x.Schema == "" || rel.table.InSchema(x.Schema)) {
					matches = append(matches, rel)
				}
				continue
			}
			if rel.blockOriginalName && rel.alias != "" &&
				strings.EqualFold(x.Table, rel.table.Name) {
				// Defer the error: allow a qualifiedOnly binding
				// (e.g. excluded pseudo-table) to match first.
				// 42P01, not 42712: upstream raises this from
				// errorMissingRTE() with ERRCODE_UNDEFINED_TABLE.
				deferredBlockErr = analyzeErrorWithHint(x.Pos(), "42P01",
					fmt.Sprintf("invalid reference to FROM-clause entry for table %q", x.Table),
					fmt.Sprintf("Perhaps you meant to reference the table alias %q.", rel.alias))
				continue
			}
			if scopeRelMatches(rel, x.Table, x.Schema) {
				matches = append(matches, rel)
			}
		}
		if len(matches) == 0 {
			if deferredBlockErr != nil {
				return catalog.Type{}, false, deferredBlockErr
			}
			return catalog.Type{}, false, nil
		}
		if len(matches) > 1 {
			return catalog.Type{}, false, analyzeError(x.Pos(), "42702", fmt.Sprintf("table reference %q is ambiguous", x.Table))
		}
		matched := matches[0]
		col, ok := lookupColumn(matched.table, x.Column)
		if !ok {
			// `<rel>.tableoid` and `<rel>.ctid`: only a relation has system
			// columns, not a subquery, function or CTE, nor the `excluded`
			// pseudo-table (qualifiedOnly), which is not a stored tuple.
			// M0100-0005y, M0097-0038.
			if t, is := systemColumnType(x.Column); is && (!matched.qualifiedOnly || matched.rowVersion) && scopeRelIsRelation(matched) {
				return t, true, nil
			}
			// DML CTE tables have no columns registered; the planner
			// resolves column types at execution time from the
			// materialized CTE result. Accept any column ref.
			if matched.table.IsDMLCTE {
				return catalog.Type{}, true, nil
			}
			// Use qualified "table.col" format to match PG output.
			qualifier := matched.alias
			if qualifier == "" {
				qualifier = matched.table.Name
			}
			ae := analyzeError(x.Pos(), "42703", fmt.Sprintf("column %s.%s does not exist", qualifier, x.Column))
			if hint := suggestAnalyzerColumnHint(matched.table.Columns, qualifier, x.Column); hint != "" {
				ae.Hint = hint
			}
			return catalog.Type{}, false, ae
		}
		return col.Type, true, nil
	}

	var found *catalog.Type
	for _, rel := range ctx.rels {
		if rel.qualifiedOnly {
			continue
		}
		col, ok := lookupColumn(rel.table, x.Column)
		if !ok {
			// DML CTE tables have no columns registered; accept any unqualified column ref.
			if rel.table.IsDMLCTE {
				if found != nil {
					return catalog.Type{}, false, analyzeError(x.Pos(), "42702", fmt.Sprintf("column reference %q is ambiguous", x.Column))
				}
				t := catalog.Type{}
				found = &t
			}
			continue
		}
		// Skip USING-hidden columns from right side of JOIN USING. M0097-0003.
		hiddenByUsing := false
		for _, uh := range rel.usingHidden {
			if strings.EqualFold(uh, x.Column) {
				hiddenByUsing = true
				break
			}
		}
		if hiddenByUsing {
			continue
		}
		if found != nil {
			return catalog.Type{}, false, analyzeError(x.Pos(), "42702", fmt.Sprintf("column reference %q is ambiguous", x.Column))
		}
		t := col.Type
		found = &t
	}
	if found == nil {
		// Unqualified system column: ambiguous if more than one relation of
		// this level has it. M0100-0005y, M0097-0038.
		if t, is := systemColumnType(x.Column); is {
			var match *scopeRel
			for i := range ctx.rels {
				if ctx.rels[i].qualifiedOnly || !scopeRelIsRelation(ctx.rels[i]) {
					continue
				}
				if match != nil {
					return catalog.Type{}, false, analyzeError(x.Pos(), "42702", fmt.Sprintf("column reference %q is ambiguous", x.Column))
				}
				match = &ctx.rels[i]
			}
			if match != nil {
				return t, true, nil
			}
		}
		return catalog.Type{}, false, nil
	}
	return *found, true, nil
}

// systemColumnType is the type of the system columns that can be read.
func systemColumnType(name string) (catalog.Type, bool) {
	switch strings.ToLower(name) {
	case "tableoid":
		return catalog.Type{Name: "oid"}, true
	case "ctid":
		return catalog.Type{Name: "tid"}, true
	}
	return catalog.Type{}, false
}

// wholeRowTypeAt resolves an unqualified name as a whole-row reference to a
// relation of one scope level — transformColumnRef's refnameNamespaceItem
// fallback, tried only after the name failed as a column at every level
// (colNameToVar). The planner's resolveWholeRowAt is the twin. M0146-0047c.
func wholeRowTypeAt(x *parser.ColumnRef, ctx *scope) (catalog.Type, bool) {
	// Whole-row variable: unqualified column name matches a binding alias → composite (text). M0097-0020.
	for _, rel := range ctx.rels {
		name := rel.alias
		if name == "" {
			name = rel.table.Name
		}
		if strings.EqualFold(x.Column, name) {
			return catalog.Type{Name: "text"}, true
		}
	}
	return catalog.Type{}, false
}

// errorMissingRTE mirrors postgres/src/backend/parser/parse_relation.c's
// errorMissingRTE(). When a table-qualified reference fails to resolve,
// PostgreSQL does NOT immediately conclude the relation is absent: it searches
// the range table a SECOND time ignoring aliases (searchRangeTableForRel), and
// if the refname names a FROM entry the user renamed with an alias, the real
// mistake is "you wrote the table's own name where only its alias is visible"
// (`SELECT foo.* FROM foo f`). Upstream calls that mistake common enough to
// justify its own message plus a HINT naming the alias. Both branches carry
// ERRCODE_UNDEFINED_TABLE (42P01) — the bald "missing FROM-clause entry" is
// only for a refname that matches nothing at all.
//
// NOT ported: upstream's middle branch — a range-table entry that exists but is
// not visible from this part of the query — which adds an errdetail and, for a
// sub-select, a "you must mark this subquery with LATERAL" hint. goopg's scope
// chain carries no present-but-invisible entries to key that off (see the
// deferral ledger row for AI-20260806-011323-016).
func errorMissingRTE(pos int, schema, table string, ctx *scope) *AnalyzeError {
	for cur := ctx; cur != nil; cur = cur.parent {
		for _, rel := range cur.rels {
			// qualifiedOnly rels (the ON CONFLICT `excluded`
			// pseudo-table) share the target's *catalog.Table; their
			// alias is a keyword, never a rename the user chose, so
			// hinting it would be actively misleading.
			if rel.qualifiedOnly || rel.alias == "" || rel.table == nil {
				continue
			}
			if schema != "" && !rel.table.InSchema(schema) {
				continue
			}
			// Upstream's guard `strcmp(eref->aliasname, relname) != 0`:
			// an entry aliased to its own name was not renamed, so there
			// is no alias to point at.
			if strings.EqualFold(rel.alias, rel.table.Name) {
				continue
			}
			if strings.EqualFold(table, rel.table.Name) {
				return analyzeErrorWithHint(pos, "42P01",
					fmt.Sprintf("invalid reference to FROM-clause entry for table %q", table),
					fmt.Sprintf("Perhaps you meant to reference the table alias %q.", rel.alias))
			}
		}
	}
	return analyzeError(pos, "42P01", fmt.Sprintf("missing FROM-clause entry for table %q", table))
}

func scopeRelMatches(rel scopeRel, table, schema string) bool {
	if schema != "" && !rel.table.InSchema(schema) {
		return false
	}
	if table == "" {
		return schema != ""
	}
	// If the FROM entry has an explicit alias, it is referenceable ONLY
	// by that alias — PostgreSQL hides the original table name once a
	// FROM entry is aliased.  Mirror planner.bindingMatchesRelation.
	if rel.alias != "" {
		return strings.EqualFold(table, rel.alias)
	}
	return strings.EqualFold(table, rel.table.Name)
}

func lookupTable(cat catalog.Catalog, rv parser.RangeVar) (*catalog.Table, error) {
	if rv.Subquery != nil {
		return synthesizeSubqueryTable(cat, rv, nil)
	}
	// Table-valued function (M0096-0006): produce a synthetic table.
	// The planner is the source of truth for SRF return shapes; this
	// analyzer-side helper mirrors the planner's per-function dispatch
	// (see planTableFuncRangeVar in internal/planner/planner.go) so a
	// derived subquery wrapping an SRF — e.g.
	// `( SELECT (pg_get_publication_tables('p')).* ) AS gpt` —
	// surfaces the real column list (relid/attrs/qual) to the outer
	// scope rather than the generate_series-shaped single-int8-column
	// default. M0103-0008 (IndirectionStar derived-subquery propagation).
	if rv.TableFunc != nil {
		alias := rv.Alias
		if alias == "" {
			alias = rv.TableFunc.Name
		}
		cols := tableFuncColumns(cat, rv.TableFunc, alias, rv.Columns)
		return &catalog.Table{Name: alias, Columns: cols}, nil
	}
	tbl, ok := cat.LookupTable(parser.ObjectName{Schema: rv.Schema, Name: rv.Name})
	if !ok {
		return nil, analyzeError(rv.Pos(), "42P01", fmt.Sprintf("relation %q does not exist", parser.ObjectName{Schema: rv.Schema, Name: rv.Name}))
	}
	return tbl, nil
}

// tableFuncColumns returns the column list for a FROM-clause table-valued
// function. Mirrors the planner's planTableFuncRangeVar dispatch so the
// analyzer's synthesizeSubqueryTable can hand the outer scope the same
// column list the planner will produce at execution time. Unknown
// functions fall back to a single column named after the alias (the
// pre-M0103-0008 behaviour, sufficient for generate_series).
//
// WITH ORDINALITY appends a trailing int8 column, named from the last
// explicit column alias when given (else "ordinality") — mirrors
// wrapOrdinality (internal/planner/planner.go). The trailing alias is
// stripped before dispatch so per-function cases below see only the
// base-column aliases, same as the planner's colAliases[:len-1] slices.
func tableFuncColumns(cat catalog.Catalog, tf *parser.TableFuncRef, alias string, colAliases []string) []catalog.Column {
	ordColName := "ordinality"
	if tf.WithOrdinality && len(colAliases) > 0 {
		ordColName = colAliases[len(colAliases)-1]
		colAliases = colAliases[:len(colAliases)-1]
	}
	cols := tableFuncBaseColumns(tf, alias, colAliases)
	// A user-defined function the dispatch does not know: its result columns
	// as the planner's binding has them (M0146-0165).
	if uc := userFuncColumns(cat, tf, alias, colAliases); uc != nil {
		cols = uc
	}
	if tf.WithOrdinality {
		cols = append(cols, catalog.Column{Name: ordColName, Type: catalog.Type{Name: "int8"}, Ordinal: len(cols)})
	}
	return cols
}

// userFuncColumns returns the result columns of a user-defined function called
// in FROM, mirroring planTableFuncRangeVar's user-routine arm (by name and
// number of arguments), or nil when tf names no user routine or one of the built-in
// functions the planner plans before consulting the routine registry.
func userFuncColumns(cat catalog.Catalog, tf *parser.TableFuncRef, alias string, colAliases []string) []catalog.Column {
	if cat == nil || len(tf.RowsFuncs) > 0 || strings.EqualFold(tf.Name, "generate_series") {
		return nil
	}
	switch strings.ToLower(tf.Name) {
	case "pg_input_error_info", "parse_ident", "pg_get_publication_tables",
		"pg_available_wal_summaries", "pg_wal_summary_contents", "pg_get_wal_summarizer_state", "pg_get_catalog_foreign_keys", "pg_get_sequence_data",
		"pg_sequence_parameters", "ts_token_type", "verify_heapam", "pg_partition_tree",
		"pg_partition_ancestors", "pg_options_to_table", "unnest", "regexp_matches",
		"regexp_split_to_table", "generate_subscripts":
		return nil
	}
	if _, ok := catalog.LookupBuiltinSRFColumns(tf.Name); ok {
		return nil
	}
	rs := cat.Routines()
	if rs == nil {
		return nil
	}
	name := parser.ObjectName{Name: tf.Name}
	if r, _ := rs.SelectByArity(name, len(tf.Args)); r != nil {
		return catalog.RoutineResultColumns(cat, r, alias, colAliases)
	}
	for _, r := range rs.LookupByName(name) {
		return catalog.RoutineResultColumns(cat, r, alias, colAliases)
	}
	return nil
}

// tableFuncBaseColumns dispatches on function name for tableFuncColumns,
// before any WITH ORDINALITY column is appended.
func tableFuncBaseColumns(tf *parser.TableFuncRef, alias string, colAliases []string) []catalog.Column {
	// Built-in table functions planned as optimizer.BuiltinSRFScan share
	// their column list with the planner (M0149-0016c).
	if bc, ok := catalog.LookupBuiltinSRFColumns(tf.Name); ok {
		return bc.Columns(alias, colAliases)
	}
	switch strings.ToLower(tf.Name) {
	case "pg_get_publication_tables":
		names := []string{"pubid", "relid", "attrs", "qual"}
		types := []string{"oid", "oid", "int2vector", "pg_node_tree"}
		for i := range names {
			if i < len(colAliases) && colAliases[i] != "" {
				names[i] = colAliases[i]
			}
		}
		cols := make([]catalog.Column, len(names))
		for i := range names {
			cols[i] = catalog.Column{Name: names[i], Type: catalog.Type{Name: types[i]}, Ordinal: i}
		}
		return cols
	case "pg_input_error_info":
		names := []string{"message", "detail", "hint", "sql_error_code"}
		for i := range names {
			if i < len(colAliases) && colAliases[i] != "" {
				names[i] = colAliases[i]
			}
		}
		cols := make([]catalog.Column, len(names))
		for i := range names {
			cols[i] = catalog.Column{Name: names[i], Type: catalog.Type{Name: "text"}, Ordinal: i}
		}
		return cols
	case "parse_ident":
		colName := alias
		if len(colAliases) > 0 && colAliases[0] != "" {
			colName = colAliases[0]
		}
		return []catalog.Column{{Name: colName, Type: catalog.Type{Name: "text[]"}, Ordinal: 0}}
	case "pg_partition_tree":
		// pg_partition_tree(regclass) → (relid, parentrelid, isleaf, level). M0097-0023.
		names := []string{"relid", "parentrelid", "isleaf", "level"}
		types := []string{"oid", "oid", "bool", "int4"}
		for i := range names {
			if i < len(colAliases) && colAliases[i] != "" {
				names[i] = colAliases[i]
			}
		}
		cols := make([]catalog.Column, len(names))
		for i := range names {
			cols[i] = catalog.Column{Name: names[i], Type: catalog.Type{Name: types[i]}, Ordinal: i}
		}
		return cols
	case "pg_partition_ancestors":
		// pg_partition_ancestors(regclass) → SETOF regclass, output column named "relid". M0097-0023.
		colName := "relid"
		if len(colAliases) > 0 && colAliases[0] != "" {
			colName = colAliases[0]
		}
		return []catalog.Column{{Name: colName, Type: catalog.Type{Name: "oid"}, Ordinal: 0}}
	case "pg_options_to_table":
		// pg_options_to_table(text[]) → (option_name text, option_value text).
		// Mirrors planPgOptionsToTable. DU-002 slice 17 (M0110-0001).
		names := []string{"option_name", "option_value"}
		for i := range names {
			if i < len(colAliases) && colAliases[i] != "" {
				names[i] = colAliases[i]
			}
		}
		cols := make([]catalog.Column, len(names))
		for i := range names {
			cols[i] = catalog.Column{Name: names[i], Type: catalog.Type{Name: "text"}, Ordinal: i}
		}
		return cols
	case "pg_get_sequence_data":
		// pg_get_sequence_data(regclass) → (last_value int8, is_called bool).
		// Mirrors planPgGetSequenceData; pg_dump's getSequences comma-joins it
		// with pg_catalog.pg_sequence. DU-002 slice 32 (M0110-0001).
		names := []string{"last_value", "is_called"}
		types := []string{"int8", "bool"}
		for i := range names {
			if i < len(colAliases) && colAliases[i] != "" {
				names[i] = colAliases[i]
			}
		}
		cols := make([]catalog.Column, len(names))
		for i := range names {
			cols[i] = catalog.Column{Name: names[i], Type: catalog.Type{Name: types[i]}, Ordinal: i}
		}
		return cols
	case "pg_backup_stop":
		// pg_backup_stop([wait_for_archive]) → (lsn pg_lsn, labelfile text,
		// spcmapfile text), its OUT parameters (pg_proc.dat). Mirrors the
		// planner's planRecordFuncScan arm. M0149-0021.
		names := []string{"lsn", "labelfile", "spcmapfile"}
		types := []string{"pg_lsn", "text", "text"}
		for i := range names {
			if i < len(colAliases) && colAliases[i] != "" {
				names[i] = colAliases[i]
			}
		}
		cols := make([]catalog.Column, len(names))
		for i := range names {
			cols[i] = catalog.Column{Name: names[i], Type: catalog.Type{Name: types[i]}, Ordinal: i}
		}
		return cols
	case "pg_create_physical_replication_slot", "pg_create_logical_replication_slot":
		// Both return one record of OUT parameters (slot_name name, lsn
		// pg_lsn) (pg_proc.dat). Mirrors the planner's planRecordFuncScan arm
		// (M0149-0060); without this a column reference such as
		// `SELECT lsn FROM pg_create_physical_replication_slot('s', true)`
		// failed to resolve. M0149-0078j.
		names := []string{"slot_name", "lsn"}
		types := []string{"name", "pg_lsn"}
		for i := range names {
			if i < len(colAliases) && colAliases[i] != "" {
				names[i] = colAliases[i]
			}
		}
		cols := make([]catalog.Column, len(names))
		for i := range names {
			cols[i] = catalog.Column{Name: names[i], Type: catalog.Type{Name: types[i]}, Ordinal: i}
		}
		return cols
	case "pg_control_system":
		// pg_control_system() → pg_control_version, catalog_version_no,
		// system_identifier, pg_control_last_modified. Mirrors
		// planPgControlRecord. M0095-0004b5.
		names := []string{"pg_control_version", "catalog_version_no", "system_identifier", "pg_control_last_modified"}
		types := []string{"int4", "int4", "int8", "timestamptz"}
		for i := range names {
			if i < len(colAliases) && colAliases[i] != "" {
				names[i] = colAliases[i]
			}
		}
		cols := make([]catalog.Column, len(names))
		for i := range names {
			cols[i] = catalog.Column{Name: names[i], Type: catalog.Type{Name: types[i]}, Ordinal: i}
		}
		return cols
	case "pg_control_checkpoint":
		// pg_control_checkpoint() → pg_controldata's checkpoint fields
		// (misc/pg_controldata.c). Mirrors planPgControlCheckpoint. M0149-0076.
		names := []string{"checkpoint_lsn", "redo_lsn", "redo_wal_file", "timeline_id",
			"prev_timeline_id", "full_page_writes", "next_xid", "next_oid", "next_multixact_id", "next_multi_offset",
			"oldest_xid", "oldest_xid_dbid", "oldest_active_xid", "oldest_multi_xid", "oldest_multi_dbid",
			"oldest_commit_ts_xid", "newest_commit_ts_xid", "checkpoint_time"}
		types := []string{"pg_lsn", "pg_lsn", "text", "int4", "int4", "bool", "text", "oid",
			"xid", "xid", "xid", "oid", "xid", "xid", "oid", "xid", "xid", "timestamptz"}
		for i := range names {
			if i < len(colAliases) && colAliases[i] != "" {
				names[i] = colAliases[i]
			}
		}
		cols := make([]catalog.Column, len(names))
		for i := range names {
			cols[i] = catalog.Column{Name: names[i], Type: catalog.Type{Name: types[i]}, Ordinal: i}
		}
		return cols
	case "pg_get_wal_summarizer_state":
		// pg_get_wal_summarizer_state() → (summarized_tli int8, summarized_lsn
		// pg_lsn, pending_lsn pg_lsn, summarizer_pid int4). Mirrors
		// planPgGetWalSummarizerState. M0122-0009 S4b.
		names := []string{"summarized_tli", "summarized_lsn", "pending_lsn", "summarizer_pid"}
		types := []string{"int8", "pg_lsn", "pg_lsn", "int4"}
		for i := range names {
			if i < len(colAliases) && colAliases[i] != "" {
				names[i] = colAliases[i]
			}
		}
		cols := make([]catalog.Column, len(names))
		for i := range names {
			cols[i] = catalog.Column{Name: names[i], Type: catalog.Type{Name: types[i]}, Ordinal: i}
		}
		return cols
	case "pg_available_wal_summaries":
		// pg_available_wal_summaries() → (tli int8, start_lsn pg_lsn, end_lsn
		// pg_lsn). Mirrors planPgAvailableWalSummaries; without this arm a
		// reference to one of its columns (ORDER BY start_lsn) failed with 42703.
		// M0122-0009 S4a.
		names := []string{"tli", "start_lsn", "end_lsn"}
		types := []string{"int8", "pg_lsn", "pg_lsn"}
		for i := range names {
			if i < len(colAliases) && colAliases[i] != "" {
				names[i] = colAliases[i]
			}
		}
		cols := make([]catalog.Column, len(names))
		for i := range names {
			cols[i] = catalog.Column{Name: names[i], Type: catalog.Type{Name: types[i]}, Ordinal: i}
		}
		return cols
	case "pg_wal_summary_contents":
		// pg_wal_summary_contents(tli, start_lsn, end_lsn) → (relfilenode oid,
		// reltablespace oid, reldatabase oid, relforknumber int2,
		// relblocknumber int8, is_limit_block bool). Mirrors
		// planPgWalSummaryContents. M0122-0009 S4a.
		names := []string{"relfilenode", "reltablespace", "reldatabase", "relforknumber", "relblocknumber", "is_limit_block"}
		types := []string{"oid", "oid", "oid", "int2", "int8", "bool"}
		for i := range names {
			if i < len(colAliases) && colAliases[i] != "" {
				names[i] = colAliases[i]
			}
		}
		cols := make([]catalog.Column, len(names))
		for i := range names {
			cols[i] = catalog.Column{Name: names[i], Type: catalog.Type{Name: types[i]}, Ordinal: i}
		}
		return cols
	case "pg_sequence_parameters":
		// pg_sequence_parameters(regclass) → (start_value int8, minimum_value
		// int8, maximum_value int8, increment int8, cycle_option bool,
		// cache_size int8, data_type oid). Mirrors planPgSequenceParameters.
		// PG oracle: postgres/src/backend/commands/sequence.c:1740
		// pg_sequence_parameters; pg_proc.dat:3426-3431. M0134-0069.
		names := []string{"start_value", "minimum_value", "maximum_value", "increment", "cycle_option", "cache_size", "data_type"}
		types := []string{"int8", "int8", "int8", "int8", "bool", "int8", "oid"}
		for i := range names {
			if i < len(colAliases) && colAliases[i] != "" {
				names[i] = colAliases[i]
			}
		}
		cols := make([]catalog.Column, len(names))
		for i := range names {
			cols[i] = catalog.Column{Name: names[i], Type: catalog.Type{Name: types[i]}, Ordinal: i}
		}
		return cols
	case "ts_token_type":
		// ts_token_type(parser_oid) → (tokid int4, alias text, description
		// text). Mirrors planTSTokenType; pg_dump's dumpTSConfig selects the
		// bare `alias` column from a correlated scalar subquery over this SRF.
		// DU-002 slice 446 (M0119-0004).
		names := []string{"tokid", "alias", "description"}
		types := []string{"int4", "text", "text"}
		for i := range names {
			if i < len(colAliases) && colAliases[i] != "" {
				names[i] = colAliases[i]
			}
		}
		cols := make([]catalog.Column, len(names))
		for i := range names {
			cols[i] = catalog.Column{Name: names[i], Type: catalog.Type{Name: types[i]}, Ordinal: i}
		}
		return cols
	case "verify_heapam":
		// verify_heapam(regclass, ...) → (blkno int8, offnum int8, attnum int4,
		// msg text). Mirrors planVerifyHeapam. M0110-0003.
		names := []string{"blkno", "offnum", "attnum", "msg"}
		types := []string{"int8", "int8", "int4", "text"}
		for i := range names {
			if i < len(colAliases) && colAliases[i] != "" {
				names[i] = colAliases[i]
			}
		}
		cols := make([]catalog.Column, len(names))
		for i := range names {
			cols[i] = catalog.Column{Name: names[i], Type: catalog.Type{Name: types[i]}, Ordinal: i}
		}
		return cols
	case "unnest":
		// unnest(arr1[, arr2, ...]) zips N arrays into N columns. Mirrors
		// planFromUnnest; the analyzer has no expression-type resolution
		// available yet at this point in scope-building (lookupTable runs
		// before the FROM scope exists), so element types fall back to
		// "text" rather than the array's real element type — sufficient
		// for column-name resolution (42703), imprecise for typing.
		n := len(tf.Args)
		if n == 0 {
			n = 1
		}
		cols := make([]catalog.Column, n)
		for i := 0; i < n; i++ {
			name := "unnest"
			if n == 1 {
				name = alias
			}
			if i < len(colAliases) && colAliases[i] != "" {
				name = colAliases[i]
			}
			cols[i] = catalog.Column{Name: name, Type: catalog.Type{Name: "text"}, Ordinal: i}
		}
		return cols
	case "regexp_matches":
		// regexp_matches(string, pattern[, flags]) → single text[] column.
		// Mirrors planFromRegexpMatches. M0122-0004 WITH-ORDINALITY fix.
		colName := alias
		if len(colAliases) > 0 && colAliases[0] != "" {
			colName = colAliases[0]
		}
		return []catalog.Column{{Name: colName, Type: catalog.Type{Name: "text[]"}, Ordinal: 0}}
	default:
		// generate_series and unknown SRFs: 1 int8 column named after
		// the alias. Preserves pre-M0103-0008 behaviour.
		colName := alias
		if len(colAliases) > 0 && colAliases[0] != "" {
			colName = colAliases[0]
		}
		return []catalog.Column{{Name: colName, Type: catalog.Type{Name: "int8"}, Ordinal: 0}}
	}
}

// compositeFuncColumns returns the composite return-column shape for a
// SRF that is known to expand into multiple columns via `(srf(...)).*`
// in target-list position. Returns nil for SRFs without a composite
// return type (the caller falls back to the generic analyzeExpr path).
// Mirrors planner.projectSetCompositeSchema so the analyzer's
// derived-subquery synthesis sees the same columns the planner will
// produce at execution time. M0103-0008 rung 7.
func compositeFuncColumns(funcName string) []catalog.Column {
	switch strings.ToLower(funcName) {
	case "pg_get_publication_tables":
		return []catalog.Column{
			{Name: "pubid", Type: catalog.Type{Name: "oid"}, Ordinal: 0},
			{Name: "relid", Type: catalog.Type{Name: "oid"}, Ordinal: 1},
			{Name: "attrs", Type: catalog.Type{Name: "int2vector"}, Ordinal: 2},
			{Name: "qual", Type: catalog.Type{Name: "pg_node_tree"}, Ordinal: 3},
		}
	}
	return nil
}

// resolveTable is the scope-aware variant of lookupTable used by
// FROM-clause resolution. It walks the scope chain head-first
// looking for a matching CTE name (so an inner WITH shadows an
// outer one), and only falls through to the catalog when no CTE
// matches. Schema-qualified names (`pg_catalog.foo`) bypass CTE
// resolution since CTE names are unschemed in upstream.
//
// Used only by buildSelectScope. Target-relation paths (INSERT INTO
// / UPDATE / DELETE FROM) keep using lookupTable directly so that
// `INSERT INTO cte_name VALUES ...` continues to error on the
// non-existent base relation rather than mistakenly aliasing the
// CTE — Stage A scope explicitly forbids data-modifying CTE chains.
func resolveTable(ctx *scope, rv parser.RangeVar) (*catalog.Table, error) {
	if rv.Subquery == nil && rv.Schema == "" && rv.Name != "" {
		for s := ctx; s != nil; s = s.parent {
			if s.ctes == nil {
				continue
			}
			if tbl, ok := s.ctes[strings.ToLower(rv.Name)]; ok {
				// CTE found — clone with the alias from the FROM
				// reference (or fall back to the CTE name) so the
				// scopeRel carries the right alias for column
				// qualification (`alias.col` lookups).
				cp := *tbl
				if rv.Alias == "" {
					cp.Name = tbl.Name
				}
				return &cp, nil
			}
		}
	}
	return lookupTable(ctx.cat, rv)
}

// analyzeWith populates ctx.ctes from a WITH clause. Each CTE's
// inner SELECT is recursively analyzed under ctx so a later CTE
// in the same list can reference an earlier one (left-to-right
// visibility, matching PostgreSQL). The synthetic *catalog.Table
// for each CTE mirrors synthesizeSubqueryTable's column-naming
// chain — explicit alias → derived name → `?column?N` — overridden
// by the optional `(col, ...)` alias list when present.
//
// Stage A restrictions enforced here:
//   - WITH RECURSIVE → analyzed with the CTE self-reference allowed
//     (planner enforces UNION ALL requirement).
//   - Duplicate CTE name within the same WITH list → 42710.
//   - Column-alias arity mismatch → 42P10 (invalid_column_reference).

// analyzeRecursiveCTE analyzes a WITH RECURSIVE CTE body. It analyzes
// the anchor (left side of UNION ALL) first to determine the output
// columns, registers the CTE in the scope, then analyzes the recursive
// member (right side) with the CTE self-reference visible.
func analyzeRecursiveCTE(cte *parser.CommonTableExpr, ctx *scope) error {
	// PostgreSQL rejects DML inside a WITH RECURSIVE body with
	// "recursive query must not contain data-modifying statements" (42P19).
	if cte.DMLBody != nil {
		return analyzeError(cte.Pos(), "42P19",
			fmt.Sprintf("recursive query %q must not contain data-modifying statements", cte.Name))
	}
	body := cte.Query
	// PostgreSQL allows both UNION and UNION ALL for recursive CTEs.
	// Only fall back to the non-recursive path when there is no set operation
	// (body.SetOp == nil) or the set operation is not UNION-family (Intersect/Except).
	if body.SetOp == nil || body.SetOp.Type != parser.SetOpUnion {
		// No recursive self-join — just analyse the body as a
		// regular CTE.
		if err := analyzeSelectWithParent(body, ctx.cat, ctx); err != nil {
			return err
		}
		return registerAnalyzedCTE(cte, ctx)
	}

	// Analyze the anchor (left side) without the CTE in scope.
	saved := body.SetOp
	body.SetOp = nil
	if err := analyzeSelectWithParent(body, ctx.cat, ctx); err != nil {
		body.SetOp = saved
		return err
	}
	body.SetOp = saved

	// Build columns from the anchor's target list. The anchor is the leftmost
	// branch, which is below the grouping node when the body was written
	// `((SELECT …) UNION ALL …)`. M0125-0020.
	anchor := setOpLeftmostBranch(body)
	innerCtx := &scope{cat: ctx.cat, parent: ctx}
	var rels []scopeRel
	if len(anchor.From) > 0 || len(anchor.FromExprs) > 0 {
		var err error
		rels, err = buildSelectScopeIn(anchor, innerCtx)
		if err != nil {
			return err
		}
		innerCtx.rels = rels
	}
	var cols []catalog.Column
	if len(anchor.Targets) == 0 && len(anchor.ValuesRows) > 0 {
		// VALUES anchor (e.g. VALUES (1) UNION ALL SELECT n+1 ...): no Targets,
		// so infer columns from the first row. Names are "column1", "column2", ...
		// and types are "unknown" (the planner resolves exact types). M0097-0062.
		nCols := len(anchor.ValuesRows[0])
		cols = make([]catalog.Column, nCols)
		for i := 0; i < nCols; i++ {
			cols[i] = catalog.Column{Name: fmt.Sprintf("column%d", i+1), Type: catalog.Type{Name: "unknown"}, Ordinal: i}
		}
	} else {
		cols = make([]catalog.Column, 0, len(anchor.Targets))
		for _, tgt := range anchor.Targets {
			// A top-level `*` / `t.*` must be expanded to concrete columns —
			// analyzeExpr rejects a bare StarExpr. Mirrors registerAnalyzedCTE.
			if star, ok := tgt.Expr.(*parser.StarExpr); ok {
				cols = append(cols, expandInnerStarColumns(star, innerCtx)...)
				continue
			}
			name := tgt.Alias
			if name == "" {
				name = deriveAnalyzerTargetName(tgt.Expr)
			}
			if name == "" {
				name = fmt.Sprintf("?column?%d", len(cols)+1)
			}
			typ, err := analyzeExpr(tgt.Expr, innerCtx)
			if err != nil {
				return err
			}
			cols = append(cols, catalog.Column{Name: name, Type: typ, Ordinal: len(cols)})
		}
	}
	// Apply explicit column alias list (the `(col, ...)` after the CTE name),
	// matching what registerAnalyzedCTE does for non-recursive CTEs.
	// Without this, `WITH RECURSIVE t(n) AS (SELECT 1 UNION ALL ...)` registers
	// the CTE with column name "?column?1" instead of "n", causing the recursive
	// member to fail with "column n does not exist".
	if len(cte.Columns) > 0 {
		// PG (parse_cte.c analyzeCTE): the alias list must be empty or no
		// LONGER than the output column set; a SHORTER list is allowed and the
		// trailing columns keep their query-derived names. Only over-aliasing
		// is the 42P10 error.
		if len(cte.Columns) > len(cols) {
			return analyzeError(cte.Pos(), "42P10",
				fmt.Sprintf("CTE %q has %d column aliases but inner query produces %d columns", cte.Name, len(cte.Columns), len(cols)))
		}
		for i, alias := range cte.Columns {
			cols[i].Name = alias
		}
	}
	colAliases := make([]string, len(cols))
	for i, c := range cols {
		colAliases[i] = c.Name
	}
	ctx.ctes[strings.ToLower(cte.Name)] = &catalog.Table{
		Name:              cte.Name,
		Columns:           cols,
		Virtual:           true,
		ViewColumnAliases: colAliases,
	}

	// Analyze the recursive member (right side) with the CTE visible.
	if err := analyzeSelectWithParent(body.SetOp.Right, ctx.cat, ctx); err != nil {
		return err
	}
	return nil
}

// analyzeWith registers a WITH list in ctx. stmtRoot says whether the
// clause belongs to the statement being analyzed rather than to a nested
// query level; only a root WITH may contain a data-modifying CTE (see the
// dataModifyingCTENotTopLevel check below). M0125-0051.
func analyzeWith(with *parser.WithClause, ctx *scope, stmtRoot bool) error {
	if with == nil {
		return nil
	}
	if ctx.ctes == nil {
		ctx.ctes = make(map[string]*catalog.Table, len(with.CTEs))
	}
	for _, cte := range with.CTEs {
		nameKey := strings.ToLower(cte.Name)
		if _, exists := ctx.ctes[nameKey]; exists {
			return analyzeError(cte.Pos(), "42710", fmt.Sprintf("duplicate CTE name %q", cte.Name))
		}

		if with.Recursive {
			// For WITH RECURSIVE, the CTE body must be UNION ALL.
			// Register the CTE name before analyzing so the
			// recursive member's self-reference resolves.
			if err := analyzeRecursiveCTE(cte, ctx); err != nil {
				return err
			}
			continue
		}

		if cte.DMLBody != nil {
			if !stmtRoot {
				// PG disallows a data-modifying WITH anywhere but the top
				// level of a query "because it's not clear when such a
				// modification should be executed"
				// (postgres/src/backend/parser/parse_cte.c:330-337,
				// ERRCODE_FEATURE_NOT_SUPPORTED). goopg used to EXECUTE
				// these: `SELECT v FROM (WITH x AS (INSERT … RETURNING a)
				// SELECT a AS v FROM x) s` inserted a row and returned it.
				// M0125-0051.
				return analyzeError(cte.Pos(), "0A000",
					"WITH clause containing a data-modifying statement must be at the top level")
			}
			// Data-modifying CTE (INSERT/UPDATE/DELETE/MERGE).
			// Analysis is handled by the DML-specific planner when
			// the CTE is planned; register with an empty table so
			// the outer query knows the name exists. IsDMLCTE lets
			// resolveColumnRefTypeAt accept any column ref on this
			// table without strict validation.
			if ctx.ctes == nil {
				ctx.ctes = make(map[string]*catalog.Table)
			}
			ctx.ctes[strings.ToLower(cte.Name)] = &catalog.Table{Name: cte.Name, IsDMLCTE: true}
			continue
		}

		// Recurse into the CTE's inner SELECT under the current
		// scope so an earlier CTE in the same WITH list is
		// visible to a later one. The inner SELECT can also have
		// its own nested WITH (left-recursive call into
		// analyzeSelectWithParent which calls analyzeWith again).
		if err := analyzeSelectWithParent(cte.Query, ctx.cat, ctx); err != nil {
			return err
		}
		if err := registerAnalyzedCTE(cte, ctx); err != nil {
			return err
		}
	}
	return nil
}

func registerAnalyzedCTE(cte *parser.CommonTableExpr, ctx *scope) error {
	innerCtx := &scope{cat: ctx.cat, parent: ctx}
	// If the CTE body has its own WITH clause, register those inner
	// CTEs in innerCtx so they are visible when resolving the body's
	// FROM clause below. Without this, `WITH w6 AS (WITH w8 AS
	// (SELECT 1) SELECT * FROM w8)` fails because w8 is not in scope
	// when registerAnalyzedCTE tries to resolve FROM w8.
	// A grouping node carries no target list of its own — the CTE's columns
	// come from the leftmost branch below it. M0125-0020.
	src := setOpLeftmostBranch(cte.Query)
	if src.With != nil {
		// A WITH inside a CTE body is a nested query level: PG rejects a
		// data-modifying CTE declared there. M0125-0051.
		if err := analyzeWith(src.With, innerCtx, false); err != nil {
			return err
		}
	}
	if len(src.From) > 0 || len(src.FromExprs) > 0 {
		rels, err := buildSelectScopeIn(src, innerCtx)
		if err != nil {
			return err
		}
		innerCtx.rels = rels
	}
	innerCols := make([]catalog.Column, 0, len(src.Targets))
	if len(src.Targets) == 0 && len(src.ValuesRows) > 0 {
		// VALUES-list CTE body (e.g. `cte (a, b) AS (VALUES (1,'x'),
		// (2,'y'))`): there are no Targets, so the column count comes
		// from the first VALUES row. Default names are "column1",
		// "column2", … and types are "unknown" (the planner resolves
		// exact types from the row literals). This mirrors the VALUES
		// anchor handling in analyzeRecursiveCTE — keep the two in sync.
		// pg_amcheck's database-resolution query relies on this shape
		// (`include_raw (pattern_id, rgx) AS (VALUES (0,'^(x)$'), …)`).
		// M0110-0003 / AC-002.
		nCols := len(src.ValuesRows[0])
		for i := 0; i < nCols; i++ {
			innerCols = append(innerCols, catalog.Column{Name: fmt.Sprintf("column%d", i+1), Type: catalog.Type{Name: "unknown"}, Ordinal: i})
		}
	} else {
		for _, tgt := range src.Targets {
			// A top-level `*` / `t.*` in the CTE body must materialise into
			// the inner scope's concrete columns — analyzeExpr rejects a
			// bare StarExpr ("'*' is not allowed here"). Mirrors
			// synthesizeSubqueryTable's derived-table star handling; keep
			// the two in sync. M0097-0003.
			if star, ok := tgt.Expr.(*parser.StarExpr); ok {
				innerCols = append(innerCols, expandInnerStarColumns(star, innerCtx)...)
				continue
			}
			name := tgt.Alias
			if name == "" {
				name = deriveAnalyzerTargetName(tgt.Expr)
			}
			if name == "" {
				name = fmt.Sprintf("?column?%d", len(innerCols)+1)
			}
			typ, err := analyzeExpr(tgt.Expr, innerCtx)
			if err != nil {
				return err
			}
			innerCols = append(innerCols, catalog.Column{Name: name, Type: typ})
		}
	}
	if len(cte.Columns) > 0 {
		// PG (parse_cte.c analyzeCTE): a column-alias list shorter than the
		// inner query's output is allowed — the extra trailing columns keep
		// their query names. Only over-aliasing is the 42P10 error. pg_amcheck
		// relies on this for its `exclude_raw (pattern_id, rgx) AS (SELECT
		// NULL, NULL, NULL WHERE false)` empty-pattern CTE (AC-002).
		if len(cte.Columns) > len(innerCols) {
			return analyzeError(cte.Pos(), "42P10",
				fmt.Sprintf("CTE %q has %d column aliases but inner query produces %d columns", cte.Name, len(cte.Columns), len(innerCols)))
		}
		for i, alias := range cte.Columns {
			innerCols[i].Name = alias
		}
	}
	ctx.ctes[strings.ToLower(cte.Name)] = &catalog.Table{Name: cte.Name, Columns: innerCols}
	return nil
}

// buildSelectScopeIn is the scope-aware variant of buildSelectScope
// — used by analyzeWith when validating an inner CTE body's column
// types. Resolves FROM-clause range-vars through the supplied
// scope (so a CTE body can reference an earlier sibling CTE).
func buildSelectScopeIn(s *parser.SelectStmt, ctx *scope) ([]scopeRel, error) {
	if len(s.FromExprs) == 0 {
		rels := make([]scopeRel, 0, len(s.From))
		for _, rv := range s.From {
			tbl, err := resolveTable(ctx, rv)
			if err != nil {
				return nil, err
			}
			// M0097-0058: apply column alias renaming from
			// FROM tbl alias (col1, col2, ...) so that the
			// analyzer scope uses the aliased names. Without
			// this, resolving `alias.col1` fails with "column
			// does not exist" because the scope still has the
			// original catalog column names.
			tbl = applyRangeVarColumnAliases(rv, tbl)
			rels = append(rels, scopeRel{table: tbl, alias: rv.Alias})
		}
		return rels, nil
	}
	rels := make([]scopeRel, 0, len(s.From))
	for _, item := range s.FromExprs {
		var tbl *catalog.Table
		var err error
		if item.Base.Subquery != nil {
			// Derived-table base item: pass accumulated left-side rels as
			// lateral outer scope so the inner SELECT can resolve correlated
			// references to earlier FROM items AND to outer-query columns
			// (via ctx.parent). This mirrors the JOIN lateral path below and
			// fixes cases like:
			//   FROM (VALUES(1)) AS x, (SELECT … OFFSET s-1) AS y
			// where s is a column from an enclosing query. M0097-0065.
			lateralCtx := &scope{parent: ctx, cat: ctx.cat, rels: append([]scopeRel(nil), rels...)}
			tbl, err = synthesizeSubqueryTable(ctx.cat, item.Base, lateralCtx)
		} else {
			tbl, err = resolveTable(ctx, item.Base)
		}
		if err != nil {
			return nil, err
		}
		tbl = applyRangeVarColumnAliases(item.Base, tbl)
		first := len(rels)
		if item.Base.GroupedJoinUnaliased {
			groupedRels, err := buildSelectScopeIn(item.Base.Subquery, &scope{parent: ctx, cat: ctx.cat})
			if err != nil {
				return nil, err
			}
			rels = append(rels, groupedRels...)
		} else {
			rels = append(rels, scopeRel{table: tbl, alias: item.Base.Alias})
		}
		for _, j := range item.Joins {
			if err := checkLateralJoinTypeRefs(j, rels); err != nil {
				return nil, err
			}
			var rt *catalog.Table
			if j.Right.Subquery != nil {
				// LATERAL subquery in a JOIN: pass the accumulated left-side
				// relations as the outer scope so the inner SELECT can
				// resolve correlated references like t1.col where t1 is the
				// left side of the JOIN. M0097-0064.
				lateralRels := make([]scopeRel, 0)
				if j.Right.Lateral {
					lateralRels = append(lateralRels, rels...)
				}
				lateralCtx := &scope{parent: ctx, cat: ctx.cat, rels: lateralRels}
				rt, err = synthesizeSubqueryTable(ctx.cat, j.Right, lateralCtx)
			} else {
				rt, err = resolveTable(ctx, j.Right)
			}
			if err != nil {
				return nil, err
			}
			right, err := groupedJoinRels(j.Right, ctx)
			if err != nil {
				return nil, err
			}
			if len(right) == 0 {
				right = []scopeRel{{table: applyRangeVarColumnAliases(j.Right, rt), alias: j.Right.Alias}}
			}
			if rels, err = joinRels(j, rels, first, right); err != nil {
				return nil, err
			}
		}
	}
	return rels, nil
}

// joinsMergeColumns reports a USING or NATURAL join inside a parenthesized
// join. SELECT * leaves out the merged columns of its right sides, so their
// values cannot be read from it.
func joinsMergeColumns(rv parser.RangeVar) bool {
	for _, item := range rv.Subquery.FromExprs {
		if item.Base.GroupedJoinUnaliased && joinsMergeColumns(item.Base) {
			return true
		}
		for _, j := range item.Joins {
			if j.Natural || len(j.Using) > 0 || j.Right.GroupedJoinUnaliased && joinsMergeColumns(j.Right) {
				return true
			}
		}
	}
	return false
}

// groupedJoinRels lists the tables of a parenthesized join without alias, in
// the order in which SELECT * returns their columns, or nil if rv is something
// else or merges columns.
func groupedJoinRels(rv parser.RangeVar, ctx *scope) ([]scopeRel, error) {
	if !rv.GroupedJoinUnaliased || joinsMergeColumns(rv) {
		return nil, nil
	}
	return buildSelectScopeIn(rv.Subquery, &scope{parent: ctx, cat: ctx.cat})
}

// GroupedJoinRelations is groupedJoinRels for the planner, whose statement has
// these CTEs.
func GroupedJoinRelations(rv parser.RangeVar, cat catalog.Catalog, ctes map[string]*catalog.Table) ([]OuterRelation, error) {
	return outerRelations(groupedJoinRels(rv, &scope{parent: outerScopeOf(cat), cat: cat, ctes: ctes}))
}

// SelectRelations lists the relations in FROM of s, a subquery in a statement
// that has these CTEs.
func SelectRelations(s *parser.SelectStmt, cat catalog.Catalog, ctes map[string]*catalog.Table) ([]OuterRelation, error) {
	return outerRelations(buildSelectScopeIn(s, &scope{parent: &scope{parent: outerScopeOf(cat), cat: cat, ctes: ctes}, cat: cat}))
}

func outerRelations(rels []scopeRel, err error) ([]OuterRelation, error) {
	if err != nil {
		return nil, err
	}
	out := make([]OuterRelation, len(rels))
	for i, r := range rels {
		out[i] = OuterRelation{Table: r.table, Alias: r.alias}
	}
	return out, nil
}

// checkLateralJoinTypeRefs rejects a reference from the right side of a RIGHT
// or FULL join to the join's left side — upstream's check_lateral_ref_ok
// (parse_relation.c). transformFromClauseItem (parse_clause.c) transforms
// a JOIN's right input with the left namespace marked p_lateral_only, and
// p_lateral_ok only when the join type is INNER or LEFT: SQL:2008 keeps the
// left table in scope but makes reaching it from a RIGHT/FULL right side an
// error rather than an invisible item.
//
// goopg checks the arguments of a table function on the right side — a
// function in FROM is implicitly LATERAL. Without the check such a reference
// reached the executor, where `int4_tbl a RIGHT JOIN LATERAL
// generate_series(0, a.f1)` ran the series up to 2^31 and wedged the regress
// suite's join case (AI-20261212-002211-001).
//
// A LATERAL sub-SELECT on the right side is not checked yet (deferral ledger,
// 2026-12-12): its body can shadow the left names, so the check belongs in
// sub-select column resolution.
func checkLateralJoinTypeRefs(j parser.JoinExpr, left []scopeRel) error {
	if j.Type != parser.JoinRight && j.Type != parser.JoinFull {
		return nil
	}
	tf := j.Right.TableFunc
	if tf == nil || len(left) == 0 {
		return nil
	}
	args := append([]parser.Expr(nil), tf.Args...)
	for _, rf := range tf.RowsFuncs {
		args = append(args, rf.Args...)
	}
	var found *AnalyzeError
	visit := func(cr *parser.ColumnRef) {
		if found != nil {
			return
		}
		for _, rel := range left {
			if rel.table == nil {
				continue
			}
			hit := false
			if cr.Table != "" {
				hit = scopeRelMatches(rel, cr.Table, cr.Schema)
			} else {
				for _, c := range rel.table.Columns {
					if strings.EqualFold(c.Name, cr.Column) {
						hit = true
						break
					}
				}
			}
			if hit {
				refname := rel.alias
				if refname == "" {
					refname = rel.table.Name
				}
				found = &AnalyzeError{Pos: cr.Pos(), Code: "42P10",
					Message: fmt.Sprintf("invalid reference to FROM-clause entry for table %q", refname),
					Detail:  "The combining JOIN type must be INNER or LEFT for a LATERAL reference."}
				return
			}
		}
	}
	for _, a := range args {
		visitColumnRefsOutsideSubqueries(reflect.ValueOf(a), visit, 0)
		if found != nil {
			return found
		}
	}
	return nil
}

// visitColumnRefsOutsideSubqueries calls visit on every *parser.ColumnRef
// reachable from v through exported fields, not descending into nested
// SELECTs (their own FROM lists can shadow outer names).
func visitColumnRefsOutsideSubqueries(v reflect.Value, visit func(*parser.ColumnRef), depth int) {
	if depth > 64 || !v.IsValid() {
		return
	}
	switch v.Kind() {
	case reflect.Interface:
		if !v.IsNil() {
			visitColumnRefsOutsideSubqueries(v.Elem(), visit, depth+1)
		}
	case reflect.Ptr:
		if v.IsNil() || !v.CanInterface() {
			return
		}
		switch x := v.Interface().(type) {
		case *parser.ColumnRef:
			visit(x)
			return
		case *parser.SelectStmt:
			return
		}
		visitColumnRefsOutsideSubqueries(v.Elem(), visit, depth+1)
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			if f := v.Field(i); f.CanInterface() {
				visitColumnRefsOutsideSubqueries(f, visit, depth+1)
			}
		}
	case reflect.Slice, reflect.Array:
		for i := 0; i < v.Len(); i++ {
			visitColumnRefsOutsideSubqueries(v.Index(i), visit, depth+1)
		}
	}
}

// applyRangeVarColumnAliases returns a shallow copy of tbl with
// column names replaced by the alias list from rv.Columns, or
// tbl itself when rv.Columns is empty or the table came from a
// subquery (subqueries handle their own renaming). M0097-0058.
func applyRangeVarColumnAliases(rv parser.RangeVar, tbl *catalog.Table) *catalog.Table {
	if len(rv.Columns) == 0 || rv.Subquery != nil {
		return tbl
	}
	cp := *tbl
	cols := make([]catalog.Column, len(tbl.Columns))
	copy(cols, tbl.Columns)
	for i, alias := range rv.Columns {
		if i < len(cols) {
			cols[i].Name = alias
		}
	}
	cp.Columns = cols
	return &cp
}

// synthesizeSubqueryTable analyzes a derived table — the
// `(SELECT …) AS alias` form parsed into rv.Subquery — and
// builds an in-memory *catalog.Table whose columns mirror the
// inner SELECT's target list. The table is alias-named so name
// resolution in the outer query treats `alias.col` correctly,
// and lives only for the duration of analysis (never registered
// in the catalog).
//
// Column naming follows upstream's `transformTargetEntry`
// fallback chain: explicit `AS alias` first, then derived names
// (bare ColumnRef → column name; FuncCall → function name);
// otherwise `?column?N`. Types come from analyzeExpr against an
// inner scope built from the subquery's own FROM clause.
//
// v0 does not support full LATERAL analysis, but accepts the LATERAL
// keyword and falls back to a null-typed table when the inner subquery
// references outer-scope columns (correlated lateral reference). The
// fallback is safe for vacuumdb's CROSS JOIN LATERAL use case where the
// produced column (inherited) is never referenced in the WHERE clause
// for basic vacuum runs. See docs/design/0003-0014-derived-tables.md.
// expandInnerStarColumns materialises a target-list StarExpr into the
// concrete column list of an inner SELECT's FROM scope. The analyzer uses
// this when synthesising the columns of a derived relation — a derived
// table (subquery) or a CTE body — where a top-level `*` must become real
// columns rather than be type-checked as a scalar (analyzeExpr rejects a
// bare StarExpr). An unqualified `*` expands every in-scope relation; a
// qualified `t.*` expands only the matching relation. M0097-0003.
func expandInnerStarColumns(star *parser.StarExpr, innerCtx *scope) []catalog.Column {
	if innerCtx == nil {
		return nil
	}
	qualified := star.Table != "" || star.Schema != ""
	var cols []catalog.Column
	for i := 0; i < len(innerCtx.rels); i++ {
		rel := innerCtx.rels[i]
		if qualified && !scopeRelMatches(rel, star.Table, star.Schema) {
			continue
		}
		if rel.joined != nil && !qualified && !star.OldJoinOrder() {
			for _, c := range rel.joined.cols {
				col := innerCtx.rels[i+c.Rel].table.Columns[c.Col]
				cols = append(cols, catalog.Column{Name: col.Name, Type: col.Type})
			}
			i += rel.joined.n - 1
			continue
		}
		for _, col := range rel.table.Columns {
			cols = append(cols, catalog.Column{Name: col.Name, Type: col.Type})
		}
	}
	return cols
}

func synthesizeSubqueryTable(cat catalog.Catalog, rv parser.RangeVar, outerCtx *scope) (*catalog.Table, error) {
	// The output column names come from the LEFTMOST branch, which is not
	// rv.Subquery itself when that is a grouping node. M0125-0020.
	src := setOpLeftmostBranch(rv.Subquery)
	// VALUES subquery: FROM (VALUES (r1), ...) AS t(c1, c2).
	// The inner SelectStmt has no Targets; build the column list from the
	// explicit alias list (rv.Columns) or synthetic names. M0097-0003.
	if len(src.ValuesRows) > 0 {
		nCols := len(src.ValuesRows[0])
		cols := make([]catalog.Column, nCols)
		for i := 0; i < nCols; i++ {
			name := fmt.Sprintf("column%d", i+1)
			if i < len(rv.Columns) && rv.Columns[i] != "" {
				name = rv.Columns[i]
			}
			// Use "unknown" so that numeric/arithmetic operations on VALUES
			// columns pass type checking (isNumericLike("unknown") = true). M0097-0003.
			cols[i] = catalog.Column{Name: name, Type: catalog.Type{Name: "unknown"}}
		}
		return &catalog.Table{Name: rv.Alias, Columns: cols}, nil
	}
	// LATERAL subquery analysis: pass outerCtx as the lexical-scope parent so
	// the inner SELECT can resolve correlated references to outer FROM-clause
	// columns (e.g. t1.tenthous when t1 is the left side of a JOIN LATERAL).
	// M0097-0064.
	if err := analyzeSelectWithParent(rv.Subquery, cat, outerCtx); err != nil {
		return nil, err
	}
	innerCtx := &scope{cat: cat, parent: outerCtx}
	// When the subquery has a WITH clause, register the CTEs in innerCtx so
	// that buildSelectScopeIn can find CTE-named tables via resolveTable
	// (which walks the scope chain). buildSelectScope uses lookupTable which
	// is catalog-only and silently drops CTE names. M0097-0098.
	if src.With != nil {
		// Best-effort registration (the inner SELECT was already analyzed
		// above, which is where a real error surfaces), so the error is
		// still discarded here — but the WITH is a nested level, so pass
		// stmtRoot=false. M0125-0051.
		_ = analyzeWith(src.With, innerCtx, false)
	}
	if len(src.From) > 0 || len(src.FromExprs) > 0 {
		rels, err := buildSelectScopeIn(src, innerCtx)
		if err != nil {
			return nil, err
		}
		innerCtx.rels = rels
	}
	cols := make([]catalog.Column, 0, len(src.Targets))
	for _, tgt := range src.Targets {
		// Star expression in inner SELECT (e.g. TABLE tablename → SELECT * FROM tablename).
		// Expand to all columns from the inner scope. M0097-0003.
		if star, ok := tgt.Expr.(*parser.StarExpr); ok {
			cols = append(cols, expandInnerStarColumns(star, innerCtx)...)
			continue
		}
		// `(srf(...)).*` inside a derived subquery — expand to the SRF's
		// composite columns so outer-scope references resolve. Mirrors
		// the planner's ProjectSet lowering
		// (planner.projectSetCompositeSchema). Currently only
		// pg_get_publication_tables is recognised as composite; other
		// IndirectionStar sources fall through to the generic
		// analyzeExpr path. M0103-0008 rung 7.
		if is, ok := tgt.Expr.(*parser.IndirectionStar); ok {
			if fc, ok2 := is.Source.(*parser.FuncCall); ok2 {
				if comp := compositeFuncColumns(fc.Name.Name); comp != nil {
					for _, c := range comp {
						cols = append(cols, catalog.Column{Name: c.Name, Type: c.Type})
					}
					continue
				}
			}
		}
		name := tgt.Alias
		if name == "" {
			name = deriveAnalyzerTargetName(tgt.Expr)
		}
		if name == "" {
			name = fmt.Sprintf("?column?%d", len(cols)+1)
		}
		typ, err := analyzeExpr(tgt.Expr, innerCtx)
		if err != nil {
			return nil, err
		}
		cols = append(cols, catalog.Column{Name: name, Type: typ})
	}
	// Validate and apply explicit column aliases (rv.Columns). M0097-0003.
	// PG raises only when MORE aliases are given than the subquery has
	// columns; a shorter list renames the leading columns and the rest keep
	// their own names (buildRelationAliases, parse_relation.c). M0146-0028g.
	if len(rv.Columns) > 0 {
		if len(rv.Columns) > len(cols) {
			// ERRCODE_INVALID_COLUMN_REFERENCE, raised with no error
			// position (buildRelationAliases).
			return nil, analyzeError(0, "42P10",
				fmt.Sprintf("table %q has %d columns available but %d columns specified",
					rv.Alias, len(cols), len(rv.Columns)))
		}
		for i := range rv.Columns {
			cols[i].Name = rv.Columns[i]
		}
	}
	return &catalog.Table{Name: rv.Alias, Columns: cols}, nil
}

// setOpLeftmostBranch returns the SelectStmt that actually carries a query's
// target list. A grouping node — the node built for `( … ) UNION …`, holding
// the parenthesised branch in SetOpOperand — has no Targets / From of its own,
// so every caller that names a query's output columns must descend past it.
// PostgreSQL names a set operation's columns after its LEFTMOST branch
// (transformSetOperationStmt, postgres/src/backend/parser/analyze.c), which is
// exactly what this walk reaches. M0125-0020.
func setOpLeftmostBranch(s *parser.SelectStmt) *parser.SelectStmt {
	for s != nil && s.SetOpOperand != nil {
		s = s.SetOpOperand
	}
	return s
}

// deriveAnalyzerTargetName mirrors executor.deriveTargetName for
// the analyzer's synthetic-table flow. Bare ColumnRef returns
// its column name; FuncCall returns its lower-cased function
// name; everything else returns the empty string and the
// caller falls back to `?column?N`.
func deriveAnalyzerTargetName(e parser.Expr) string {
	switch x := e.(type) {
	case *parser.ColumnRef:
		return x.Column
	case *parser.FuncCall:
		if x.Operator != nil {
			return ""
		}
		return strings.ToLower(x.Name.Name)
	}
	return ""
}

func buildSelectScope(s *parser.SelectStmt, cat catalog.Catalog) ([]scopeRel, error) {
	if len(s.FromExprs) == 0 {
		rels := make([]scopeRel, 0, len(s.From))
		for _, rv := range s.From {
			tbl, err := lookupTable(cat, rv)
			if err != nil {
				return nil, err
			}
			rels = append(rels, scopeRel{table: tbl, alias: rv.Alias})
		}
		return rels, nil
	}
	rels := make([]scopeRel, 0, len(s.From))
	for _, item := range s.FromExprs {
		tbl, err := lookupTable(cat, item.Base)
		if err != nil {
			return nil, err
		}
		rels = append(rels, scopeRel{table: tbl, alias: item.Base.Alias})
		for _, j := range item.Joins {
			rt, err := lookupTable(cat, j.Right)
			if err != nil {
				return nil, err
			}
			rels = append(rels, scopeRel{table: rt, alias: j.Right.Alias, usingHidden: j.Using})
		}
	}
	return rels, nil
}

func lookupColumn(tbl *catalog.Table, name string) (*catalog.Column, bool) {
	for i := range tbl.Columns {
		if strings.EqualFold(tbl.Columns[i].Name, name) {
			return &tbl.Columns[i], true
		}
	}
	return nil, false
}

func resolveInsertTargetColumns(tbl *catalog.Table, cat catalog.Catalog, s *parser.InsertStmt) ([]catalog.Column, error) {
	if len(s.Columns) == 0 {
		// M0134-0187: the implicit target-column list includes GENERATED
		// ALWAYS AS … STORED columns, matching planInsert/
		// rewriteInsertDefaultMarkers's colIndex for this same (VALUES-row)
		// form — this function is only reached for that form, since
		// analyzeInsert returns early for s.Select != nil before calling it.
		// A generated column's cell is guaranteed by that point to be a
		// harmless DEFAULT-derived value (NULL or resolved DefaultExpr);
		// rewriteInsertDefaultMarkers already rejected any row supplying a
		// real value for one before the analyzer ever ran. M0096-0008.
		return append([]catalog.Column(nil), tbl.Columns...), nil
	}
	out := make([]catalog.Column, 0, len(s.Columns))
	for _, name := range s.Columns {
		col, ok := cat.LookupColumn(tbl, name)
		if !ok {
			return nil, analyzeError(s.Target.Pos(), "42703", fmt.Sprintf("column %q of relation %q does not exist", name, tbl.Name))
		}
		out = append(out, *col)
	}
	return out, nil
}

func hasJoinClauses(items []parser.FromExpr) bool {
	for _, item := range items {
		if len(item.Joins) > 0 {
			return true
		}
	}
	return false
}

func matchesRangeVarRef(ref string, table *catalog.Table, alias string) bool {
	if strings.EqualFold(ref, table.Name) {
		return true
	}
	if alias != "" && strings.EqualFold(ref, alias) {
		return true
	}
	return false
}

func isUnknownType(t catalog.Type) bool {
	return t.Name == "" || strings.EqualFold(t.Name, "unknown")
}

func isBooleanTypeName(name string) bool {
	return strings.EqualFold(name, "bool") || strings.EqualFold(name, "boolean")
}

// userOperatorNamed reports whether CREATE OPERATOR made one with op's symbol.
func userOperatorNamed(cat catalog.Catalog, op parser.OpCode) bool {
	if op == parser.OpAnd || op == parser.OpOr || op == parser.OpNot {
		return false
	}
	return catalog.UserOperatorNamed(cat, op.String())
}

func isBooleanLike(t catalog.Type) bool {
	if isUnknownType(t) {
		return true
	}
	return isBooleanTypeName(t.Name)
}

func isIntegerLike(t catalog.Type) bool {
	if isUnknownType(t) {
		return true
	}
	switch strings.ToLower(t.Name) {
	// "int" is how a column declared `int` is spelled in the catalog
	// (`n int` + `d date` failed `n + d` before M0146-0040).
	case "int2", "int4", "int8", "int", "integer", "smallint", "bigint":
		return true
	}
	return false
}

func isNumericTypeName(name string) bool {
	switch strings.ToLower(name) {
	case "int", "int2", "int4", "int8", "integer", "smallint", "bigint", "numeric", "decimal",
		"float", "float4", "float8", "real", "double", "double precision",
		// SERIAL family are not real types: PostgreSQL resolves them to
		// int4/int8/int2 (pg_typeof reports "integer"). Treat them as their
		// integer base so `serial_col = 1` / `serial_col + 1` type-check the
		// same as int columns. The stored catalog type stays "serial" because
		// the INSERT auto-increment path (operators_storage.go) keys off it.
		"serial", "bigserial", "smallserial",
		// PostgreSQL aliases: serial2=smallserial, serial4=serial, serial8=bigserial
		"serial2", "serial4", "serial8":
		return true
	}
	return false
}

func isNumericLike(t catalog.Type) bool {
	if isUnknownType(t) {
		return true
	}
	return isNumericTypeName(t.Name)
}

// isTimestampLike reports whether a type is one of the v0
// timestamp / date kinds. They share an internal representation
// (KindTime), so timestamp ± interval and date ± interval go
// through the same evaluator path.
func isTimestampLike(t catalog.Type) bool {
	if isUnknownType(t) {
		return true
	}
	switch strings.ToLower(t.Name) {
	case "timestamp", "timestamptz", "date", "time", "timetz":
		return true
	}
	return false
}

// isConcreteTimestampLike is like isTimestampLike but returns false for
// "unknown" type (untyped string literals). Used to avoid false-positive
// "operator is not unique" errors when a string literal participates in
// arithmetic. M0097-0004.
func isConcreteTimestampLike(t catalog.Type) bool {
	switch strings.ToLower(t.Name) {
	case "timestamp", "timestamptz", "date", "time", "timetz":
		return true
	}
	return false
}

// isComparableTime allows timestamp/date columns to be compared
// against each other and against unknown literals. Used by the
// CASE branch unifier.
func isStringTypeName(name string) bool {
	switch strings.ToLower(name) {
	case "text", "varchar", "character varying", "char", "bpchar", "name":
		return true
	}
	return false
}

func isStringLike(t catalog.Type) bool {
	if isUnknownType(t) {
		return true
	}
	return isStringTypeName(t.Name)
}

// isByteaOrUnknown reports whether t is bytea (or an unknown literal),
// the operand class for PG's bytealike (~~(bytea,bytea)) lane. Kept
// separate from isStringLike: bytea must NOT be admitted into OpConcat
// (analyzer.go:1491), where isStringLike feeds the int || bytea 42883
// rejection. M0134-0070.
func isByteaOrUnknown(t catalog.Type) bool {
	if isUnknownType(t) {
		return true
	}
	return strings.ToLower(t.Name) == "bytea"
}

// xidIntEquality reports xid = int4 / xid <> int4 (xideqint4 / xidneqint4 in
// pg_operator.dat), either operand order. PG defines no ordering operators
// for the pair. The analyzer types an integer literal as int8, so any integer
// width is accepted. 020_messages.pl filters
// pg_logical_slot_get_binary_changes on `xid = 0` (M0149-0051).
func xidIntEquality(op parser.OpCode, left, right catalog.Type) bool {
	if op != parser.OpEq && op != parser.OpNe {
		return false
	}
	isXid := func(t catalog.Type) bool { return !t.IsArray && strings.EqualFold(t.Name, "xid") }
	isInt := func(t catalog.Type) bool {
		switch strings.ToLower(t.Name) {
		case "int2", "int4", "int8", "integer", "smallint", "bigint":
			return !t.IsArray
		}
		return false
	}
	return (isXid(left) && isInt(right)) || (isInt(left) && isXid(right))
}

func isComparable(left, right catalog.Type) bool {
	if isUnknownType(left) || isUnknownType(right) {
		return true
	}
	if strings.EqualFold(left.Name, right.Name) {
		return true
	}
	if isNumericTypeName(left.Name) && isNumericTypeName(right.Name) {
		return true
	}
	if isStringTypeName(left.Name) && isStringTypeName(right.Name) {
		return true
	}
	if isBooleanTypeName(left.Name) && isBooleanTypeName(right.Name) {
		return true
	}
	if isTimestampLike(left) && isTimestampLike(right) {
		return true
	}
	// String literals (text) are comparable with date/time types via implicit cast.
	// PostgreSQL resolves text→timestamp/date/time at runtime. M0097-0004.
	if isStringTypeName(left.Name) && isTimestampLike(right) {
		return true
	}
	if isTimestampLike(left) && isStringTypeName(right.Name) {
		return true
	}
	// uuid, name, oid and other text-backed types are comparable with text/varchar. M0097-0003.
	// tid is also text-backed (string representation "(block,offset)"); ctid = '(0,1)' must work. M0097-0062.
	// isOIDFamily covers oid and its "reg*" aliases (regproc, regclass,
	// regtype, ...): PostgreSQL stores them with the same on-disk
	// representation (just a different I/O function), so e.g.
	// `pg_aggregate.aggfnoid = pg_proc.oid` (aggfnoid is regproc) type-checks
	// without an explicit cast — pg_dump's own dumpAgg prepared query relies
	// on exactly this join. DU-002 slice 405.
	isOIDFamily := func(t catalog.Type) bool {
		switch strings.ToLower(t.Name) {
		case "oid", "regproc", "regprocedure", "regoper", "regoperator", "regclass",
			"regtype", "regconfig", "regdictionary", "regnamespace", "regrole",
			"regcollation":
			return true
		}
		return false
	}
	isTextBacked := func(t catalog.Type) bool {
		if isOIDFamily(t) {
			return true
		}
		switch strings.ToLower(t.Name) {
		case "uuid", "name", "oidvector", "int2vector", "pg_lsn", "tid":
			return true
		}
		return false
	}
	if (isTextBacked(left) || isStringTypeName(left.Name)) && (isTextBacked(right) || isStringTypeName(right.Name)) {
		return true
	}
	// oid ↔ integer: PostgreSQL has implicit oid↔int4 casts. M0097-0003.
	if isOIDFamily(left) && isNumericTypeName(right.Name) {
		return true
	}
	if isNumericTypeName(left.Name) && isOIDFamily(right) {
		return true
	}
	// User-defined types (enum, domain, composite) ↔ string: allow comparison
	// since enums are stored as text and string literals are cast at runtime. M0097-enum.
	if !isKnownBuiltinType(left.Name) && isStringTypeName(right.Name) {
		return true
	}
	if isStringTypeName(left.Name) && !isKnownBuiltinType(right.Name) {
		return true
	}
	return false
}

// analyzeCaseExpr type-checks a CASE expression and returns the
// type of the value it produces. v0 unifies WHEN/ELSE result
// types loosely: if all branches resolve to the same type, that's
// the result; otherwise we fall back to `unknown` (which makes
// it assignable to any column). Real type unification (numeric
// promotion, text/varchar coalescing) waits on the type system.
func analyzeCaseExpr(x *parser.CaseExpr, ctx *scope) (catalog.Type, error) {
	if err := caseSRFPlacement(x, ctx); err != nil {
		return catalog.Type{}, err
	}
	// Operand of the simple form just needs to be a valid
	// expression; type-checking the comparison is deferred until
	// the type system can do real coercions.
	if x.Operand != nil {
		if _, err := analyzeExpr(x.Operand, ctx); err != nil {
			return catalog.Type{}, err
		}
	}
	var resultType catalog.Type
	for _, w := range x.Whens {
		if x.Operand == nil {
			// Searched form: WHEN must be boolean-like.
			whenType, err := analyzeExpr(w.When, ctx)
			if err != nil {
				return catalog.Type{}, err
			}
			if !isBooleanLike(whenType) {
				return catalog.Type{}, analyzeError(w.When.Pos(), "42804", "CASE WHEN clause must be boolean")
			}
		} else {
			if _, err := analyzeExpr(w.When, ctx); err != nil {
				return catalog.Type{}, err
			}
		}
		thenType, err := analyzeExpr(w.Then, ctx)
		if err != nil {
			return catalog.Type{}, err
		}
		if resultType.Name == "" {
			resultType = thenType
		} else if !sameOrCompatible(resultType, thenType) {
			resultType = catalog.Type{Name: "unknown"}
		}
	}
	if x.Else != nil {
		elseType, err := analyzeExpr(x.Else, ctx)
		if err != nil {
			return catalog.Type{}, err
		}
		if resultType.Name == "" {
			resultType = elseType
		} else if !sameOrCompatible(resultType, elseType) {
			resultType = catalog.Type{Name: "unknown"}
		}
	}
	return resultType, nil
}

// sameOrCompatible reports whether two CASE branch types should
// be merged into the same result type without falling back to
// unknown. Mirrors `isComparable` but limited to types CASE
// branches commonly mix (int8 + numeric, text + varchar, etc.).
func sameOrCompatible(a, b catalog.Type) bool {
	if isUnknownType(a) || isUnknownType(b) {
		return true
	}
	if strings.EqualFold(a.Name, b.Name) {
		return true
	}
	if isNumericTypeName(a.Name) && isNumericTypeName(b.Name) {
		return true
	}
	if isStringTypeName(a.Name) && isStringTypeName(b.Name) {
		return true
	}
	return false
}

func isAssignable(src, dst catalog.Type) bool {
	if isUnknownType(src) {
		return true
	}
	// An array column (e.g. `p int4[]`, dst.IsArray) accepts any array-typed
	// source: the ARRAY[...] constructor (analyzed as "text[]") or another
	// array column/expression. Element-type validation happens at runtime in
	// the array codec, mirroring PG's reliance on array_in to reject bad
	// element text. M0118-0002.
	if dst.IsArray && (src.IsArray || strings.HasSuffix(src.Name, "[]")) {
		return true
	}
	if strings.EqualFold(src.Name, dst.Name) {
		return true
	}
	// pg_cast date / timestamp / timestamptz inter-convert (implicit or
	// assignment), and timestamp(tz) → time is an assignment cast. The
	// analyzer types a `::date` cast as date, so date → timestamp needs this.
	// M0149-0001k5a.
	if sf, df := castFamily(src.Name), castFamily(dst.Name); sf == "datetime" && (df == "datetime" ||
		(df == "time" && !strings.EqualFold(src.Name, "date"))) {
		return true
	}
	// pg_cast assignment casts into money: numeric_cash, int4_cash and
	// int8_cash (castcontext 'a'). int2 has no direct cast. M0149-0001k5.
	if strings.EqualFold(dst.Name, "money") && !dst.IsArray {
		switch strings.ToLower(src.Name) {
		case "numeric", "decimal", "int4", "int", "integer", "int8", "bigint":
			return true
		}
	}
	if isNumericTypeName(src.Name) && isNumericTypeName(dst.Name) {
		return true
	}
	if isStringTypeName(src.Name) && isStringTypeName(dst.Name) {
		return true
	}
	if isBooleanTypeName(src.Name) && isBooleanTypeName(dst.Name) {
		return true
	}
	// Upstream PG accepts bare string literals ('123') for any column type
	// because literals are typed `unknown` until inferred at the assignment
	// site. goopg types them as `text` and recovers compatibility by
	// allowing text → numeric, integer, and float column types. The executor
	// validates and converts the value at runtime, giving a proper
	// "invalid input syntax" (22P02) error for malformed inputs.
	//
	// This enables test_setup.sql INSERTs like:
	//   INSERT INTO INT2_TBL(f1) VALUES ('1234'), ('-1234');
	// to populate the shared tables needed by int2/int4/int8/float tests.
	// M0097-0003.
	if isStringTypeName(src.Name) && isNumericOrIntegerTarget(dst.Name) {
		return true
	}
	// String literals are assignable to oid and uuid columns; the
	// executor validates the value at runtime and gives a proper
	// "invalid input syntax" error for malformed inputs. M0097-0003.
	if isStringTypeName(src.Name) && isOidOrUUIDTarget(dst.Name) {
		return true
	}
	// String literals assignable to date/time column types; encodeValue
	// parses and validates the string at runtime. M0097-0004.
	if isStringTypeName(src.Name) && isDateTimeTarget(dst.Name) {
		return true
	}
	// PostgreSQL allows integer/numeric values to be inserted into text/varchar
	// columns via implicit cast. M0097-0003.
	if isNumericTypeName(src.Name) && isStringTypeName(dst.Name) {
		return true
	}
	// User-defined types (enums, domains, composites) are stored as text.
	// Allow string → user-defined type assignment; the executor validates
	// the enum label at runtime via the ::enum cast path. M0097-enum.
	if isStringTypeName(src.Name) && !isKnownBuiltinType(dst.Name) {
		return true
	}
	return false
}

// isKnownBuiltinType reports whether name is a known built-in scalar type.
// Used to distinguish user-defined types (enum, domain, composite) from built-ins.
func isKnownBuiltinType(name string) bool {
	switch strings.ToLower(name) {
	case "text", "varchar", "char", "bpchar", "character varying",
		"name", "unknown", "citext",
		"int2", "smallint", "int4", "integer", "int", "int8", "bigint",
		"serial", "smallserial", "bigserial",
		"float4", "real", "float8", "double precision", "double", "float",
		"numeric", "decimal",
		"bool", "boolean",
		"date", "time", "timetz", "timestamp", "timestamptz", "interval",
		"oid", "uuid", "pg_lsn", "xid", "xid8", "cid", "regproc",
		"bytea", "varbit", "bit", "json", "jsonb",
		"tid", "money":
		return true
	}
	return false
}

// isOidOrUUIDTarget reports whether dst is a column type whose codec
// accepts string values by parsing them at runtime (oid, uuid, pg_lsn).
func isOidOrUUIDTarget(name string) bool {
	switch strings.ToLower(name) {
	case "oid", "uuid", "pg_lsn":
		return true
	}
	return false
}

// isDateTimeTarget reports whether dst is a date/time column type that
// accepts string values (parsed by encodeValue at runtime). M0097-0004.
func isDateTimeTarget(name string) bool {
	switch strings.ToLower(name) {
	case "date", "time", "timetz", "timestamp", "timestamptz":
		return true
	}
	return false
}

// isNumericOrIntegerTarget reports whether dst is a numeric, integer,
// or float column type that can accept string literals at runtime.
// Used by isAssignable. M0097-0003.
func isNumericOrIntegerTarget(name string) bool {
	switch strings.ToLower(name) {
	case "numeric", "decimal",
		"int2", "smallint", "serial2", "smallserial",
		"int4", "integer", "int", "serial4", "serial",
		"int8", "bigint", "serial8", "bigserial",
		"float", "float4", "real",
		"float8", "double precision", "double":
		return true
	}
	return false
}

// isExactNumericTextTarget reports whether dst is a column type
// whose v0 codec accepts string datums (NUMERIC / DECIMAL). Used
// by isAssignable to permit the HammerDB-shape INSERT pattern
// without weakening the assignment check for integer columns.
// Deprecated: use isNumericOrIntegerTarget which covers more types.
func isExactNumericTextTarget(name string) bool {
	switch strings.ToLower(name) {
	case "numeric", "decimal":
		return true
	}
	return false
}

// PGDisplayTypeName is the exported form of pgDisplayTypeName, for use by
// callers outside the analyzer package (e.g. function body validation).
func PGDisplayTypeName(name string) string { return pgDisplayTypeName(name) }

// pgDisplayTypeName converts internal type names to the PG-compatible
// display form used in error messages (e.g. "int8" → "integer"). M0097-0063.
// suggestConflictColumnHint returns a PG-style hint for an ON CONFLICT
// inference column that doesn't exist. It looks for a similar column in both
// the target table (qualified with tblName) and the excluded pseudo-table,
// producing e.g. `Perhaps you meant to reference the column "t.key" or the
// column "excluded.key".`
func suggestConflictColumnHint(cols []catalog.Column, tblName, want string) string {
	wl := strings.ToLower(want)
	var tblMatch, exclMatch string
	for _, c := range cols {
		cl := strings.ToLower(c.Name)
		if cl == wl {
			return ""
		}
		if analyzerColumnEditDistance1(cl, wl) {
			if tblMatch == "" {
				tblMatch = fmt.Sprintf("%q", tblName+"."+c.Name)
			}
			if exclMatch == "" {
				exclMatch = fmt.Sprintf("%q", "excluded."+c.Name)
			}
		}
	}
	if tblMatch == "" {
		return ""
	}
	if exclMatch != "" && exclMatch != tblMatch {
		return fmt.Sprintf("Perhaps you meant to reference the column %s or the column %s.", tblMatch, exclMatch)
	}
	return fmt.Sprintf("Perhaps you meant to reference the column %s.", tblMatch)
}

// suggestAnalyzerColumnHint returns a HINT when a column in cols is within
// edit distance 1 of want. Mirrors suggestColumnHint in the planner.
func suggestAnalyzerColumnHint(cols []catalog.Column, qualifier, want string) string {
	wl := strings.ToLower(want)
	for _, c := range cols {
		cl := strings.ToLower(c.Name)
		if cl == wl {
			return ""
		}
		if analyzerColumnEditDistance1(cl, wl) {
			return fmt.Sprintf("Perhaps you meant to reference the column %q.", qualifier+"."+c.Name)
		}
	}
	return ""
}

func analyzerColumnEditDistance1(a, b string) bool {
	// Rune-based, not byte-based: mirrors the planner's columnEditDistance1
	// (Hard-won Rule #2 — the two suggestion engines must agree), and PG's
	// varstr_levenshtein measures CHARACTER distance so a single non-ASCII
	// character (e.g. § = 2 UTF-8 bytes) must count as one edit. M0134-0120.
	ra, rb := []rune(a), []rune(b)
	la, lb := len(ra), len(rb)
	if la == lb {
		diff := 0
		for i := range ra {
			if ra[i] != rb[i] {
				diff++
			}
		}
		return diff == 1
	}
	if la > lb {
		ra, rb, la, lb = rb, ra, lb, la
	}
	if lb-la > 1 {
		return false
	}
	for i := range rb {
		candidate := append(append([]rune{}, rb[:i]...), rb[i+1:]...)
		if string(candidate) == string(ra) {
			return true
		}
	}
	return false
}

func pgDisplayTypeName(name string) string {
	switch strings.ToLower(name) {
	case "int2", "smallint":
		return "smallint"
	case "int4", "int", "integer":
		return "integer"
	case "int8", "bigint":
		return "integer" // PG treats unqualified integer literals as "integer" in errors
	case "float4", "real":
		return "real"
	case "float8", "double precision", "double":
		return "double precision"
	case "bool", "boolean":
		return "boolean"
	case "text", "varchar", "bpchar", "char":
		return "text"
	default:
		return name
	}
}

// moneyArithResultType is PG's money operator table: money ± money → money,
// money × / ÷ a number → money, a number × money → money, money ÷ money →
// float8. A bare literal operand (unknown) on the other side of + / - is
// resolved to money, as PG resolves it. M0149-0001k1.
func moneyArithResultType(op parser.OpCode, l, r catalog.Type) (catalog.Type, bool) {
	lm, rm := strings.EqualFold(l.Name, "money") && !l.IsArray, strings.EqualFold(r.Name, "money") && !r.IsArray
	if !lm && !rm {
		return catalog.Type{}, false
	}
	money := catalog.Type{Name: "money"}
	switch op {
	case parser.OpAdd, parser.OpSub:
		if (lm || isUnknownType(l)) && (rm || isUnknownType(r)) {
			return money, true
		}
	case parser.OpMul:
		if (lm && isNumericLike(r) && !strings.EqualFold(r.Name, "money")) || (rm && isNumericLike(l) && !strings.EqualFold(l.Name, "money")) {
			return money, true
		}
	case parser.OpDiv:
		if lm && rm {
			return catalog.Type{Name: "float8"}, true
		}
		if lm && isNumericLike(r) {
			return money, true
		}
	}
	return catalog.Type{}, false
}

// timeArithResultType types + and - when an operand is time or timetz. The
// planner applies the same rules in timeArithCall.
func timeArithResultType(x *parser.BinaryOp, l, r catalog.Type) (catalog.Type, bool, error) {
	kind := func(e parser.Expr, t catalog.Type) string {
		if t.IsArray {
			return ""
		}
		if isUnknownType(t) {
			if isUntypedLiteral(e) {
				return "unknown"
			}
			return ""
		}
		return strings.ToLower(t.Name)
	}
	// analyzeExpr reports most casts as unknown, but an operand cast to a
	// date/time type is typed for operator resolution.
	operand := func(e parser.Expr, t catalog.Type) string {
		if c, ok := e.(*parser.CastExpr); ok {
			switch n := strings.ToLower(c.Type.Name); n {
			case "time", "timetz", "timestamp", "timestamptz", "interval":
				return n
			}
		}
		if _, ok := e.(*parser.IntegerConst); ok {
			return "int4"
		}
		return kind(e, t)
	}
	lk, rk := operand(x.Left, l), operand(x.Right, r)
	result, status := parser.ResolveTimeOperator(x.Op, lk, rk)
	switch status {
	case parser.TimeOperatorNone:
		return catalog.Type{}, false, nil
	case parser.TimeOperatorFound:
		return catalog.Type{Name: result}, true, nil
	}
	code, message, hint := parser.TimeOperatorError(status, x.Op, lk, rk)
	ae := analyzeError(x.Pos(), code, message)
	ae.Hint = hint
	return catalog.Type{}, true, ae
}

// isUntypedLiteral reports whether e is a string literal or NULL, the operands
// PG types as unknown.
func isUntypedLiteral(e parser.Expr) bool {
	switch e.(type) {
	case *parser.StringConst, *parser.NullConst:
		return true
	}
	return false
}

// dateTimeLiteralResultType types the operators on timestamp, timestamptz, date
// and interval with an untyped literal, and interval times or divided by a
// number. The planner applies the same rules in dateTimeLiteralCall.
func dateTimeLiteralResultType(x *parser.BinaryOp, l, r catalog.Type) (catalog.Type, bool, error) {
	name := func(e parser.Expr, t catalog.Type) string {
		if c, ok := e.(*parser.CastExpr); ok {
			// analyzeExpr types most casts as unknown; the target is known.
			switch n := strings.ToLower(c.Type.Name); n {
			case "timestamp", "timestamptz", "interval", "date",
				"int2", "int4", "int8", "numeric", "float4", "float8":
				return n
			}
		}
		if _, ok := e.(*parser.IntegerConst); ok {
			return "int4"
		}
		if t.IsArray {
			return ""
		}
		if isUnknownType(t) {
			// Only a literal is PG's unknown; any other untyped
			// expression is a type the analyzer does not track.
			if isUntypedLiteral(e) {
				return "unknown"
			}
			return ""
		}
		return strings.ToLower(t.Name)
	}
	kind := func(n string) string {
		switch n {
		case "int2", "int4", "int8", "numeric", "float4", "float8":
			return "number"
		}
		return n
	}
	ln, rn := name(x.Left, l), name(x.Right, r)
	result, _, status := parser.ResolveDateTimeLiteralOperator(x.Op, kind(ln), kind(rn))
	switch status {
	case parser.TimeOperatorNone:
		return catalog.Type{}, false, nil
	case parser.TimeOperatorFound:
		return catalog.Type{Name: result}, true, nil
	}
	code, message, hint := parser.TimeOperatorError(status, x.Op, ln, rn)
	ae := analyzeError(x.Pos(), code, message)
	ae.Hint = hint
	return catalog.Type{}, true, ae
}

// castFamily classifies a built-in type for castAssignmentError. "" means
// the type is outside the modelled set, which never rejects.
func castFamily(name string) string {
	switch strings.ToLower(name) {
	case "int2", "smallint", "int4", "int", "integer", "int8", "bigint",
		"float4", "real", "float8", "double precision", "float", "numeric", "decimal":
		return "number"
	case "money":
		return "money"
	case "bool", "boolean":
		return "bool"
	case "date", "timestamp", "timestamp without time zone", "timestamptz", "timestamp with time zone":
		return "datetime"
	case "time", "time without time zone", "timetz", "time with time zone":
		return "time"
	case "text", "varchar", "character varying", "bpchar", "char", "character", "name":
		return "string"
	}
	return ""
}

// pgTypeDisplayName is format_type's spelling for the modelled types.
// operandTypeDisplayName is an operand's type as PG's operator errors print
// it. An integer literal that fits in int4 is integer (make_const), though the
// analyzer types every integer literal int8.
func operandTypeDisplayName(e parser.Expr, t catalog.Type) string {
	if c, ok := e.(*parser.IntegerConst); ok && c.Value >= math.MinInt32 && c.Value <= math.MaxInt32 {
		return "integer"
	}
	return pgTypeDisplayName(t.Name)
}

func pgTypeDisplayName(name string) string {
	switch strings.ToLower(name) {
	case "int2", "smallint":
		return "smallint"
	case "int4", "int", "integer":
		return "integer"
	case "int8", "bigint":
		return "bigint"
	case "float4", "real":
		return "real"
	case "float8", "double precision", "float":
		return "double precision"
	case "decimal":
		return "numeric"
	case "bool":
		return "boolean"
	case "timestamp":
		return "timestamp without time zone"
	case "timestamptz":
		return "timestamp with time zone"
	case "time":
		return "time without time zone"
	case "timetz":
		return "time with time zone"
	case "varchar":
		return "character varying"
	case "bpchar", "char":
		return "character"
	}
	return strings.ToLower(name)
}

// castAssignmentError rejects an explicit cast written as an INSERT / UPDATE
// value when PG has no assignment coercion from the cast's type to the
// column's (parse_target.c transformAssignedExpr → coerce_to_target_type
// fails: 42804 "column … is of type … but expression is of type …" with
// HINT "You will need to rewrite or cast the expression."). The analyzer
// types every cast as unknown (see analyzeExpr), so without this an
// `x::float8` reached a money / date / bool column and either stored or
// failed later with a non-PG error. Only pairs inside castFamily are judged,
// per pg_cast's assignment entries:
//   - numbers inter-convert; numeric / int4 / int8 → money (not float or
//     int2);
//   - date ↔ timestamp(tz), timestamp(tz) → time;
//   - anything → a string type (automatic I/O cast);
//   - nothing else crosses families.
//
// M0149-0001k5a.
func castAssignmentError(e parser.Expr, colName string, colType catalog.Type) error {
	ce, ok := e.(*parser.CastExpr)
	if !ok || colType.IsArray || strings.HasSuffix(ce.Type.Name, "[]") {
		return nil
	}
	if ce.Type.Schema != "" && ce.Type.Schema != "pg_catalog" {
		return nil
	}
	src, dst := strings.ToLower(ce.Type.Name), strings.ToLower(colType.Name)
	sf, df := castFamily(src), castFamily(dst)
	if sf == "" || df == "" || sf == df || df == "string" {
		return nil
	}
	switch {
	case df == "money" && sf == "number":
		switch src {
		case "numeric", "decimal", "int4", "int", "integer", "int8", "bigint":
			return nil
		}
	case df == "time" && sf == "datetime" && src != "date":
		return nil
	}
	return &AnalyzeError{Pos: ce.Operand.Pos(), Code: "42804",
		Message: fmt.Sprintf("column \"%s\" is of type %s but expression is of type %s", colName, pgTypeDisplayName(dst), pgTypeDisplayName(src)),
		Hint:    "You will need to rewrite or cast the expression."}
}

func scopeCatalog(ctx *scope) catalog.Catalog {
	if ctx == nil {
		return nil
	}
	return ctx.cat
}

// srfNotAllowed is the error transformCaseExpr and transformCoalesceExpr
// (parse_expr.c) raise when a set-returning function appears inside them.
// M0149-0001h1a78.
func srfNotAllowed(pos int, construct string) error {
	return analyzeErrorWithHint(pos, "0A000", "set-returning functions are not allowed in "+construct,
		"You might be able to move the set-returning function into a LATERAL FROM item.")
}

// caseSRFPlacement applies transformCaseExpr's two rules: a WHEN condition
// that returns a set fails coerce_to_boolean, and any other set-returning call
// in the CASE is rejected at the last one transformed (p_last_srf).
func caseSRFPlacement(x *parser.CaseExpr, ctx *scope) error {
	cat := scopeCatalog(ctx)
	for _, w := range x.Whens {
		if exprHasSRF(w.When, cat) {
			return analyzeError(leftmostPos(w.When), "42804", "argument of CASE/WHEN must not return a set")
		}
	}
	var parts []parser.Expr
	if x.Operand != nil {
		parts = append(parts, x.Operand)
	}
	for _, w := range x.Whens {
		parts = append(parts, w.When, w.Then)
	}
	if x.Else != nil {
		parts = append(parts, x.Else)
	}
	if pos, ok := lastSRFPos(parts, cat); ok {
		return srfNotAllowed(pos, "CASE")
	}
	return nil
}

// leftmostPos is exprLocation for an operator expression: the leftmost of its
// operands' positions.
func leftmostPos(e parser.Expr) int {
	for {
		b, ok := e.(*parser.BinaryOp)
		if !ok {
			return e.Pos()
		}
		e = b.Left
	}
}

// lastSRFPos is the position of the last set-returning call in transform
// order (arguments before the call itself) among exprs.
func lastSRFPos(exprs []parser.Expr, cat catalog.Catalog) (int, bool) {
	pos, found := 0, false
	var walk func(e parser.Expr)
	walk = func(e parser.Expr) {
		if e == nil || !exprHasSRF(e, cat) {
			return
		}
		switch x := e.(type) {
		case *parser.BinaryOp:
			walk(x.Left)
			walk(x.Right)
		case *parser.UnaryOp:
			walk(x.Operand)
		case *parser.CastExpr:
			walk(x.Operand)
		case *parser.CaseExpr:
			walk(x.Operand)
			for _, w := range x.Whens {
				walk(w.When)
				walk(w.Then)
			}
			walk(x.Else)
		case *parser.FuncCall:
			for _, a := range x.Args {
				walk(a)
			}
			nested := false
			for _, a := range x.Args {
				nested = nested || exprHasSRF(a, cat)
			}
			if !nested || isSRFCallName(x, cat) {
				pos, found = x.Pos(), true
			}
		default:
			pos, found = e.Pos(), true
		}
	}
	for _, e := range exprs {
		walk(e)
	}
	return pos, found
}

func isSRFCallName(x *parser.FuncCall, cat catalog.Catalog) bool {
	if builtinSRFNames[strings.ToLower(x.Name.Name)] {
		return true
	}
	if cat != nil {
		if rs := cat.Routines(); rs != nil {
			for _, r := range rs.LookupByName(x.Name) {
				if r.ReturnsSet {
					return true
				}
			}
		}
	}
	return false
}


// arrayConstructorType is the type transformArrayExpr (parse_expr.c) gives
// ARRAY[e1, e2, ...]: the array of the elements' common type
// (select_common_type), with unknown literals resolving to text. Numeric
// elements promote along the numeric lattice and an element that is itself
// an array makes a multidimensional array of the same type. Anything this
// does not settle keeps the analyzer's earlier text[], so that a subscript
// over ARRAY[1, 2] types as int4 and `(ARRAY[1, 2])[1] + 1` passes the
// arithmetic check (M0149-0001h1a78b).
func arrayConstructorType(elems []catalog.Type) catalog.Type {
	fallback := catalog.Type{Name: "text[]"}
	var common catalog.Type
	for _, t := range elems {
		if isUnknownType(t) || t.Name == "" {
			continue
		}
		if common.Name == "" {
			common = t
			continue
		}
		if strings.EqualFold(common.Name, t.Name) && common.IsArray == t.IsArray {
			continue
		}
		if isNumericLike(common) && isNumericLike(t) && !common.IsArray && !t.IsArray {
			if p := PromoteNumericType(common, t); p.Name != "" {
				common = p
				continue
			}
		}
		return fallback
	}
	if common.Name == "" {
		return fallback
	}
	if common.IsArray || strings.HasSuffix(common.Name, "[]") {
		return common
	}
	return catalog.Type{Name: strings.ToLower(common.Name) + "[]"}
}

// isIntervalType reports an interval (not interval[]) type: sum and avg take
// one (interval_accum / interval_sum / interval_avg). M0149-0001h1a79.
func isIntervalType(t catalog.Type) bool {
	return strings.EqualFold(t.Name, "interval") && !t.IsArray
}

// TypeNameExists reports whether a type name resolves in the catalog
// (typenameType); the executor registers its regtype resolver. nil skips the
// check. M0149-0001h1a85.
var TypeNameExists func(cat catalog.Catalog, schema, name string) bool
