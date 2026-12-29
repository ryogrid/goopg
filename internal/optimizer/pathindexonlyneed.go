package optimizer

// M0134-0187 — the per-base-rel NEEDED-COLUMN set, PG's `reltarget` +
// `attr_needed` (`build_base_rel_tlists`, initsplan.c:114) at the fidelity this
// seam can reach. See docs/design/not_ralph/pg-plan-parity/DESIGN.md §15/§21.
//
// `check_index_only` (indxpath.c:1010) asks one question: does this index
// supply every column of this relation that the rest of the query reads? PG
// answers it from `rel->reltarget->exprs` plus the attributes each clause
// needs, both attributed to a specific RTE. goopg's search boundary has
// neither — the statement's projection is not built until after the search
// returns. So the set is collected from the statement AST, by COLUMN NAME,
// and the approximation runs deliberately in ONE direction:
//
//   - Names are not attributed to a relation. A name used for `orders` also
//     counts as needed for `customer` if `customer` has a column of that name.
//     That OVER-states the requirement — an index has MORE to cover, so fewer
//     index-only paths are offered. It never omits a column.
//   - Anything the walker does not enumerate — a node type, a `SELECT *`, a
//     set operation — abandons the whole set (`ok=false`) and the producer
//     offers nothing. An index-only scan that drops a column the query reads
//     returns wrong rows, so silence is the only safe answer.
//
// The `default:` arms below are therefore load-bearing.
// `collectColumnRefTableNamesWalk` (reduce_outer_joins.go) has the same shape
// with the opposite default — correct for its own conservative question and a
// wrong-answer bug if reused here (rule #2).

import (
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// neededColumnNames returns every column name the statement reads, and whether
// the answer is TRUSTWORTHY. A false second return means "assume every column
// of every relation is needed" — the caller must then offer no index-only path.
func neededColumnNames(s *parser.SelectStmt) (map[string]bool, bool) {
	if s == nil {
		return nil, false
	}
	dst := make(map[string]bool, 16)
	dst[neededMarkersKey] = true
	if !collectStmtColumnNames(s, dst) {
		return nil, false
	}
	return dst, true
}

// withStarColumns is collect(s), neededColumnNames or outputColumnNames, with `*` and
// `t.*` of the select list as the columns of the tables that they are for, if other
// relations take part: those of IN and EXISTS, or tables that no star is for.
func withStarColumns(collect func(*parser.SelectStmt) (map[string]bool, bool), s *parser.SelectStmt, ctx *resolveContext) (map[string]bool, bool) {
	s = withoutPulledLateral(s, ctx.pulledDerived)
	if names, ok := starColumns(collect, s, ctx); ok {
		return names, true
	}
	names, ok := collect(withoutPulledStars(s, ctx.pulledDerived))
	if !ok {
		return nil, false
	}
	for _, t := range s.Targets {
		if star, ok := t.Expr.(*parser.StarExpr); ok && star.Table != "" {
			for _, r := range ctx.pulledDerived {
				if r.alias != star.Table {
					continue
				}
				for _, name := range r.names {
					names[name], names[neededQualKey(r.alias, name)] = true, true
				}
			}
		}
	}
	return names, true
}

// starColumns is withStarColumns if each star is of tables with known columns.
func starColumns(collect func(*parser.SelectStmt) (map[string]bool, bool), s *parser.SelectStmt, ctx *resolveContext) (map[string]bool, bool) {
	plain := withoutStarTargets(s, true)
	if plain == s {
		return collect(s)
	}
	names, ok := collect(plain)
	if !ok {
		return nil, false
	}
	unread := false // a table that no star is for
	stars := make([]*parser.StarExpr, 0, len(s.Targets))
	for _, t := range s.Targets {
		if star, ok := t.Expr.(*parser.StarExpr); ok {
			stars = append(stars, star)
		}
	}
	found := map[*parser.StarExpr]bool{}
	for _, rv := range groupedFromItems(s.From) {
		qual := rv.Alias
		if qual == "" {
			qual = rv.Name
		}
		read := false
		for _, star := range stars {
			if star.Table == "" || star.Table == qual {
				found[star], read = true, true
			}
		}
		if !read {
			unread = true
			continue
		}
		if at := slices.IndexFunc(ctx.pulledDerived, func(r *pulledDerivedRel) bool { return r.alias == qual }); at >= 0 {
			unread = true // addPulledBodyColumnNames has what the body reads
			for _, name := range ctx.pulledDerived[at].names {
				names[name], names[neededQualKey(qual, name)] = true, true
			}
			continue
		}
		known := false
		for i := range ctx.bindings {
			b := &ctx.bindings[i]
			if b.alias != qual && (b.alias != "" || b.table == nil || b.table.Name != qual) {
				continue
			}
			if b.table == nil || b.base != nil || len(b.star)+len(b.viewCols) > 0 {
				return nil, false
			}
			known = true
			for _, c := range b.table.Columns {
				names[c.Name], names[neededQualKey(qual, c.Name)] = true, true
			}
		}
		if !known {
			return nil, false
		}
	}
	if len(found) < len(stars) || !unread && !hasParserSublink(s.Where) {
		return nil, false // a star of an outer query or of a join, or everything is read
	}
	return names, true
}

// M0146-0005bq-b — per-relation attribution for the qualified references.
//
// The name set over-states on purpose (file header), but for a table read
// under two aliases it over-states by a whole relation: TPC-DS Q18 reads
// `cd1.cd_gender` and `cd2.cd_demo_sk`, so `cd_gender` counted as needed for
// cd2 too and PG's `Index Only Scan ... cd2` probe was refused. Alongside the
// plain names the collector records, per reference, the qualifier it was
// written with (or that it had none), in marker keys no column name can
// collide with. A relation read as alias A then needs a column only when some
// reference is UNQUALIFIED (it may be A's) or is qualified by A. An
// unqualified reference still counts for every relation, so the attribution
// narrows only what another alias's qualified reads added — never below what
// the relation itself reads. A qualifier that names some other scope's
// relation by the same alias still counts for A: over-stating, never under.
const neededMarkersKey = "\x00markers"

// neededWholeRowKey marks a relation that is read as a whole row.
func neededWholeRowKey(qual string) string { return "\x00w\x00" + qual }

func neededUnqualKey(col string) string { return "\x00u\x00" + col }

func neededQualKey(qual, col string) string {
	return "\x00q\x00" + qual + "\x00" + col
}

// neededColumnNamedFor reports whether column col of the relation read under
// qualifier qual is needed. Without the markers (a set built by an older
// path), or without a qualifier to attribute by, it falls back to the name
// alone.
func neededColumnNamedFor(needed map[string]bool, qual, col string) bool {
	if qual == "" || !needed[neededMarkersKey] {
		return needed[col]
	}
	return needed[neededUnqualKey(col)] || needed[neededQualKey(qual, col)]
}

// expandWholeRowColumnNames widens the needed and output sets for each
// whole-row reference (M0146-0047a). A bare name that is a FROM relation's
// alias — `SELECT a.id, b FROM wa a JOIN wb b ...` — reads every column of
// that relation (PG: a whole-row Var, varattno 0, which pull_varattnos /
// build_base_rel_tlists turn into attr_needed for all of its attributes).
// The collectors record it as an ordinary unqualified name, which matches no
// column, so the narrowed join kept only the join key and the row came out
// `(1,,)`. Each such relation's columns are added as qualified reads
// (neededQualKey), plus the plain name neededKeepSet matches on.
//
// A bare name is a whole-row reference only when it is not a column:
// transformColumnRef tries colNameToVar first and falls back to the relation
// name only when no column matches. The sets themselves carry no scope, so
// the decision is taken per scope from the names written IN that scope:
//
//   - the statement: its own references (the collectors do not descend into
//     FROM subqueries; sublinks are included and see these relations), and
//     the columns of its own FROM relations;
//   - each pulled-up derived body, at every depth: the names collected from the body alone,
//     and the columns of the body's own FROM relations — a non-LATERAL
//     derived table does not see its parent's FROM list.
//
// TPC-H Q9's outer `nation` is the derived table's column, written in the
// outer scope; the body's `nation` relation is never named bare inside the
// body, so it is not expanded. A relation whose output names are unknown
// here (a function, a subquery not pulled up and without column aliases)
// contributes none, which can only expand more — over-keeping is the safe
// direction (file header).
func expandWholeRowColumnNames(ctx *resolveContext, s *parser.SelectStmt, cat catalog.Catalog) {
	if ctx == nil || s == nil || cat == nil {
		return
	}
	if ctx.neededColsKnown && !addSublinkRows(ctx.neededCols, cat) {
		ctx.neededCols, ctx.neededColsKnown = nil, false
	}
	if ctx.outputColsKnown && !addSublinkRows(ctx.outputCols, cat) {
		ctx.outputCols, ctx.outputColsKnown = nil, false
	}
	var sets []map[string]bool
	if ctx.neededColsKnown && ctx.neededCols != nil {
		sets = append(sets, ctx.neededCols)
	}
	if ctx.outputColsKnown && ctx.outputCols != nil {
		sets = append(sets, ctx.outputCols)
	}
	if len(sets) == 0 {
		return
	}
	pulledBodies := map[string]*parser.SelectStmt{}
	for _, r := range ctx.pulledDerived {
		pulledBodies[r.alias] = r.body
	}
	lookup := func(rv parser.RangeVar) *catalog.Table {
		if rv.Subquery != nil || rv.TableFunc != nil || rv.Name == "" {
			return nil
		}
		t, ok := cat.LookupTable(parser.ObjectName{Schema: rv.Schema, Name: rv.Name})
		if !ok {
			return nil
		}
		return t
	}
	// keep adds every column of rv to the sets.
	var keep func(rv parser.RangeVar, depth int)
	keep = func(rv parser.RangeVar, depth int) {
		qual := rv.Alias
		if qual == "" {
			qual = rv.Name
		}
		add := func(cols []catalog.Column) {
			for _, set := range sets {
				for _, c := range cols {
					set[c.Name] = true
					set[neededQualKey(qual, c.Name)] = true
				}
			}
		}
		// The names the FROM item gives its columns, `AS t (c1, c2)`
		// included.
		for _, b := range ctx.bindings {
			if b.table != nil && b.alias == qual {
				add(b.table.Columns)
			}
		}
		if t := lookup(rv); t != nil {
			add(t.Columns)
		}
		// P0-E28: a derived table named bare (a whole-row reference)
		// reads every column its body selects; over-keep every column of
		// the body's own FROM tables (the safe direction), whether the
		// body was pulled up or not.
		if rv.Subquery == nil || depth > 16 {
			return
		}
		body := pulledBodies[qual]
		if body == nil {
			body = rv.Subquery
		}
		for _, in := range groupedFromItems(body.From) {
			keep(in, depth+1)
		}
	}
	// expandScope expands, in every set, each relation of `from` that the
	// scope's own references name bare while no relation of the scope has a
	// column of that name. pulled are the pulled-up tables of `from`.
	expandScope := func(stmt *parser.SelectStmt, pulled []*pulledDerivedRel) {
		pulledNames := map[string][]string{}
		for _, r := range pulled {
			pulledNames[r.alias] = r.names
		}
		written := make(map[string]bool, 16)
		written[neededMarkersKey] = true
		if !collectStmtColumnNames(withoutStarTargets(stmt, true), written) { // a star is no name of a relation
			// Unaccounted references: assume every relation is read whole.
			written = nil
		}
		// The bodies of LATERAL ones can name the relations here too.
		var lateral func([]*pulledDerivedRel)
		lateral = func(pulled []*pulledDerivedRel) {
			for _, r := range pulled {
				if r.left != nil && r.body != nil && written != nil && !collectStmtColumnNames(withoutStarTargets(r.body, true), written) {
					written = nil
				}
				lateral(r.inner)
			}
		}
		lateral(pulled)
		rels := groupedFromItems(stmt.From)
		visible := map[string]bool{}
		for _, rv := range rels {
			switch {
			case rv.Subquery != nil && pulledNames[rv.Alias] != nil:
				// A pulled body's names already apply its alias list,
				// leading columns renamed and the rest kept (M0146-0028g).
				for _, n := range pulledNames[rv.Alias] {
					visible[n] = true
				}
			case len(rv.Columns) > 0:
				for _, c := range rv.Columns {
					visible[c] = true
				}
			case rv.Subquery != nil:
				for _, n := range pulledNames[rv.Alias] {
					visible[n] = true
				}
			default:
				if t := lookup(rv); t != nil {
					for _, c := range t.Columns {
						visible[c.Name] = true
					}
				}
			}
		}
		for _, rv := range rels {
			qual := rv.Alias
			if qual == "" {
				qual = rv.Name
			}
			if written != nil && !written[neededUnqualKey(qual)] {
				continue
			}
			if visible[qual] {
				continue
			}
			for _, set := range sets {
				set[neededWholeRowKey(qual)] = true
			}
			keep(rv, 0)
		}
	}
	expandScope(withoutPulledStars(withoutPulledLateral(s, ctx.pulledDerived), ctx.pulledDerived), ctx.pulledDerived)
	var expandBodies func([]*pulledDerivedRel)
	expandBodies = func(pulled []*pulledDerivedRel) {
		for _, r := range pulled {
			if r.body != nil {
				expandScope(withoutPulledStars(r.body, r.inner), r.inner)
			}
			expandBodies(r.inner)
		}
	}
	expandBodies(ctx.pulledDerived)
	for _, set := range sets {
		addTableColumnNames(set, ctx.bindings)
	}
	if ctx.neededColsKnown {
		addVirtualSources(ctx, cat)
	}
}

// neededWithoutConditions returns the needed names as they are if the scan of a
// partial index leaves out conditions that its predicate implies, or nil if that is
// not known. The conditions are given by their conditionKey.
func neededWithoutConditions(ctx *resolveContext, s *parser.SelectStmt, cat catalog.Catalog) func(map[string]bool) map[string]bool {
	if !ctx.neededColsKnown || !ctx.outputColsKnown {
		return nil
	}
	key := func(c parser.Expr) string {
		var names []string
		walkParserColumnRefs(reflect.ValueOf(c), func(cr *parser.ColumnRef) { names = append(names, cr.Column) }, func(parser.Expr) bool { return false }, 0)
		return conditionKey(c.Pos(), names)
	}
	// Two texts, that of a view and the statement, can have a key twice.
	first, differ := map[string]parser.Expr{}, map[string]bool{}
	count := func(c parser.Expr) parser.Expr {
		k := key(c)
		if f, dup := first[k]; dup && !reflect.DeepEqual(f, c) {
			differ[k] = true
		}
		first[k] = c
		return c
	}
	mapConditions(s, count)
	mapPulledConditions(ctx.pulledDerived, count)
	before := *ctx
	return func(implied map[string]bool) map[string]bool {
		keep := func(c parser.Expr) parser.Expr {
			if k := key(c); implied[k] && !differ[k] {
				return nil
			}
			return c
		}
		c := before
		c.outputCols, c.outputColsKnown = nil, false
		c.pulledDerived = mapPulledConditions(before.pulledDerived, keep)
		rest := mapConditions(s, keep)
		c.neededCols, c.neededColsKnown = withStarColumns(neededColumnNames, rest, &c)
		addPulledBodyColumnNames(&c)
		expandWholeRowColumnNames(&c, rest, cat)
		if !c.neededColsKnown {
			return nil
		}
		return c.neededCols
	}
}

// conditionKey identifies a condition of the text after its resolution. A condition
// made of a part of another has its position, but not all of its columns.
func conditionKey(pos int, columns []string) string {
	return strconv.Itoa(pos) + "\x00" + strings.Join(columns, "\x00")
}

// mapConditions is s with fn applied to the conditions of WHERE and ON and to those of
// the IN and EXISTS among them; fn returns nil to leave one out.
func mapConditions(s *parser.SelectStmt, fn func(parser.Expr) parser.Expr) *parser.SelectStmt {
	list := func(e parser.Expr) (kept parser.Expr) {
		if e == nil {
			return nil
		}
		for _, c := range collectAndConjuncts(e) {
			switch x := c.(type) {
			case *parser.ExistsExpr:
				cp := *x
				cp.Subquery = mapConditions(x.Subquery, fn)
				c = &cp
			case *parser.UnaryOp:
				if e, ok := x.Operand.(*parser.ExistsExpr); ok && x.Op == parser.OpNot {
					sub, cp := *e, *x
					sub.Subquery = mapConditions(e.Subquery, fn)
					cp.Operand = &sub
					c = &cp
				} else if !hasParserSublink(c) {
					c = fn(c)
				}
			case *parser.InExpr:
				if x.Subquery != nil {
					cp := *x
					cp.Subquery = mapConditions(x.Subquery, fn)
					c = &cp
				}
			default:
				if !hasParserSublink(c) {
					c = fn(c)
				}
			}
			switch {
			case c == nil:
			case kept == nil:
				kept = c
			default:
				kept = &parser.BinaryOp{Op: parser.OpAnd, Left: kept, Right: c}
			}
		}
		return kept
	}
	cp := *s
	cp.Where = list(s.Where)
	cp.FromExprs = slices.Clone(s.FromExprs)
	for i := range cp.FromExprs {
		joins := slices.Clone(cp.FromExprs[i].Joins)
		for k := range joins {
			joins[k].On = list(joins[k].On)
		}
		cp.FromExprs[i].Joins = joins
	}
	return &cp
}

// mapPulledConditions is mapConditions for the bodies of pulled-up tables.
func mapPulledConditions(pulled []*pulledDerivedRel, fn func(parser.Expr) parser.Expr) []*pulledDerivedRel {
	out := make([]*pulledDerivedRel, len(pulled))
	for i, r := range pulled {
		cp := *r
		if r.body != nil {
			cp.body = mapConditions(r.body, fn)
		}
		cp.inner = mapPulledConditions(r.inner, fn)
		out[i] = &cp
	}
	return out
}

// addTableColumnNames adds to the needed names, which are those of the
// statement, the tables' own names of the columns that have an alias.
func addTableColumnNames(set map[string]bool, bindings []rangeBinding) {
	added := map[string]bool{}
	for i := range bindings {
		b := &bindings[i]
		if b.base == nil {
			continue
		}
		qual := b.alias
		if qual == "" {
			qual = b.table.Name
		}
		for k, c := range b.table.Columns {
			if neededColumnNamedFor(set, qual, c.Name) || neededColumnNamedFor(set, qual, c.Name) {
				added[b.base.Columns[k].Name] = true
				added[neededQualKey(qual, b.base.Columns[k].Name)] = true
			}
		}
	}
	maps.Copy(set, added)
}

// groupedFromItems is from with the tables of a join in parentheses without an
// alias in its place: they are relations of the same scope.
func groupedFromItems(from []parser.RangeVar) []parser.RangeVar {
	var out []parser.RangeVar
	for _, rv := range from {
		if _, ok := rv.GroupedJoin(); ok {
			out = append(out, groupedFromItems(rv.Subquery.From)...)
		} else {
			out = append(out, rv)
		}
	}
	return out
}

// outputColumnNames returns every column name read ABOVE the statement's
// scan/join tree — the SELECT targets, GROUP BY, DISTINCT ON, ORDER BY,
// HAVING, LIMIT and OFFSET expressions — and whether the answer is
// TRUSTWORTHY. A false second return means "assume every column is read
// above", and the caller must then narrow nothing beyond the statement-wide
// set.
//
// Take2 P4-01 Slice 3 (planner-p4-01-target DESIGN, "Slice 3+"): the union
// needed above the scan/join tree, from which per-joinrel keep-sets derive
// (F1). It is a SUBSET of what neededColumnNames collects — the WHERE, ON,
// USING and FROM clauses are deliberately skipped: their references are
// placed as join quals inside the tree (read at or below the narrow point)
// or survive in the above-root residual (which the seam checks against the
// padded coordinates with a fallback, rather than reasoning about here).
//
// The one exception inside the skipped clauses is SUBLINK constructs
// (EXISTS, scalar subqueries, IN-with-subquery): their outer references —
// the IN operand, correlations — are read by the (possibly unnested)
// semi/anti spine or subplan ABOVE the tree, so the walk descends into
// those constructs alone, collecting everything inside them in needed mode
// (inner-table names over-keep, which is safe). Plain conjuncts contribute
// nothing: a plain reference that is neither placed in-tree nor residual
// is a leaf-local filter evaluated below.
//
// The decline shapes mirror neededColumnNames exactly (same `default:`
// load-bearing arms): anything unenumerated declines the whole set rather
// than risk an under-keep.
func outputColumnNames(s *parser.SelectStmt) (map[string]bool, bool) {
	if s == nil {
		return nil, false
	}
	dst := make(map[string]bool, 16)
	dst[neededMarkersKey] = true
	if !collectOutputColumnNames(s, dst) {
		return nil, false
	}
	return dst, true
}

// collectOutputColumnNames walks one SELECT's above-tree clauses. Derived
// tables are skipped: each is planned by its own `planSelect` call and
// therefore gets its own set.
func collectOutputColumnNames(s *parser.SelectStmt, dst map[string]bool) bool {
	if s == nil {
		return false
	}
	// Shapes whose column usage this walker does not model; an unaccounted
	// reference is a dropped column, so they decline as a group. Mirrors
	// collectStmtColumnNames.
	if s.SetOp != nil || s.SetOpOperand != nil ||
		len(s.ValuesRows) != 0 || len(s.Locking) != 0 {
		return false
	}
	// A WINDOW clause is evaluated above the tree, like the targets.
	if !collectNamedWindowColumnNames(s.WindowClause, dst) {
		return false
	}
	if !collectWithBodyColumnNames(s.With, dst) {
		return false
	}
	// M0146-0005bq-b: a grouping-set clause reads exactly the expressions its
	// sets list (ROLLUP/CUBE/GROUPING SETS expand to them), so walking every
	// set's expressions accounts for it — TPC-DS Q18's ROLLUP had made the
	// whole needed set unknown and every index-only path unofferable.
	if !collectGroupingSetColumnNames(s.GroupingSets, dst) {
		return false
	}
	for _, t := range s.Targets {
		if !collectExprColumnNames(t.Expr, dst) {
			return false
		}
	}
	for _, e := range []parser.Expr{s.Having, s.Limit, s.Offset} {
		if !collectExprColumnNames(e, dst) {
			return false
		}
	}
	for _, group := range [][]parser.Expr{s.GroupBy, s.DistinctOn} {
		for _, e := range group {
			if !collectExprColumnNames(e, dst) {
				return false
			}
		}
	}
	for _, sb := range s.OrderBy {
		if !collectExprColumnNames(sb.Expr, dst) {
			return false
		}
	}
	// WHERE and JOIN ON clauses: plain references are tree-internal (see the
	// outputColumnNames doc); only sublink constructs are descended into.
	// USING(c) and NATURAL name join keys, which the path tree carries as
	// HashKeys/Residual — but NATURAL does not even spell its columns out,
	// so it declines, mirroring the needed collector.
	if !collectSublinkOuterNames(s.Where, dst) {
		return false
	}
	return !slices.ContainsFunc(s.FromExprs, func(it parser.FromExpr) bool { return !collectJoinSublinkNames(it, dst) })
}

func collectJoinSublinkNames(it parser.FromExpr, dst map[string]bool) bool {
	if !collectRangeVarColumnNames(&it.Base, dst) {
		return false
	}
	for _, jn := range it.Joins {
		if inner, ok := jn.Right.GroupedJoin(); ok {
			if !collectJoinSublinkNames(inner, dst) {
				return false
			}
		} else if !collectRangeVarColumnNames(&jn.Right, dst) {
			return false
		}
		if jn.Natural || !collectSublinkOuterNames(jn.On, dst) {
			return false
		}
	}
	return true
}

// collectSublinkOuterNames adds the outer references of the sublink
// constructs in e to dst, skipping every plain reference. It mirrors
// collectExprColumnNames arm for arm so the two cannot drift: a plain
// ColumnRef contributes nothing (tree-internal), while EXISTS / scalar
// subquery / IN-with-subquery interiors are collected whole in needed
// mode via collectStmtColumnNames (their outer references are read above
// the tree; inner-table names over-keep, which is safe). Anything
// collectExprColumnNames declines, this declines too.
func collectSublinkOuterNames(e parser.Expr, dst map[string]bool) bool {
	if e == nil {
		return true
	}
	switch x := e.(type) {
	case *parser.ColumnRef:
		return true

	// Leaves that provably carry no column reference.
	case *parser.IntegerConst, *parser.StringConst, *parser.NumericConst,
		*parser.NullConst, *parser.BooleanConst, *parser.TypedStringLit,
		*parser.IntervalLit, *parser.ParamRef, *parser.DefaultMarker:
		return true

	case *parser.BinaryOp:
		return collectSublinkOuterNames(x.Left, dst) && collectSublinkOuterNames(x.Right, dst)
	case *parser.UnaryOp:
		return collectSublinkOuterNames(x.Operand, dst)
	case *parser.IsNullExpr:
		return collectSublinkOuterNames(x.Operand, dst)
	case *parser.IsBoolExpr:
		return collectSublinkOuterNames(x.Operand, dst)
	case *parser.CastExpr:
		return collectSublinkOuterNames(x.Operand, dst)
	case *parser.CollateExpr:
		return collectSublinkOuterNames(x.Operand, dst)
	case *parser.IsDistinctFromExpr:
		return collectSublinkOuterNames(x.Left, dst) && collectSublinkOuterNames(x.Right, dst)
	case *parser.CaseExpr:
		if !collectSublinkOuterNames(x.Operand, dst) || !collectSublinkOuterNames(x.Else, dst) {
			return false
		}
		for _, w := range x.Whens {
			if !collectSublinkOuterNames(w.When, dst) || !collectSublinkOuterNames(w.Then, dst) {
				return false
			}
		}
		return true
	case *parser.FuncCall:
		// A window function cannot appear in WHERE or JOIN ON (PG's
		// transformWindowFuncCall rejects it), so this arm never meets one;
		// declining stays the safe answer.
		if x.Over != nil {
			return false
		}
		for _, a := range x.Args {
			if !collectSublinkOuterNames(a, dst) {
				return false
			}
		}
		if !collectSublinkOuterNames(x.Filter, dst) {
			return false
		}
		for _, group := range [][]parser.SortBy{x.OrderBy, x.WithinGroup} {
			for _, sb := range group {
				if !collectSublinkOuterNames(sb.Expr, dst) {
					return false
				}
			}
		}
		return true
	case *parser.InExpr:
		// The operand is an OUTER reference (read by the unnested spine),
		// so unlike a plain ColumnRef it is collected whole in needed mode.
		if !collectExprColumnNames(x.Operand, dst) {
			return false
		}
		for _, v := range x.List {
			if !collectSublinkOuterNames(v, dst) {
				return false
			}
		}
		if x.Subquery != nil {
			return collectSublinkBodyNames(x.Subquery, dst)
		}
		return true
	case *parser.ExtractExpr:
		return collectSublinkOuterNames(x.Source, dst)
	case *parser.ExistsExpr:
		return collectSublinkBodyNames(existsBodyForColumns(x.Subquery), dst)
	case *parser.SubqueryExpr:
		return collectSublinkBodyNames(scalarBodyForColumns(x.Inner), dst)
	default:
		return false
	}
}

// collectWithBodyColumnNames walks every CTE body of a WITH list into dst,
// in needed mode (M0146-0147). The WITH list used to decline the whole set.
// Each body is its own query level with its own set, but a body may read an
// enclosing level's columns as outer references (a WITH inside a sublink
// body reads the sublink's outer query), and an inlined body is pulled into
// the referencing scope. Collecting every body's names over-includes, which
// only keeps more columns — the safe direction. PG's check_index_only
// (indxpath.c) reads the attributes the query uses, WITH or not; the decline
// cost TPC-DS Q95 its Index Only Scan on web_returns_pkey. A data-modifying
// CTE, or a body the walker cannot model (a recursive UNION), still declines.
func collectWithBodyColumnNames(w *parser.WithClause, dst map[string]bool) bool {
	if w == nil {
		return true
	}
	for _, cte := range w.CTEs {
		if cte == nil || cte.DMLBody != nil || cte.Query == nil ||
			!collectStmtColumnNames(cte.Query, dst) {
			return false
		}
	}
	return true
}

// collectSublinkBodyNames is collectStmtColumnNames for the query of a sublink,
// with the derived tables of its FROM list: they may read the outer query's
// columns, and when the sublink becomes a join they are pulled up with it.
func collectSublinkBodyNames(s *parser.SelectStmt, dst map[string]bool) bool {
	if !collectStmtColumnNames(s, dst) {
		return false
	}
	if s.With != nil {
		for _, cte := range s.With.CTEs { // their derived tables can read the outer query, too
			if !collectFromBodyNames(cte.Query, dst) {
				return false
			}
		}
	}
	for _, rv := range groupedFromItems(s.From) {
		qual := rv.Alias
		if qual == "" {
			qual = rv.Name
		}
		if len(rv.Columns) > 0 && rv.Subquery == nil && rv.TableFunc == nil {
			dst[neededAliasPrefix+strings.Join(append([]string{rv.Schema, rv.Name, qual}, rv.Columns...), "\x00")] = true
		}
		if rv.Subquery == nil && rv.TableFunc == nil && rv.Name != "" {
			dst[neededViewPrefix+rv.Schema+"\x00"+rv.Name] = true
		}
		if !dst[neededUnqualKey(qual)] {
			continue
		}
		if rv.Subquery != nil {
			// The row of a subquery is read by the names of its outputs.
			names, ok := targetOutputNames(rv.Subquery)
			if !ok || len(rv.Subquery.ValuesRows) > 0 {
				return false
			}
			for n := range names {
				dst[n], dst[neededUnqualKey(n)] = true, true
			}
			for _, t := range rv.Subquery.Targets {
				dst[t.Alias], dst[neededUnqualKey(t.Alias)] = true, true
			}
			for _, n := range rv.Columns {
				dst[n], dst[neededUnqualKey(n)] = true, true
			}
			continue
		}
		if s.With != nil {
			return false
		}
		dst[neededRowPrefix+strings.Join(append([]string{rv.Schema, rv.Name, qual}, rv.Columns...), "\x00")] = true
	}
	return collectFromBodyNames(s, dst)
}

// neededRowPrefix marks a relation of a sublink's body whose row may be read as a
// whole. The join that the sublink becomes keeps all its columns
// (expandWholeRowColumnNames).
const neededRowPrefix = "\x00r\x00"

// neededAliasPrefix marks a table of a sublink's body whose columns have other
// names there.
const neededAliasPrefix = "\x00a\x00"

// neededViewPrefix marks a relation of a sublink's body. If it is a view, the
// columns that its query reads are needed too, for a view is pulled up like a
// subquery.
const neededViewPrefix = "\x00v\x00"

// addSublinkViews adds to set the names in the views marked in it.
func addSublinkViews(set map[string]bool, cat catalog.Catalog) bool {
	seen := map[string]bool{}
	for {
		var views []*parser.SelectStmt
		for k := range set {
			name, ok := strings.CutPrefix(k, neededViewPrefix)
			if !ok || seen[k] {
				continue
			}
			seen[k] = true
			schema, rel, _ := strings.Cut(name, "\x00")
			if _, cte := plannedCTEsOf(cat)[rel]; cte && schema == "" {
				continue
			}
			if t, ok := cat.LookupTable(parser.ObjectName{Schema: schema, Name: rel}); ok && t != nil && t.View != nil && !t.IsMatView {
				views = append(views, t.View)
			}
		}
		if len(views) == 0 {
			return true
		}
		for _, v := range views {
			if !collectDerivedBodyNames(v, set) {
				return false
			}
		}
	}
}

// addSublinkRows adds to set the columns of the relations marked in it. It
// reports false when it does not know them.
func addSublinkRows(set map[string]bool, cat catalog.Catalog) bool {
	if !addSublinkViews(set, cat) {
		return false
	}
	var rows []string
	var aliased []rangeBinding
	for k := range set {
		if strings.HasPrefix(k, neededAliasPrefix) {
			f := strings.Split(k[len(neededAliasPrefix):], "\x00")
			if _, cte := plannedCTEsOf(cat)[f[1]]; cte && f[0] == "" {
				continue // its plan has the names of the query
			}
			if t, ok := cat.LookupTable(parser.ObjectName{Schema: f[0], Name: f[1]}); ok {
				aliased = append(aliased, rangeBinding{table: aliasedTable(parser.RangeVar{Columns: f[3:]}, t), base: t, alias: f[2]})
			}
		}
		if strings.HasPrefix(k, neededRowPrefix) {
			rows = append(rows, k[len(neededRowPrefix):])
		}
	}
	for _, r := range rows {
		f := strings.Split(r, "\x00")
		if _, cte := plannedCTEsOf(cat)[f[1]]; cte && f[0] == "" {
			return false
		}
		t, ok := cat.LookupTable(parser.ObjectName{Schema: f[0], Name: f[1]})
		if !ok {
			return false
		}
		names := slices.Clone(f[3:])
		for _, c := range t.Columns {
			names = append(names, c.Name)
		}
		for _, n := range names {
			set[n] = true
			set[neededQualKey(f[2], n)] = true
		}
	}
	addTableColumnNames(set, aliased)
	return true
}

func collectFromBodyNames(s *parser.SelectStmt, dst map[string]bool) bool {
	for i := range s.From {
		if q := s.From[i].Subquery; q != nil && !collectDerivedBodyNames(q, dst) {
			return false
		}
	}
	return true
}

func collectDerivedBodyNames(q *parser.SelectStmt, dst map[string]bool) bool {
	for _, row := range q.ValuesRows {
		for _, e := range row {
			if !collectExprColumnNames(e, dst) {
				return false
			}
		}
	}
	if q.SetOp == nil && q.SetOpOperand == nil && len(q.ValuesRows) == 0 {
		return collectSublinkBodyNames(q, dst)
	}
	// An arm of a set operation is planned by itself: a star there reads its
	// own tables only, and ORDER BY names output columns.
	if q.SetOp != nil && !collectDerivedBodyNames(q.SetOp.Right, dst) {
		return false
	}
	if q.SetOpOperand != nil {
		return collectDerivedBodyNames(q.SetOpOperand, dst)
	}
	if len(q.ValuesRows) != 0 {
		return true
	}
	arm := *scalarBodyForColumns(q)
	arm.SetOp, arm.OrderBy = nil, nil
	return collectSublinkBodyNames(&arm, dst)
}

// collectStmtColumnNames walks one SELECT's non-FROM clauses. Derived tables
// are skipped: each is planned by its own `planSelect` call and therefore gets
// its own set.
func collectStmtColumnNames(s *parser.SelectStmt, dst map[string]bool) bool {
	if s == nil {
		return false
	}
	// Shapes whose column usage this walker does not model; an unaccounted
	// reference is a dropped column, so they decline as a group.
	if s.SetOp != nil || s.SetOpOperand != nil ||
		len(s.ValuesRows) != 0 || len(s.Locking) != 0 {
		return false
	}
	if !collectNamedWindowColumnNames(s.WindowClause, dst) {
		return false
	}
	if !collectWithBodyColumnNames(s.With, dst) {
		return false
	}
	// M0146-0005bq-b: a grouping-set clause reads exactly the expressions its
	// sets list (ROLLUP/CUBE/GROUPING SETS expand to them), so walking every
	// set's expressions accounts for it — TPC-DS Q18's ROLLUP had made the
	// whole needed set unknown and every index-only path unofferable.
	if !collectGroupingSetColumnNames(s.GroupingSets, dst) {
		return false
	}
	for _, t := range s.Targets {
		if !collectExprColumnNames(t.Expr, dst) {
			return false
		}
	}
	for _, e := range []parser.Expr{s.Where, s.Having, s.Limit, s.Offset} {
		if !collectExprColumnNames(e, dst) {
			return false
		}
	}
	for _, group := range [][]parser.Expr{s.GroupBy, s.DistinctOn} {
		for _, e := range group {
			if !collectExprColumnNames(e, dst) {
				return false
			}
		}
	}
	for _, sb := range s.OrderBy {
		if !collectExprColumnNames(sb.Expr, dst) {
			return false
		}
	}
	// ON clauses: a column that appears ONLY in an ON clause is still read by
	// the scan beneath it.
	for _, it := range s.FromExprs {
		if !collectJoinColumnNames(it, dst) {
			return false
		}
	}
	for i := range s.From {
		if !collectRangeVarColumnNames(&s.From[i], dst) {
			return false
		}
	}
	return true
}

func collectJoinColumnNames(it parser.FromExpr, dst map[string]bool) bool {
	if !collectRangeVarColumnNames(&it.Base, dst) {
		return false
	}
	for _, jn := range it.Joins {
		if inner, ok := jn.Right.GroupedJoin(); ok {
			if !collectJoinColumnNames(inner, dst) {
				return false
			}
		} else if !collectRangeVarColumnNames(&jn.Right, dst) {
			return false
		}
		// USING(c) and NATURAL both name columns on both sides; NATURAL
		// does not even spell them out, so it declines.
		if jn.Natural {
			return false
		}
		for _, u := range jn.Using {
			dst[u] = true
			dst[neededUnqualKey(u)] = true
		}
		if !collectExprColumnNames(jn.On, dst) {
			return false
		}
	}
	return true
}

// collectRangeVarColumnNames accounts for one FROM item. A plain table or a
// derived table (planned by its own planSelect) contributes nothing, a LATERAL
// item and a function what they may read of the items to their left; anything
// that can hide an expression declines.
func collectRangeVarColumnNames(rv *parser.RangeVar, dst map[string]bool) bool {
	if rv == nil {
		return true
	}
	if rv.TableSample != nil {
		return false
	}
	if f := rv.TableFunc; f != nil {
		args := slices.Clone(f.Args)
		for _, r := range f.RowsFuncs {
			args = append(args, r.Args...)
		}
		return !slices.ContainsFunc(args, func(e parser.Expr) bool { return !collectExprColumnNames(e, dst) })
	}
	// A star without a name is the columns of the body's own items.
	return !rv.Lateral || rv.Subquery != nil && collectDerivedBodyNames(scalarBodyForColumns(rv.Subquery), dst)
}

// collectExprColumnNames adds every `ColumnRef.Column` in e to dst. Returns
// false the moment it meets something it cannot account for.
func collectExprColumnNames(e parser.Expr, dst map[string]bool) bool {
	if e == nil {
		return true
	}
	switch x := e.(type) {
	case *parser.ColumnRef:
		names := []string{x.Column}
		if catalog.IsHeaderColumn(x.Column) {
			names = append(names, "ctid", "tableoid") // what it is read by
		}
		for _, name := range names {
			dst[name] = true
			// M0146-0005bq-b: which relation the name was read FROM, as far as
			// the text says — see neededQualKey.
			if x.Table == "" {
				dst[neededUnqualKey(name)] = true
			} else {
				dst[neededQualKey(x.Table, name)] = true
			}
		}
		return true

	// Leaves that provably carry no column reference.
	case *parser.IntegerConst, *parser.StringConst, *parser.NumericConst,
		*parser.NullConst, *parser.BooleanConst, *parser.TypedStringLit,
		*parser.IntervalLit, *parser.ParamRef, *parser.DefaultMarker:
		return true

	case *parser.BinaryOp:
		return collectExprColumnNames(x.Left, dst) && collectExprColumnNames(x.Right, dst)
	case *parser.UnaryOp:
		return collectExprColumnNames(x.Operand, dst)
	case *parser.IsNullExpr:
		return collectExprColumnNames(x.Operand, dst)
	case *parser.IsBoolExpr:
		return collectExprColumnNames(x.Operand, dst)
	case *parser.CastExpr:
		return collectExprColumnNames(x.Operand, dst)
	case *parser.CollateExpr:
		return collectExprColumnNames(x.Operand, dst)
	case *parser.IsDistinctFromExpr:
		return collectExprColumnNames(x.Left, dst) && collectExprColumnNames(x.Right, dst)
	case *parser.CaseExpr:
		if !collectExprColumnNames(x.Operand, dst) || !collectExprColumnNames(x.Else, dst) {
			return false
		}
		for _, w := range x.Whens {
			if !collectExprColumnNames(w.When, dst) || !collectExprColumnNames(w.Then, dst) {
				return false
			}
		}
		return true
	case *parser.FuncCall:
		// M0146-0225: a window function also reads its window's PARTITION BY
		// and ORDER BY expressions. `count(*)` reads no column.
		if !collectWindowDefColumnNames(x.Over, dst) {
			return false
		}
		for _, a := range x.Args {
			if !collectExprColumnNames(a, dst) {
				return false
			}
		}
		if !collectExprColumnNames(x.Filter, dst) {
			return false
		}
		for _, group := range [][]parser.SortBy{x.OrderBy, x.WithinGroup} {
			for _, sb := range group {
				if !collectExprColumnNames(sb.Expr, dst) {
					return false
				}
			}
		}
		return true
	case *parser.InExpr:
		if !collectExprColumnNames(x.Operand, dst) {
			return false
		}
		for _, v := range x.List {
			if !collectExprColumnNames(v, dst) {
				return false
			}
		}
		if x.Subquery != nil {
			// A correlated subquery reads OUTER columns by name, so its own
			// walk keeps those in this set too.
			return collectSublinkBodyNames(x.Subquery, dst)
		}
		return true
	case *parser.ExtractExpr:
		// `extract(field from src)` reads only `src`; the field is a literal
		// keyword, not a column. Declining it cost more than it looks: the
		// default arm below returns false for the WHOLE statement, so a single
		// extract anywhere made `neededColsKnown` false and disabled both
		// index-only scans and any needed-column narrowing for that query.
		// TPC-H Q7, Q8 and Q9 all use `extract(year from ...)` — Q9's sits
		// inside the derived table that owns its six-way join tree, which is
		// exactly the plan take2 P4-01 is justified by.
		return collectExprColumnNames(x.Source, dst)
	case *parser.ExistsExpr:
		return collectSublinkBodyNames(existsBodyForColumns(x.Subquery), dst)
	case *parser.SubqueryExpr:
		return collectSublinkBodyNames(scalarBodyForColumns(x.Inner), dst)
	default:
		// `StarExpr`, `IndirectionStar`, `RowExpr`, the array forms, and any
		// node added after this file was written. Declining is the only answer
		// that cannot silently drop a column. (`ExtractExpr` was in this list
		// and is now handled above — it was declining TPC-H Q7/Q8/Q9.)
		return false
	}
}

// collectWindowDefColumnNames adds the columns a window definition reads
// (M0146-0225). PG's build_base_rel_tlists sees a window's PARTITION BY and
// ORDER BY as targetlist entries, so check_index_only counts them like any
// other read. Frame offsets cannot name a column (transformFrameOffset's
// checkExprIsVarFree) but are walked anyway: over-stating is the safe
// direction. A reference to a named window (RefName) adds nothing here; the
// statement's WINDOW clause is walked by collectNamedWindowColumnNames.
func collectWindowDefColumnNames(w *parser.WindowDef, dst map[string]bool) bool {
	if w == nil {
		return true
	}
	for _, e := range w.PartitionBy {
		if !collectExprColumnNames(e, dst) {
			return false
		}
	}
	for _, sb := range w.OrderBy {
		if !collectExprColumnNames(sb.Expr, dst) {
			return false
		}
	}
	if w.Frame != nil {
		if !collectExprColumnNames(w.Frame.StartOffset, dst) ||
			!collectExprColumnNames(w.Frame.EndOffset, dst) {
			return false
		}
	}
	return true
}

// collectNamedWindowColumnNames adds the columns of every `WINDOW name AS
// (...)` entry of one SELECT. Window names are scoped to their SELECT, so a
// function's RefName always resolves to an entry walked here.
func collectNamedWindowColumnNames(defs []parser.NamedWindowDef, dst map[string]bool) bool {
	for _, d := range defs {
		if !collectWindowDefColumnNames(d.Def, dst) {
			return false
		}
	}
	return true
}

// collectGroupingSetColumnNames adds every column the grouping sets name.
func collectGroupingSetColumnNames(gs *parser.GroupingSetsSpec, dst map[string]bool) bool {
	if gs == nil {
		return true
	}
	for _, set := range gs.Sets {
		for _, e := range set {
			if !collectExprColumnNames(e, dst) {
				return false
			}
		}
	}
	return true
}

// existsBodyForColumns is simplify_EXISTS_query's target-list discard
// (subselect.c) as the column collector sees it: an EXISTS reads no column
// through its SELECT list, so `EXISTS (SELECT * FROM wr1 WHERE ...)` — TPC-DS
// Q94's anti-join probe — must not void the statement's needed set with its
// star. Only a list of stars and constants is dropped; any other target is
// still walked, which can only over-state (M0146-0005bs).
func existsBodyForColumns(sub *parser.SelectStmt) *parser.SelectStmt {
	if sub == nil || len(sub.Targets) == 0 {
		return sub
	}
	for _, t := range sub.Targets {
		switch t.Expr.(type) {
		case *parser.StarExpr, *parser.IntegerConst, *parser.StringConst,
			*parser.NumericConst, *parser.BooleanConst, *parser.NullConst:
		default:
			return sub
		}
	}
	cp := *sub
	cp.Targets = nil
	return &cp
}

// neededBareStarOnlyKey marks a needed-column set published while
// neededColsKnown is false: the statement's set is untrustworthy only because
// of its `*` and `t.*` targets, and the map holds every OTHER column name it reads
// (system columns included). A consumer that can stand in for the star with
// a relation's own full column list — a partition child rel's bare scan
// (childNeededColumns, M0148-0001c3a10 slice 7) — may use it; every other
// consumer gates on neededColsKnown and never reads the map.
const neededBareStarOnlyKey = "\x00barestaronly"

// addBareStarOnlyNeededColumns publishes the bare-star-only set: when the
// needed set is unknown, the walk is retried with the statement's `*` and `t.*`
// targets dropped and over every pulled-up body; only
// when all of that walks is the set published, under neededBareStarOnlyKey.
func addBareStarOnlyNeededColumns(ctx *resolveContext, s *parser.SelectStmt) {
	if ctx == nil || ctx.neededColsKnown || s == nil {
		return
	}
	// `t.*` has no other columns than `*`; one of an outer query reads none here.
	stripped := withoutStarTargets(s, true)
	if stripped == s {
		return
	}
	m, ok := neededColumnNames(stripped)
	if !ok {
		return
	}
	for _, r := range ctx.pulledDerived {
		if !collectPulledColumnNames(r, m, false) {
			return
		}
	}
	ctx.rtScope.addMarkerNames(m)
	m[neededBareStarOnlyKey] = true
	ctx.neededCols = m
}

// scalarBodyForColumns drops a scalar sublink's unqualified `*` targets before
// the walk (M0146-0122). transformExpr expands such a star over the sublink's
// OWN FROM list (ExpandColumnRefStar: the current level's namespace only), so
// every Var it makes has varlevelsup 0 and none is an outer relation's column.
// The sublink is planned by its own planSelect, which computes its own needed
// set, and an EXPR sublink is never pulled up into the outer join tree
// (pull_up_sublinks converts only ANY / EXISTS). TPC-DS Q23's
// `HAVING sum(...) > 0.95 * (SELECT * FROM max_store_sales)` had voided the
// whole set, so best_ss_customer's `customer` got no index-only path. A
// qualified star (`t.*`) may name an outer relation and is still walked —
// which declines.
func scalarBodyForColumns(sub *parser.SelectStmt) *parser.SelectStmt {
	return withoutStarTargets(sub, false)
}

// withoutStarTargets is sub without its `*` targets, and without `t.*` if qualified.
func withoutStarTargets(sub *parser.SelectStmt, qualified bool) *parser.SelectStmt {
	if sub == nil || len(sub.Targets) == 0 {
		return sub
	}
	keep := make([]parser.ResTarget, 0, len(sub.Targets))
	for _, t := range sub.Targets {
		if st, ok := t.Expr.(*parser.StarExpr); ok && (qualified || st.Schema == "" && st.Table == "") {
			continue
		}
		keep = append(keep, t)
	}
	if len(keep) == len(sub.Targets) {
		return sub
	}
	cp := *sub
	cp.Targets = keep
	return &cp
}
