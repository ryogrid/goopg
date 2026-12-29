package optimizer

import (
	"maps"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// reduceOuterJoins is reduce_outer_joins (prepjointree.c) for one FROM item: an
// outer join whose nullable side a strict condition above it reads becomes an
// inner join, FULL becomes LEFT or RIGHT, and LEFT becomes ANTI (RIGHT gets
// NoMatch). It returns a copy, so that the statement can be planned again.
//
// RIGHT stays RIGHT here, where PostgreSQL exchanges the sides: the relations
// are numbered in the order written, in the plan and in the special joins
// (makeSpecialJoinInfoForSets makes a LEFT join of it).
//
// The second result is the set of "table\x00column" keys whose IS NULL conjunct
// made a LEFT join an ANTI join. PostgreSQL drops the conjunct, which is true for
// every row then, and so does the caller.
func reduceOuterJoins(item parser.FromExpr, where parser.Expr, cat catalog.Catalog) (parser.FromExpr, map[string]bool) {
	if len(item.Joins) == 0 {
		return item, nil
	}
	item.Joins = slices.Clone(item.Joins)
	r := outerJoinReducer{tableMap: buildTableMap([]parser.FromExpr{item}, cat), cat: cat}
	r.reduce(&item, collectNonNullableTableNames(where, r.tableMap, cat), collectForcedNullColumnKeys(where, r.tableMap, cat))
	return item, r.antiForced
}

type outerJoinReducer struct {
	tableMap   map[string]*catalog.Table
	cat        catalog.Catalog
	antiForced map[string]bool // see reduceOuterJoins
}

// reduce is reduce_outer_joins_pass2, from the top join of the chain down.
// nonnull are the relations that conditions above need to be not NULL, forced the
// columns that they need to be NULL. It reports whether a type has changed.
//
// forced comes from WHERE alone: only there the conjunct can be dropped.
func (r *outerJoinReducer) reduce(item *parser.FromExpr, nonnull, forced map[string]bool) (changed bool) {
	left := make([][]string, len(item.Joins))
	names := rangeVarNames(item.Base)
	for i, j := range item.Joins {
		left[i] = slices.Clip(names)
		names = append(left[i], rangeVarNames(j.Right)...)
	}
	for i := len(item.Joins) - 1; i >= 0; i-- {
		j := &item.Joins[i]
		right := rangeVarNames(j.Right)
		inner, nested := j.Right.GroupedJoin()
		to := j.Type
		switch j.Type {
		case parser.JoinLeft:
			if anyNameIn(right, nonnull) {
				to = parser.JoinInner
			}
		case parser.JoinRight:
			if !j.NoMatch && anyNameIn(left[i], nonnull) {
				to = parser.JoinInner
			}
		case parser.JoinFull:
			switch l, r := anyNameIn(left[i], nonnull), anyNameIn(right, nonnull); {
			case l && r:
				to = parser.JoinInner
			case l:
				to = parser.JoinLeft
			case r:
				to = parser.JoinRight
			}
		}
		var nullable []string
		switch {
		case to == parser.JoinLeft:
			nullable = right
		case to == parser.JoinRight && !j.NoMatch:
			nullable = left[i]
		}
		// The condition cannot be true for a row whose column is NULL. As in
		// PostgreSQL this compares columns, not relations.
		if len(antiForcingColumns(forced, r.nonNullColumns(*j, nullable), nullable)) > 0 {
			if to != parser.JoinRight {
				to = parser.JoinAnti
			}
			j.NoMatch = to == parser.JoinRight
			changed = true
			for key := range forced { // each of these columns is NULL
				if slices.Contains(nullable, colKeyTable(key)) {
					r.antiForced = mergeSets(r.antiForced, map[string]bool{key: true})
				}
			}
		}
		if to != j.Type {
			j.Reduce(to)
			changed = true
		}
		// What the sides see: the conditions above reach the sides that this join
		// keeps, its own one those that it may make NULL.
		var on map[string]bool
		if to != parser.JoinFull {
			on = r.nonNullIn(*j, left[i], right)
		}
		nonnullRight, forcedRight := nonnull, forced
		switch to {
		case parser.JoinInner, parser.JoinCross, parser.JoinSemi:
			nonnull = maps.Clone(nonnull)
			if nonnull == nil {
				nonnull = map[string]bool{}
			}
			maps.Copy(nonnull, on)
			nonnullRight = nonnull
		case parser.JoinLeft, parser.JoinAnti:
			nonnullRight, forcedRight = on, nil
		case parser.JoinRight:
			nonnull, forced = on, nil
		case parser.JoinFull:
			nonnull, forced, nonnullRight, forcedRight = nil, nil, nil, nil
		}
		if nested {
			inner.Joins = slices.Clone(inner.Joins)
			if r.reduce(&inner, nonnullRight, forcedRight) {
				sub := *j.Right.Subquery
				sub.FromExprs = []parser.FromExpr{inner}
				j.Right.Subquery = &sub
				changed = true
			}
		}
	}
	return changed
}

// nonNullColumns are the columns that must not be NULL for the condition of j to be
// true. side are the relations that the caller asks for.
func (r *outerJoinReducer) nonNullColumns(j parser.JoinExpr, side []string) map[string]bool {
	out := collectNonNullableColumnKeys(j.On, r.tableMap, r.cat)
	for _, col := range j.Using {
		if owner, ok := r.usingOwner(col, side); ok {
			out = mergeSets(out, map[string]bool{makeColKey(owner, col): true})
		}
	}
	return out
}

// nonNullIn are the relations that must not be NULL for the condition of j to
// be true.
func (r *outerJoinReducer) nonNullIn(j parser.JoinExpr, left, right []string) map[string]bool {
	if len(j.Using) == 0 {
		return collectNonNullableTableNames(j.On, r.tableMap, r.cat)
	}
	out := map[string]bool{}
	for _, col := range j.Using {
		for _, side := range [][]string{left, right} {
			if owner, ok := r.usingOwner(col, side); ok {
				out[owner] = true
			}
		}
	}
	return out
}

// usingOwner is the one relation of side that has the USING column col.
func (r *outerJoinReducer) usingOwner(col string, side []string) (string, bool) {
	owner, n := "", 0
	for _, name := range side {
		tbl := r.tableMap[name]
		if tbl == nil && len(side) > 1 {
			n = 2 // it may have the column
		} else if tbl == nil {
			owner, n = name, 1
		} else if _, ok := r.cat.LookupColumn(tbl, col); ok {
			owner = name
			n++
		}
	}
	return owner, n == 1
}

// containsName reports whether name is present in names.
func containsName(names []string, name string) bool {
	return slices.Contains(names, name)
}

// buildTableMap builds a map from table name/alias to *catalog.Table by
// scanning the FROM clause's RangeVars and looking up each one in the catalog.
func buildTableMap(from []parser.FromExpr, cat catalog.Catalog) map[string]*catalog.Table {
	if cat == nil {
		return nil
	}
	m := make(map[string]*catalog.Table)
	for i := range from {
		collectTableNames(&from[i], cat, m)
	}
	return m
}

// mergedColumnsKey has the USING columns of the FROM clause in a map of buildTableMap.
// Without a qualifier such a name means the merged column, which is none of the tables'
// (it is COALESCE of both for FULL JOIN). The map lacks subqueries, VALUES, WITH queries
// and functions, so a table can look like the only owner. mergedAnyKey: NATURAL JOIN
// with one of these, whose common columns are not known.
const (
	mergedColumnsKey = "\x00using"
	mergedAnyKey     = "\x00natural"
)

func collectTableNames(item *parser.FromExpr, cat catalog.Catalog, dst map[string]*catalog.Table) {
	add := func(rv parser.RangeVar) {
		if rv.Schema == "" && lookupPlannedCTE(cat, rv.Name) != nil {
			return
		}
		if tbl, ok := cat.LookupTable(parser.ObjectName{Schema: rv.Schema, Name: rv.Name}); ok {
			if alias, view := viewOfTarget(cat, &rv, tbl); view != nil {
				dst[alias] = view
				return
			}
			dst[rangeVarPrimaryName(rv)] = aliasedTable(rv, tbl)
		}
	}
	add(item.Base)
	for _, j := range item.Joins {
		if inner, ok := j.Right.GroupedJoin(); ok {
			collectTableNames(&inner, cat, dst)
		} else {
			add(j.Right)
		}
	}
	names := rangeVarNames(item.Base)
	for _, j := range item.Joins {
		names = append(names, rangeVarNames(j.Right)...)
		if j.Natural && slices.ContainsFunc(names, func(n string) bool { return dst[n] == nil }) {
			dst[mergedAnyKey] = nil
		}
		if len(j.Using) > 0 {
			merged := &catalog.Table{}
			if old := dst[mergedColumnsKey]; old != nil {
				merged.Columns = slices.Clip(old.Columns)
			}
			for _, col := range j.Using {
				merged.Columns = append(merged.Columns, catalog.Column{Name: col})
			}
			dst[mergedColumnsKey] = merged
		}
	}
}

// collectNonNullableTableNames is find_nonnullable_rels (clauses.c): the names of
// the relations of which a row of only NULLs makes the condition e not true.
func collectNonNullableTableNames(e parser.Expr, tableMap map[string]*catalog.Table, cat catalog.Catalog) map[string]bool {
	w := nonNullableWalk{tableMap: tableMap, cat: cat, sublinks: true}
	w.keys = func(ref parser.Expr) []string { return collectColumnRefTableNames(ref, tableMap, cat) }
	return w.of(e, true)
}

// nonNullableWalk is the walker of find_nonnullable_rels and
// find_nonnullable_vars, which differ in what they collect: keys has it for a
// column reference.
type nonNullableWalk struct {
	tableMap map[string]*catalog.Table
	cat      catalog.Catalog
	keys     func(parser.Expr) []string
	sublinks bool // also those that become semijoins
}

func (w nonNullableWalk) strict(out map[string]bool, operands ...parser.Expr) {
	for _, e := range operands {
		for _, ref := range strictOperandRefs(e, w.tableMap, w.cat) {
			for _, k := range w.keys(ref) {
				out[k] = true
			}
		}
	}
}

// of returns what must not be NULL for e to be true, or if topLevel is false for
// e not to be NULL.
func (w nonNullableWalk) of(e parser.Expr, topLevel bool) map[string]bool {
	out := map[string]bool{}
	switch x := e.(type) {
	case *parser.BinaryOp:
		if x.Op != parser.OpAnd && x.Op != parser.OpOr {
			// Only the operands' own strict parts count: `coalesce(d.x, 3) = e.y`
			// says nothing about d.
			if row, ok := x.Left.(*parser.RowExpr); ok && x.Op == parser.OpEq && topLevel {
				w.strict(out, row.Elems...) // an AND of comparisons
				if row, ok = x.Right.(*parser.RowExpr); ok {
					w.strict(out, row.Elems...)
				}
				break
			}
			w.strict(out, x)
			break
		}
		left, right := w.of(x.Left, topLevel), w.of(x.Right, topLevel)
		if x.Op == parser.OpAnd && topLevel {
			maps.Copy(left, right)
		} else {
			maps.DeleteFunc(left, func(k string, _ bool) bool { return !right[k] })
		}
		return left
	case *parser.UnaryOp:
		if x.Op == parser.OpNot {
			return w.of(x.Operand, false)
		}
		w.strict(out, x)
	case *parser.ColumnRef, *parser.FuncCall, *parser.CastExpr:
		w.strict(out, x)
	case *parser.IsNullExpr:
		if row, ok := x.Operand.(*parser.RowExpr); ok && x.Negated && topLevel {
			w.strict(out, row.Elems...)
		} else if x.Negated && topLevel {
			w.strict(out, x.Operand)
		}
	case *parser.IsBoolExpr:
		if unknown := !x.TestTrue && !x.TestFalse; topLevel && x.Negated == unknown {
			return w.of(x.Operand, false)
		}

	// The quals of a sublink that pull_up_sublinks makes a semijoin of are strict
	// for the left side too (reduce_outer_joins_pass2 goes down with them).
	case *parser.ExistsExpr:
		if w.sublinks && topLevel && !x.Negated {
			for _, name := range nonNullableByExists(x.Subquery, w.tableMap, w.cat) {
				out[name] = true
			}
		}
	case *parser.InExpr:
		if x.AnyOp != parser.OpUnknown && !isStrictOp(x.AnyOp, x.Operand, x.Operand, w.tableMap, w.cat) {
			break
		}
		if x.Subquery != nil {
			if w.sublinks && topLevel && !x.Negated && !x.NotEqualAny && !x.AllOp {
				if row, ok := x.Operand.(*parser.RowExpr); ok {
					w.strict(out, row.Elems...)
				}
				w.strict(out, x.Operand)
			}
			break
		}
		// is_strict_saop: ANY over an empty array is false and ALL is true. A
		// written list is not empty.
		all := x.Negated || x.AllOp
		if written := !x.Quantified || x.SplicedArray; len(x.List) > 0 && (written || topLevel && !all) {
			w.strict(out, x.Operand)
			if row, ok := x.Operand.(*parser.RowExpr); ok && topLevel && !all && !x.NotEqualAny && x.AnyOp == parser.OpUnknown {
				w.strict(out, row.Elems...)
			}
		}
	}
	return out
}

// nonNullableByExists are the relations of the outer query that the WHERE clause
// of an EXISTS body needs to be not NULL, if pull_up_sublinks can pull it up.
func nonNullableByExists(s *parser.SelectStmt, tableMap map[string]*catalog.Table, cat catalog.Catalog) []string {
	if s == nil || cat == nil || s.With != nil || s.SetOp != nil || s.SetOpOperand != nil || s.ValuesRows != nil ||
		s.GroupingSets != nil || s.Having != nil || s.Limit != nil || s.Offset != nil || mayNeedAggregateStage(s, cat) {
		return nil
	}
	own := map[string]bool{}
	merged := maps.Clone(tableMap)
	for _, rv := range groupedFromItems(s.From) {
		names := rangeVarNames(rv)
		for _, name := range names {
			own[name] = true
		}
		t, ok := cat.LookupTable(parser.ObjectName{Schema: rv.Schema, Name: rv.Name})
		if len(names) != 1 || rv.Subquery != nil || rv.TableFunc != nil || len(rv.Columns) > 0 || !ok ||
			rv.Schema == "" && lookupPlannedCTE(cat, rv.Name) != nil {
			// A name without a qualifier can be a column of this item.
			merged = nil
		}
		if merged != nil {
			merged[names[0]] = t
		}
	}
	var out []string
	for name := range collectNonNullableTableNames(s.Where, merged, cat) {
		if !own[name] {
			out = append(out, name)
		}
	}
	return out
}

// strictOperandRefs returns the operand's column references that must be
// non-NULL for the operand itself to be non-NULL — PG's
// find_nonnullable_vars applied to an `IS NOT NULL` operand at
// top_level=false (postgres/src/backend/optimizer/util/clauses.c).
// Only strict-preserving constructs are descended: bare vars, strict
// operators, strict builtin functions (catalog proisstrict — resolved by
// proname, so SQL special forms spelled as calls here — coalesce,
// nullif, greatest, least — miss the pg_proc lookup exactly as their
// dedicated non-strict node types miss PG's walker), casts, collations,
// and NOT/unary. A ROW is not NULL if its elements are. CASE, non-strict functions, and everything else contribute
// nothing — they can be non-NULL while any of their inputs are NULL.
// M0146-0015j.
func strictOperandRefs(e parser.Expr, tableMap map[string]*catalog.Table, cat catalog.Catalog) []parser.Expr {
	if e == nil {
		return nil
	}
	var out []parser.Expr
	switch x := e.(type) {
	case *parser.ColumnRef:
		out = append(out, x)
	case *parser.BinaryOp:
		if isStrictOp(x.Op, x.Left, x.Right, tableMap, cat) {
			out = append(out, strictOperandRefs(x.Left, tableMap, cat)...)
			out = append(out, strictOperandRefs(x.Right, tableMap, cat)...)
		}
	case *parser.UnaryOp:
		out = strictOperandRefs(x.Operand, tableMap, cat)
	case *parser.CastExpr:
		if strictCast(x, cat) {
			out = strictOperandRefs(x.Operand, tableMap, cat)
		}
	case *parser.CollateExpr:
		out = strictOperandRefs(x.Operand, tableMap, cat)
	case *parser.FuncCall:
		args := x.Args
		if strings.Contains(x.Name.Name, "_extract_path") {
			args = args[:min(1, len(args))] // the others are VARIADIC, an array
		}
		if strictFunction(x, cat) {
			for _, arg := range args {
				out = append(out, strictOperandRefs(arg, tableMap, cat)...)
			}
		}
	}
	return out
}

// strictFunction reports whether every function that x can mean is strict. The
// types of the arguments are not known here.
func strictFunction(x *parser.FuncCall, cat catalog.Catalog) bool {
	if x.Name.Name == "" || x.Over != nil {
		return false
	}
	var user []*catalog.Routine
	if cat != nil {
		if rs := cat.Routines(); rs != nil {
			user = rs.LookupByName(x.Name)
		}
	}
	var builtin []uint32
	if x.Name.Schema == "" || x.Name.Schema == "pg_catalog" {
		builtin = catalog.BuiltinProcOIDsByName(strings.ToLower(x.Name.Name))
	}
	return len(user)+len(builtin) > 0 &&
		!slices.ContainsFunc(user, func(r *catalog.Routine) bool { return !r.Strict || slices.Contains(r.ArgModes, "v") }) &&
		!slices.ContainsFunc(builtin, func(oid uint32) bool { return !catalog.IsStrictProc(oid) })
}

// isStrictOp reports whether a binary operator is strict — that is, it returns
// NULL (not TRUE or FALSE) when any operand is NULL.
//
// PG's comparison operators (=, <>, <, <=, >, >=) are always strict (every
// btree operator class member must be strict). For these we take the fast path
// without consulting the catalog.
//
// For other operators, we resolve column types from tableMap to look up the
// operator OID via LookupOperatorForNode, then check the underlying function's
// proisstrict flag via catalog.IsStrictProc. When operand types can't be
// resolved, we return false (conservative).
func isStrictOp(op parser.OpCode, left, right parser.Expr, tableMap map[string]*catalog.Table, cat catalog.Catalog) bool {
	if name, ok := parsefunc.BinaryOpNames[op]; ok && catalog.NonStrictUserOperatorNamed(cat, name) {
		// The operands could be of that operator, unless PostgreSQL's fits exactly.
		if tableMap == nil {
			return false
		}
		l, r := operandTypes(left, right, tableMap, cat)
		if _, ok := catalog.LookupOperatorForNode(name, l, r); !ok || l == 0 || r == 0 {
			return false
		}
	}
	// Fast path: comparison operators are always strict.
	if isStrictCompareOp(op) {
		return true
	}
	switch op {
	case parser.OpAdd, parser.OpSub, parser.OpMul, parser.OpDiv, parser.OpMod,
		parser.OpLike, parser.OpNotLike, parser.OpILike, parser.OpNotILike,
		parser.OpRegexMatch, parser.OpRegexIMatch, parser.OpRegexNoMatch, parser.OpRegexINoMatch:
		return true // so are PG's operators of these names, whatever the types
	}

	// For non-comparison operators, try to resolve operand types and check
	// strictness via the catalog.
	if tableMap == nil || cat == nil {
		return false
	}

	leftType, rightType := operandTypes(left, right, tableMap, cat)
	if leftType == 0 || rightType == 0 {
		return false // can't resolve types; conservative
	}

	opName := opToName(op)
	if opName == "" {
		return false
	}

	opEntry, ok := catalog.LookupOperatorForNode(opName, leftType, rightType)
	if !ok {
		return false
	}

	// Check proisstrict on the underlying function (oprcode).
	return catalog.IsStrictProc(opEntry.Code)
}

// operandTypes are the types of the operands of an operator, 0 if not known. A literal
// takes that of the other side.
func operandTypes(left, right parser.Expr, tableMap map[string]*catalog.Table, cat catalog.Catalog) (l, r uint32) {
	l, r = resolveExprType(left, tableMap, cat), resolveExprType(right, tableMap, cat)
	if _, ok := left.(*parser.StringConst); ok && l == 0 {
		l = r
	}
	if _, ok := right.(*parser.StringConst); ok && r == 0 {
		r = l
	}
	return l, r
}

// resolveExprType tries to determine the OID type of a parser expression by
// looking up the column's type in tableMap. Returns 0 if the type can't be
// resolved.
func resolveExprType(e parser.Expr, tableMap map[string]*catalog.Table, cat catalog.Catalog) uint32 {
	// Not TypeNameToOID, which takes the types of users for text.
	oid := func(t catalog.Type) uint32 { return parsefunc.NewCatalog(cat).TypeOID(t) }
	if x, ok := e.(*parser.CastExpr); ok {
		return oid(catalog.Type{Name: x.Type.Name, Args: x.Typmods})
	}
	if x, ok := e.(*parser.IntegerConst); ok && x.Value == int64(int32(x.Value)) {
		return catalog.OIDInt4
	}
	colRef, ok := e.(*parser.ColumnRef)
	if !ok {
		return 0
	}
	tbl, ok := tableMap[colRef.Table]
	if !ok && colRef.Table == "" {
		// Unqualified ref: resolve through unique column ownership
		// (same rule as collectColumnRefTableNamesWalk).
		var owner string
		if owner, ok = resolveUnqualifiedOwner(colRef.Column, tableMap, cat); ok {
			tbl, ok = tableMap[owner]
		}
	}
	if !ok {
		return 0
	}
	col, ok := cat.LookupColumn(tbl, colRef.Column)
	if !ok {
		return 0
	}
	return oid(col.Type)
}

// strictCast reports that the cast x of NULL is NULL. A domain can refuse NULL, and
// the function of CREATE CAST can be not strict.
func strictCast(x *parser.CastExpr, cat catalog.Catalog) bool {
	if cat == nil || HasUserCasts(cat) {
		return false
	}
	_, isDomain := cat.LookupDomain(x.Type.Name)
	return !isDomain
}

// opToName maps parser operator tokens to PG operator names (oprname spelling)
// for catalog lookup. Returns "" for operator tokens that don't correspond to
// a single PG operator (AND, OR, NOT, etc.).
func opToName(op parser.OpCode) string {
	switch op {
	case parser.OpEq:
		return "="
	case parser.OpNe:
		return "<>"
	case parser.OpLt:
		return "<"
	case parser.OpLe:
		return "<="
	case parser.OpGt:
		return ">"
	case parser.OpGe:
		return ">="
	case parser.OpLike:
		return "~~"
	case parser.OpILike:
		return "~~*"
	case parser.OpNotLike:
		return "!~~"
	case parser.OpNotILike:
		return "!~~*"
	case parser.OpRegexMatch:
		return "~"
	case parser.OpRegexIMatch:
		return "~*"
	case parser.OpRegexNoMatch:
		return "!~"
	case parser.OpRegexINoMatch:
		return "!~*"
	case parser.OpOverlap:
		return "&&"
	case parser.OpContains:
		return "@>"
	case parser.OpContainedBy:
		return "<@"
	case parser.OpConcat:
		return "||"
	default:
		return ""
	}
}

// isStrictCompareOp reports whether a comparison operator token is strict.
// All btree comparison operators (=, <>, <, <=, >, >=) are strict in PG —
// this is a fundamental requirement of the btree operator class, so the
// token check alone is sufficient without a catalog lookup.
func isStrictCompareOp(op parser.OpCode) bool {
	switch op {
	case parser.OpEq, parser.OpNe, parser.OpLt, parser.OpLe, parser.OpGt, parser.OpGe:
		return true
	}
	return false
}

// collectColumnRefTableNames extracts table names from all ColumnRef nodes in
// an expression tree. Returns deduplicated names.
//
// Qualified refs record their qualifier. Unqualified refs are resolved through
// unique column ownership over tableMap (a name/alias → *catalog.Table map as
// built by buildTableMap): the ref attributes to the scope table iff exactly
// one scope table owns the column. This mirrors what PG's analyzer does when
// it assigns varnos (an unqualified column owned by exactly one RTE resolves
// there; owned by zero or two+ is an error) — except errors become silent
// skips, which is the conservative direction (fewer demotions, never a wrong
// answer). tableMap or cat nil → unqualified refs are skipped (old behavior).
func collectColumnRefTableNames(e parser.Expr, tableMap map[string]*catalog.Table, cat catalog.Catalog) []string {
	if e == nil {
		return nil
	}
	m := make(map[string]bool)
	collectColumnRefTableNamesWalk(e, m, tableMap, cat)
	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, name)
	}
	return names
}

// resolveUnqualifiedOwner reports the tableMap key of the single scope table
// owning column, or false when cat/tableMap is unavailable or ownership is
// not unique (zero or ambiguous). Uniqueness is order-independent, so map
// iteration order cannot affect the result.
func resolveUnqualifiedOwner(column string, tableMap map[string]*catalog.Table, cat catalog.Catalog) (string, bool) {
	if cat == nil || len(tableMap) == 0 || column == "" {
		return "", false
	}
	if _, ok := tableMap[mergedAnyKey]; ok {
		return "", false
	}
	owner := ""
	count := 0
	for key, tbl := range tableMap {
		if tbl == nil {
			continue
		}
		if _, ok := cat.LookupColumn(tbl, column); ok {
			owner = key
			count++
			if count > 1 {
				return "", false
			}
		}
	}
	if count != 1 || owner == mergedColumnsKey {
		return "", false
	}
	return owner, true
}

func collectColumnRefTableNamesWalk(e parser.Expr, dst map[string]bool, tableMap map[string]*catalog.Table, cat catalog.Catalog) {
	if e == nil {
		return
	}
	switch x := e.(type) {
	case *parser.ColumnRef:
		if x.Table != "" {
			dst[x.Table] = true
		} else if owner, ok := resolveUnqualifiedOwner(x.Column, tableMap, cat); ok {
			dst[owner] = true
		}
	case *parser.BinaryOp:
		collectColumnRefTableNamesWalk(x.Left, dst, tableMap, cat)
		collectColumnRefTableNamesWalk(x.Right, dst, tableMap, cat)
	case *parser.UnaryOp:
		collectColumnRefTableNamesWalk(x.Operand, dst, tableMap, cat)
	case *parser.IsNullExpr:
		collectColumnRefTableNamesWalk(x.Operand, dst, tableMap, cat)
	case *parser.FuncCall:
		for _, arg := range x.Args {
			collectColumnRefTableNamesWalk(arg, dst, tableMap, cat)
		}
	}
}

// stripForcingNullQuals returns a REWRITTEN copy of `where` with the
// top-level `IS NULL` conjunct(s) that forced a LEFT->ANTI demotion
// (R40/K69, `reduceOuterJoins`'s S9.3 rule) elided. It mirrors
// `collectForcedNullColumnKeysWalk`'s top-level-AND-only descent exactly, so it can
// only drop a conjunct that function already certified as forcing the
// demotion — never a nested OR/NOT/function-call qual PG's own
// `find_forced_null_vars` would not have looked at either.
//
// This is PG's own rule, not an invented one: `reduce_outer_joins`'s
// comment (prepjointree.c) states "The IS NULL clause then becomes
// redundant, and must be removed to prevent bogus selectivity
// calculations" — an ANTI join's output has no nullable-side column left
// for that qual to test, so leaving it in place would filter every
// surviving row instead of doing nothing (K30).
//
// `where` itself is never mutated — same discipline `canonicalizeQual`
// already uses one call site below this in `planSelect`; the parse tree
// is shared with view/rule deparsers. Returns nil when every top-level
// conjunct was elided (a WHERE clause that was ONLY the forcing IS NULL
// test); callers must treat a nil result as "no Filter node needed", the
// same convention the single-relation arm already uses for
// restriction_is_always_true.
func stripForcingNullQuals(where parser.Expr, antiCols map[string]bool, tableMap map[string]*catalog.Table, cat catalog.Catalog) parser.Expr {
	if len(antiCols) == 0 {
		return where
	}
	return stripForcingNullWalk(where, true, antiCols, tableMap, cat)
}

func stripForcingNullWalk(e parser.Expr, topLevel bool, antiCols map[string]bool, tableMap map[string]*catalog.Table, cat catalog.Catalog) parser.Expr {
	if e == nil {
		return nil
	}
	switch x := e.(type) {
	case *parser.IsNullExpr:
		// Mirror collectForcedNullColumnKeys' certification exactly: only a
		// non-negated IS NULL whose operand's referenced COLUMNS are ALL in
		// antiCols is dropped — the same keys `antiForcingColumns` certified
		// as forcing the conversion. A multi-column operand mixing a forcing
		// column with a non-forcing one is conservatively kept, since the
		// latter may still be doing real filtering work.
		if !x.Negated {
			keys := collectColumnRefColumnKeys(x.Operand, tableMap, cat)
			if len(keys) > 0 {
				allForced := true
				for _, key := range keys {
					if !antiCols[key] {
						allForced = false
						break
					}
				}
				if allForced {
					return nil
				}
			}
		}
		return e

	case *parser.BinaryOp:
		// AND: strip each child independently (top level only — same
		// no-OR-descent rule as collectForcedNullColumnKeysWalk). A dropped child
		// collapses the AND to its surviving sibling; dropping both
		// collapses to nil (no residual predicate at this node).
		if x.Op == parser.OpAnd && topLevel {
			left := stripForcingNullWalk(x.Left, true, antiCols, tableMap, cat)
			right := stripForcingNullWalk(x.Right, true, antiCols, tableMap, cat)
			switch {
			case left == nil && right == nil:
				return nil
			case left == nil:
				return right
			case right == nil:
				return left
			case left == x.Left && right == x.Right:
				return e
			default:
				out := *x
				out.Left = left
				out.Right = right
				return &out
			}
		}
	}
	return e
}

// rangeVarNames returns the names by which a RangeVar can be referenced:
// its alias (if any) and its relation name.
func rangeVarNames(rv parser.RangeVar) []string {
	if inner, ok := rv.GroupedJoin(); ok {
		names := rangeVarNames(inner.Base)
		for _, j := range inner.Joins {
			names = append(names, rangeVarNames(j.Right)...)
		}
		return names
	}
	if rv.Alias != "" {
		return []string{rv.Alias}
	}
	if rv.Name != "" {
		return []string{rv.Name}
	}
	return nil
}

// rangeVarPrimaryName returns the primary name for a RangeVar: alias if set,
// otherwise relation name.
func rangeVarPrimaryName(rv parser.RangeVar) string {
	if rv.Alias != "" {
		return rv.Alias
	}
	return rv.Name
}

// anyNameIn reports whether any name in names exists in set.
func anyNameIn(names []string, set map[string]bool) bool {
	for _, name := range names {
		if set[name] {
			return true
		}
	}
	return false
}

// ---- column-granularity variants for the S9.3 LEFT->ANTI rule (R40/K69) ----
//
// PG uses TWO different granularities in reduce_outer_joins_pass2, and the
// difference is load-bearing:
//
//   - the LEFT->INNER reduction tests `bms_overlap(nonnullable_rels,
//     right_state->relids)` — find_nonnullable_RELS, RELATION granularity;
//   - the LEFT->ANTI reduction tests `mbms_overlap_sets(nonnullable_vars,
//     forced_null_vars)` — find_nonnullable_VARS, COLUMN granularity
//     (prepjointree.c:3379-3403).
//
// goopg used table granularity for BOTH, which is correct for INNER and
// OVER-EAGER for ANTI: `a LEFT JOIN b ON a.id = b.id WHERE b.y IS NULL` has
// the ON strict for `b.id` and the WHERE forcing `b.y` — DIFFERENT columns, so
// PG keeps the LEFT join and applies the IS NULL as a filter (verified on the
// 18.3 oracle: `Merge Left Join` + `Filter: (b.y IS NULL)`). goopg demoted it
// to ANTI. That was invisible while no ANTI verdict reached a plan (K30); the
// R40 transplant made it reachable, and it showed up as
// `TestNonSpineOuterAdmissionValues` failing to resolve the nullable-side
// column an ANTI join no longer publishes.
//
// Q78's real shape is unaffected and still converts, because there the SAME
// column carries both roles: `ON wr_order_number = ws_order_number ...
// WHERE wr_order_number IS NULL` (oracle: `Merge Anti Join`, IS NULL dropped).
//
// Keys are "table\x00column" — table is the alias when one is present, matching
// rangeVarPrimaryName / collectColumnRefTableNames' own attribution rule.

const colKeySep = "\x00"

func makeColKey(table, column string) string { return table + colKeySep + column }

// colKeyTable returns the table part of a key produced by makeColKey.
func colKeyTable(key string) string {
	if i := strings.Index(key, colKeySep); i >= 0 {
		return key[:i]
	}
	return key
}

// collectColumnRefColumnKeys is collectColumnRefTableNames at column
// granularity: it attributes each ColumnRef by the same rule (qualifier when
// present, unique column ownership otherwise) but keeps the column name too.
func collectColumnRefColumnKeys(e parser.Expr, tableMap map[string]*catalog.Table, cat catalog.Catalog) []string {
	if e == nil {
		return nil
	}
	m := make(map[string]bool)
	collectColumnRefColumnKeysWalk(e, m, tableMap, cat)
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	return keys
}

func collectColumnRefColumnKeysWalk(e parser.Expr, dst map[string]bool, tableMap map[string]*catalog.Table, cat catalog.Catalog) {
	if e == nil {
		return
	}
	switch x := e.(type) {
	case *parser.ColumnRef:
		if x.Table != "" {
			dst[makeColKey(x.Table, x.Column)] = true
		} else if owner, ok := resolveUnqualifiedOwner(x.Column, tableMap, cat); ok {
			dst[makeColKey(owner, x.Column)] = true
		}
	case *parser.BinaryOp:
		collectColumnRefColumnKeysWalk(x.Left, dst, tableMap, cat)
		collectColumnRefColumnKeysWalk(x.Right, dst, tableMap, cat)
	case *parser.UnaryOp:
		collectColumnRefColumnKeysWalk(x.Operand, dst, tableMap, cat)
	case *parser.IsNullExpr:
		collectColumnRefColumnKeysWalk(x.Operand, dst, tableMap, cat)
	case *parser.FuncCall:
		for _, arg := range x.Args {
			collectColumnRefColumnKeysWalk(arg, dst, tableMap, cat)
		}
	}
}

// collectNonNullableColumnKeys is collectNonNullableTableNames at column
// granularity — goopg's find_nonnullable_vars. Same descent and same
// strictness test; only the key is finer.
func collectNonNullableColumnKeys(e parser.Expr, tableMap map[string]*catalog.Table, cat catalog.Catalog) map[string]bool {
	w := nonNullableWalk{tableMap: tableMap, cat: cat}
	w.keys = func(ref parser.Expr) []string { return collectColumnRefColumnKeys(ref, tableMap, cat) }
	return w.of(e, true)
}

// collectForcedNullColumnKeys is find_forced_null_vars (clauses.c): it descends
// into top-level AND, never into OR.
func collectForcedNullColumnKeys(e parser.Expr, tableMap map[string]*catalog.Table, cat catalog.Catalog) map[string]bool {
	result := make(map[string]bool)
	collectForcedNullColumnKeysWalk(e, true, result, tableMap, cat)
	return result
}

func collectForcedNullColumnKeysWalk(e parser.Expr, topLevel bool, dst map[string]bool, tableMap map[string]*catalog.Table, cat catalog.Catalog) {
	if e == nil {
		return
	}
	switch x := e.(type) {
	case *parser.IsNullExpr:
		// Plain `var IS NULL` only, matching PG's find_forced_null_var
		// (same operand restriction as the table-name twin). M0146-0015j.
		if !x.Negated {
			if _, ok := x.Operand.(*parser.ColumnRef); ok {
				for _, key := range collectColumnRefColumnKeys(x.Operand, tableMap, cat) {
					dst[key] = true
				}
			}
		}
	case *parser.BinaryOp:
		if x.Op == parser.OpAnd && topLevel {
			collectForcedNullColumnKeysWalk(x.Left, true, dst, tableMap, cat)
			collectForcedNullColumnKeysWalk(x.Right, true, dst, tableMap, cat)
		}
	}
}

// antiForcingColumns returns the columns of `rightNames` that carry BOTH roles
// PG's ANTI test requires — forced null from above AND non-nullable by this
// join's own quals — i.e. `mbms_overlap_sets(nonnullable_vars,
// forced_null_vars)` restricted to the join's right relids. A non-empty result
// is exactly PG's `bms_overlap(overlap, right_state->relids)` being true, and
// the keys ARE the conjuncts to drop when the conversion is transplanted to a
// plan (stripForcingNullQuals).
func antiForcingColumns(accumulatedFNCols, localNNCols map[string]bool, rightNames []string) map[string]bool {
	if len(accumulatedFNCols) == 0 || len(localNNCols) == 0 {
		return nil
	}
	var out map[string]bool
	for key := range accumulatedFNCols {
		if !localNNCols[key] {
			continue
		}
		if !containsName(rightNames, colKeyTable(key)) {
			continue
		}
		if out == nil {
			out = make(map[string]bool)
		}
		out[key] = true
	}
	return out
}

// mergeSets adds the members of from to a set that can be nil.
func mergeSets(to, from map[string]bool) map[string]bool {
	if len(from) == 0 {
		return to
	}
	if to == nil {
		to = map[string]bool{}
	}
	maps.Copy(to, from)
	return to
}

// withoutConjuncts is e without the conjuncts in drop.
func withoutConjuncts(e parser.Expr, drop map[parser.Expr]bool) parser.Expr {
	if len(drop) == 0 {
		return e
	}
	all := splitParserConjuncts(e, nil)
	keep := slices.DeleteFunc(slices.Clone(all), func(c parser.Expr) bool { return drop[c] })
	if len(keep) == len(all) {
		return e
	}
	return andParserConjuncts(keep)
}
