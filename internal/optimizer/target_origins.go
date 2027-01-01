package optimizer

import (
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// Target-list origins (PG's markTargetListOrigins, parse_target.c): a
// SELECT output column that is a plain reference to a relation column
// carries that relation's OID and attnum (resorigtbl / resorigcol), so a
// client can tell where a result column comes from (libpq PQftable /
// PQftablecol). The rule is applied to the parsed statement, as PG applies
// it during parse analysis:
//   - a table, view, materialized view or foreign table in FROM is the
//     origin itself (a view is still a relation there; the rewriter has not
//     expanded it yet);
//   - a subquery or CTE reference takes the origin its own target list
//     gives that column (markTargetListOrigin's RTE_SUBQUERY / RTE_CTE arms);
//   - anything else — an expression, a function, a VALUES list, a set
//     operation's output — has none.
// M0149-0001h1a40.

// colOrigin is one visible column of a FROM item.
type colOrigin struct {
	name string
	tbl  uint32
	col  int16
	// domArray is the column's type when it is a domain's array type (a
	// `d[]` column), which RowDescription sends as itself: printtup
	// replaces only a domain by its base, and a domain's array type is an
	// array type. 0 otherwise. M0149-0001h1a41.
	domArray uint32
	// rowType is the relation's rowtype when the target is a whole-row
	// reference to a FROM-clause relation (`SELECT t FROM t`), which PG
	// types as that rowtype rather than record. 0 otherwise.
	rowType uint32
	// wholeRowOf is the relation a whole-row reference reads: the origin is
	// (relation, 0). 0 otherwise.
	wholeRowOf uint32
}

// fromItemScope is the column list one FROM item exposes under its alias.
type fromItemScope struct {
	alias string
	cols  []colOrigin
	// rowType is the relation's rowtype when the item is a table or view
	// (a whole-row reference to it has that type); 0 for a subquery, CTE
	// or function, whose whole-row reference is record.
	rowType uint32
	// relOID is the relation itself when the item is a table or view.
	relOID uint32
	// known is false when the item's columns could not be enumerated
	// (a table function, an unknown relation); a star over it, or a
	// reference resolving ambiguously into it, gives up.
	known bool
}

// targetOrigins returns the origin of each output column of s, or nil when
// they cannot be determined faithfully (the caller then sends none).
func targetOrigins(s *parser.SelectStmt, cat catalog.Catalog, ctes map[string][]colOrigin) []colOrigin {
	if s == nil || s.SetOp != nil || s.SetOpOperand != nil {
		return nil
	}
	ctes = withCTEOrigins(s.With, cat, ctes)
	// items are the single FROM items, for qualified references; joined
	// is each top-level FROM entry's column list after its joins (USING /
	// NATURAL merged), which `*` and unqualified references read.
	var items []fromItemScope
	var joined []fromItemScope
	for _, fe := range s.FromExprs {
		cur := fromItemOrigins(fe.Base, cat, ctes)
		items = append(items, cur)
		for _, j := range fe.Joins {
			right := fromItemOrigins(j.Right, cat, ctes)
			items = append(items, right)
			cur = joinOrigins(cur, right, j)
		}
		joined = append(joined, cur)
	}
	if len(s.FromExprs) == 0 {
		for _, rv := range s.From {
			it := fromItemOrigins(rv, cat, ctes)
			items = append(items, it)
			joined = append(joined, it)
		}
	}
	return targetListOrigins(s.Targets, items, joined)
}

// targetListOrigins applies markTargetListOrigins to one target list:
// items are the single FROM items, for qualified references; joined is each
// top-level FROM entry's column list after its joins, which `*` and
// unqualified references read. nil when a star cannot be expanded.
func targetListOrigins(targets []parser.ResTarget, items, joined []fromItemScope) []colOrigin {
	var out []colOrigin
	for _, t := range targets {
		name := t.Alias
		switch x := t.Expr.(type) {
		case *parser.StarExpr:
			if x.Table == "" {
				for _, sc := range joined {
					if !sc.known {
						return nil
					}
					out = append(out, sc.cols...)
				}
				continue
			}
			sc, ok := scopeByAlias(items, x.Table)
			if !ok || !sc.known {
				return nil
			}
			out = append(out, sc.cols...)
			continue
		case *parser.IndirectionStar:
			return nil
		case *parser.ColumnRef:
			var o colOrigin
			if x.Table != "" {
				o = columnRefOrigin(x, items)
			} else {
				o = columnRefOrigin(x, joined)
				// A bare name that is no visible column but a FROM item's
				// alias is a whole-row reference (transformColumnRef's
				// fallback after colNameToVar).
				if o.tbl == 0 && !columnNameVisible(x.Column, joined) {
					if sc, ok := scopeByAlias(items, x.Column); ok {
						o.rowType = sc.rowType
						// A whole-row Var of a relation: resorigtbl is the
						// relation, resorigcol InvalidAttrNumber (0).
						o.wholeRowOf = sc.relOID
					}
				}
			}
			if name == "" {
				name = x.Column
			}
			o.name = name
			out = append(out, o)
			continue
		}
		out = append(out, colOrigin{name: name})
	}
	return out
}

// withCTEOrigins adds the WITH clause's CTEs (SELECT bodies) to ctes.
func withCTEOrigins(w *parser.WithClause, cat catalog.Catalog, ctes map[string][]colOrigin) map[string][]colOrigin {
	if w == nil || len(w.CTEs) == 0 {
		return ctes
	}
	next := make(map[string][]colOrigin, len(ctes)+len(w.CTEs))
	for k, v := range ctes {
		next[k] = v
	}
	items, err := w.Items()
	if err != nil {
		return ctes
	}
	for _, c := range items {
		var cols []colOrigin
		switch {
		case c.Query != nil && !c.Recursive:
			cols = targetOrigins(c.Query, cat, next)
		case c.DMLBody != nil:
			cols = returningOrigins(c.DMLBody, cat, next)
		}
		cols = renameOrigins(cols, c.Columns)
		next[c.Name] = cols
	}
	return next
}

// fromItemOrigins enumerates one FROM item's columns with their origins.
func fromItemOrigins(rv parser.RangeVar, cat catalog.Catalog, ctes map[string][]colOrigin) fromItemScope {
	alias := rv.Alias
	switch {
	case rv.Subquery != nil:
		cols := targetOrigins(rv.Subquery, cat, ctes)
		if cols == nil {
			return fromItemScope{alias: alias}
		}
		return fromItemScope{alias: alias, cols: renameOrigins(cols, rv.Columns), known: true}
	case rv.TableFunc != nil:
		return fromItemScope{alias: alias}
	}
	if alias == "" {
		alias = rv.Name
	}
	if rv.Schema == "" {
		if cols, ok := ctes[rv.Name]; ok {
			if cols == nil {
				return fromItemScope{alias: alias}
			}
			return fromItemScope{alias: alias, cols: renameOrigins(cols, rv.Columns), known: true}
		}
	}
	if cat == nil {
		return fromItemScope{alias: alias}
	}
	tbl, ok := cat.LookupTable(parser.ObjectName{Schema: rv.Schema, Name: rv.Name})
	if !ok || tbl == nil {
		return fromItemScope{alias: alias}
	}
	var cols []colOrigin
	for _, c := range tbl.Columns {
		if c.Dropped {
			continue
		}
		o := colOrigin{name: c.Name, tbl: tbl.OID, col: int16(c.Ordinal + 1)}
		if typ, elem := columnDomainTypeOID(cat, tbl, c); elem != 0 {
			o.domArray = typ
		}
		cols = append(cols, o)
	}
	return fromItemScope{alias: alias, cols: renameOrigins(cols, rv.Columns), known: true, rowType: tbl.RowTypeOID, relOID: tbl.OID}
}

// columnNameVisible reports whether any visible column of scopes is named
// name (or a scope's columns are unknown, so one may be).
func columnNameVisible(name string, scopes []fromItemScope) bool {
	for _, sc := range scopes {
		if !sc.known {
			return true
		}
		for _, c := range sc.cols {
			if c.name == name {
				return true
			}
		}
	}
	return false
}

// renameOrigins applies a column-alias list: the names change, the origins
// do not.
func renameOrigins(cols []colOrigin, names []string) []colOrigin {
	if len(names) == 0 || cols == nil {
		return cols
	}
	out := append([]colOrigin(nil), cols...)
	for i, n := range names {
		if i < len(out) {
			out[i].name = n
		}
	}
	return out
}

func scopeByAlias(scopes []fromItemScope, alias string) (fromItemScope, bool) {
	for _, sc := range scopes {
		if sc.alias == alias {
			return sc, true
		}
	}
	return fromItemScope{}, false
}

// columnRefOrigin resolves a column reference in the FROM scopes; a
// reference that does not resolve to exactly one column (an outer
// reference, an ambiguous name, an item whose columns are unknown) has no
// origin.
func columnRefOrigin(x *parser.ColumnRef, scopes []fromItemScope) colOrigin {
	var found *colOrigin
	n := 0
	for i := range scopes {
		sc := &scopes[i]
		if x.Table != "" && sc.alias != x.Table {
			continue
		}
		if !sc.known {
			if x.Table != "" {
				return colOrigin{}
			}
			continue
		}
		for j := range sc.cols {
			if sc.cols[j].name == x.Column {
				found = &sc.cols[j]
				n++
			}
		}
	}
	if n != 1 {
		return colOrigin{}
	}
	return *found
}

// returningOrigins applies markTargetListOrigins to the RETURNING list of
// an INSERT / UPDATE / DELETE / MERGE (transformReturningList). The target
// relation is visible under its alias, and under the RETURNING names of its
// old and new rows (OLD / NEW unless RETURNING WITH renames them) for
// qualified references; UPDATE's FROM and DELETE's USING items are visible
// after it, MERGE's source before it (the order RETURNING * expands).
// nil when the statement has no RETURNING list.
func returningOrigins(stmt parser.Stmt, cat catalog.Catalog, ctes map[string][]colOrigin) []colOrigin {
	var (
		with    *parser.WithClause
		target  parser.RangeVar
		extra   []parser.RangeVar
		before  bool
		targets []parser.ResTarget
		opts    []parser.ReturningOption
	)
	switch x := stmt.(type) {
	case *parser.InsertStmt:
		with, target, targets, opts = x.With, x.Target, x.Returning, x.ReturningOptions
	case *parser.UpdateStmt:
		with, target, extra, targets, opts = x.With, x.Target, x.From, x.Returning, x.ReturningOptions
	case *parser.DeleteStmt:
		with, target, extra, targets, opts = x.With, x.Target, x.Using, x.Returning, x.ReturningOptions
	case *parser.MergeStmt:
		with, target, extra, targets, opts = x.With, x.Target, []parser.RangeVar{x.Source}, x.Returning, x.ReturningOptions
		before = true
	default:
		return nil
	}
	if len(targets) == 0 {
		return nil
	}
	ctes = withCTEOrigins(with, cat, ctes)
	// The target is a relation, never a CTE reference.
	tgt := fromItemOrigins(target, cat, nil)
	var others []fromItemScope
	for _, rv := range extra {
		others = append(others, fromItemOrigins(rv, cat, ctes))
	}
	joined := append([]fromItemScope{tgt}, others...)
	if before {
		joined = append(others, tgt)
	}
	items := append([]fromItemScope(nil), joined...)
	oldName, newName := "old", "new"
	for _, o := range opts {
		if o.New {
			newName = o.Name
		} else {
			oldName = o.Name
		}
	}
	for _, n := range []string{oldName, newName} {
		alias := tgt
		alias.alias = n
		items = append(items, alias)
	}
	return targetListOrigins(targets, items, joined)
}

// stampTargetOrigins records the origins of a top-level SELECT's output
// columns — or of a data-modifying statement's RETURNING list — on the plan
// root's schema, when they line up one for one with its user-visible
// columns.
func stampTargetOrigins(stmt parser.Stmt, node Node, cat catalog.Catalog) {
	if node == nil {
		return
	}
	var origins []colOrigin
	if s, ok := stmt.(*parser.SelectStmt); ok {
		origins = targetOrigins(s, cat, nil)
	} else {
		origins = returningOrigins(stmt, cat, nil)
	}
	if origins == nil {
		return
	}
	schema := node.Output()
	visible := 0
	for _, sc := range schema {
		if !sc.Resjunk {
			visible++
		}
	}
	if visible != len(origins) {
		return
	}
	k := 0
	for i := range schema {
		if schema[i].Resjunk {
			continue
		}
		schema[i].OrigTable, schema[i].OrigCol = origins[k].tbl, origins[k].col
		if origins[k].wholeRowOf != 0 {
			schema[i].OrigTable, schema[i].OrigCol = origins[k].wholeRowOf, 0
		}
		// The output keeps the base array type for the executor; the wire
		// reports the domain's array type only while the column is still
		// that array (a USING-merged column may have been coerced).
		if origins[k].domArray != 0 && schema[i].Type.IsArray {
			schema[i].WireTypeOID = origins[k].domArray
		}
		if origins[k].rowType != 0 && !schema[i].Type.IsArray {
			schema[i].WireTypeOID = origins[k].rowType
		}
		k++
	}
}

// joinOrigins is the column list of `left JOIN right`: with USING or
// NATURAL, the merged columns first (in USING order, or the left input's
// order for NATURAL), then the rest of each side (expandRTE over a join
// RTE). A merged column's origin is its join alias variable's
// (buildMergedJoinVar): the left input's for INNER and LEFT, the right's
// for RIGHT, none for FULL, whose alias is a COALESCE.
func joinOrigins(left, right fromItemScope, j parser.JoinExpr) fromItemScope {
	if !left.known || !right.known {
		return fromItemScope{}
	}
	var merged []string
	switch {
	case len(j.Using) > 0:
		merged = j.Using
	case j.Natural:
		for _, l := range left.cols {
			for _, r := range right.cols {
				if l.name == r.name {
					merged = append(merged, l.name)
					break
				}
			}
		}
	}
	isMerged := func(n string) bool {
		for _, m := range merged {
			if m == n {
				return true
			}
		}
		return false
	}
	find := func(cols []colOrigin, n string) (colOrigin, bool) {
		for _, c := range cols {
			if c.name == n {
				return c, true
			}
		}
		return colOrigin{}, false
	}
	var out []colOrigin
	for _, m := range merged {
		l, lok := find(left.cols, m)
		r, rok := find(right.cols, m)
		if !lok || !rok {
			return fromItemScope{}
		}
		o := colOrigin{name: l.name}
		switch j.Type {
		case parser.JoinRight:
			o.tbl, o.col, o.domArray = r.tbl, r.col, r.domArray
		case parser.JoinFull:
		default:
			o.tbl, o.col, o.domArray = l.tbl, l.col, l.domArray
		}
		out = append(out, o)
	}
	for _, c := range left.cols {
		if !isMerged(c.name) {
			out = append(out, c)
		}
	}
	for _, c := range right.cols {
		if !isMerged(c.name) {
			out = append(out, c)
		}
	}
	return fromItemScope{cols: out, known: true}
}
