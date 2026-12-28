package analyzer

import (
	"fmt"
	"reflect"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// lateralBar is p_lateral_ok of a ParseNamespaceItem with the reason: a LATERAL
// item sees the relation, and a reference to it is an error.
type lateralBar int

const (
	lateralOK       lateralBar = iota
	lateralJoinType            // left of a RIGHT or FULL join
	lateralTarget              // the target of UPDATE or DELETE
)

type hiddenRel struct {
	scopeRel
	ifLateral bool // LATERAL would make it visible
	at        int  // how many of the relations of the scope come before it
}

func (r scopeRel) refname() string {
	if r.alias != "" {
		return r.alias
	}
	return r.table.Name
}

// isEntryFor is the match of searchRangeTableForRel: by the relation or by the
// alias.
func (r scopeRel) isEntryFor(schema, table string) bool {
	if schema != "" && !r.table.InSchema(schema) {
		return false
	}
	return table == r.table.Name || schema == "" && table == r.refname()
}

// lateralRefError is check_lateral_ref_ok (parse_relation.c).
func (r scopeRel) lateralRefError(pos int) error {
	if r.lateral == lateralOK {
		return nil
	}
	err := analyzeError(pos, "42P10", fmt.Sprintf("invalid reference to FROM-clause entry for table %q", r.refname()))
	if r.lateral == lateralTarget {
		err.Hint = fmt.Sprintf("There is an entry for table %q, but it cannot be referenced from this part of the query.", r.refname())
	} else {
		err.Detail = "The combining JOIN type must be INNER or LEFT for a LATERAL reference."
	}
	return err
}

// hideRels are rels where they cannot be referenced. inSubquery says that this
// is in a subquery beside them, which LATERAL would change.
func hideRels(rels []scopeRel, inSubquery bool) []hiddenRel {
	out := make([]hiddenRel, len(rels))
	for i, r := range rels {
		out[i] = hiddenRel{scopeRel: r, ifLateral: inSubquery && r.lateral == lateralOK}
	}
	return out
}

// hideAt adds rels to the hidden ones, behind the first n relations of s.
func (s *scope) hideAt(n int, rels []hiddenRel) {
	for _, r := range rels {
		r.at = n
		s.hidden = append(s.hidden, r)
	}
}

// barred are copies of rels as a LATERAL item right of them sees them.
func barred(rels []scopeRel, bar lateralBar) []scopeRel {
	out := append([]scopeRel(nil), rels...)
	for i := range out {
		if out[i].lateral == lateralOK {
			out[i].lateral = bar
		}
	}
	return out
}

// withoutSiblings is s as an expression sees it that is not LATERAL.
func (s *scope) withoutSiblings(inSubquery bool) *scope {
	if s == nil || !s.siblings {
		return s
	}
	c := *s
	c.parent = s.parent.withoutSiblings(inSubquery)
	c.siblings, c.rels = false, nil
	c.hidden = append(hideRels(s.rels, inSubquery), s.hidden...)
	return &c
}

// joinSiblings makes one level of the relations beside an item of a parenthesized
// join, and beside that join: a column that two of them have is ambiguous.
func (s *scope) joinSiblings() {
	for s.parent != nil && s.parent.siblings {
		p := s.parent
		s.rels = append(p.rels[:len(p.rels):len(p.rels)], s.rels...)
		s.hidden = append(s.hidden, p.hidden...)
		s.parent = p.parent
	}
}

// InlineExpandArray replaces information_schema._pg_expandarray by its body, as
// inline_set_returning_function does: unnest($1) WITH ORDINALITY with the names x and n.
func InlineExpandArray(rv parser.RangeVar) parser.RangeVar {
	tf := rv.TableFunc
	if tf == nil || rv.Schema != "information_schema" || tf.Name != "_pg_expandarray" || len(tf.Args) != 1 || tf.WithOrdinality || len(tf.ColDefs) > 0 || len(rv.Columns) > 2 {
		return rv
	}
	cp := *tf
	cp.Name, cp.WithOrdinality = "unnest", true
	if rv.Schema, rv.TableFunc = "pg_catalog", &cp; rv.Alias == "" {
		rv.Alias = tf.Name
	}
	rv.Columns = append(append([]string(nil), rv.Columns...), []string{"x", "n"}[len(rv.Columns):]...)
	return rv
}

// LateralCatalog tells RangeFunction which relations the arguments of the function can
// name: they decide what a polymorphic function returns.
type LateralCatalog struct {
	catalog.Catalog
	Tables  []*catalog.Table
	Aliases []string
}

func (c *LateralCatalog) Unwrap() catalog.Catalog { return c.Catalog }

func besideFunction(cat catalog.Catalog, rels []scopeRel) catalog.Catalog {
	out := &LateralCatalog{Catalog: cat}
	for _, r := range rels {
		out.Tables, out.Aliases = append(out.Tables, r.table), append(out.Aliases, r.alias)
	}
	return out
}

// fromItemRels are the relations of an item in FROM of the query level ctx.
// left are the relations left of it, which it reads if it is LATERAL, except that
// bar keeps it from those from first on: they are of the same join.
func fromItemRels(rv parser.RangeVar, ctx *scope, left []scopeRel, first int, bar lateralBar) ([]scopeRel, error) {
	beside := &scope{parent: ctx, cat: ctx.cat, rels: append(left[:first:first], barred(left[first:], bar)...)}
	_, grouped := rv.GroupedJoin()
	var tbl *catalog.Table
	var err error
	switch {
	case grouped || rv.InParentheses():
		// The join is part of this query level. An alias hides its tables.
		beside.siblings, beside.checkOn = true, ctx.checkOn
		rels, err := buildSelectScopeIn(rv.Subquery, beside)
		ctx.hideAt(len(left), beside.hidden)
		if grouped || err != nil {
			return rels, err
		}
		ctx.hideAt(len(left), hideRels(rels, false))
		cols := expandInnerStarColumns(&parser.StarExpr{}, &scope{cat: ctx.cat, rels: rels})
		if len(rv.Columns) > len(cols) {
			return nil, analyzeError(0, "42601", fmt.Sprintf("join expression %q has %d columns available but %d columns specified", rv.Alias, len(cols), len(rv.Columns)))
		}
		for i, name := range rv.Columns {
			cols[i].Name = name
		}
		return []scopeRel{{table: &catalog.Table{Name: rv.Alias, Columns: cols}, alias: rv.Alias, joinAlias: true}}, nil
	case rv.Subquery != nil:
		if !rv.MayBeLateral() {
			beside = &scope{parent: ctx.withoutSiblings(true), cat: ctx.cat, hidden: hideRels(beside.rels, true)}
		} else {
			beside.joinSiblings()
		}
		tbl, err = synthesizeSubqueryTable(ctx.cat, rv, beside)
	default:
		rv = InlineExpandArray(rv)
		beside.joinSiblings()
		if err := checkFunctionItem(rv.TableFunc, beside); err != nil {
			return nil, err
		}
		if rv.TableFunc != nil && len(beside.rels) > 0 {
			c := *ctx
			c.cat = besideFunction(ctx.cat, beside.rels)
			ctx = &c
		}
		if err := checkColumnDefinitions(ctx.cat, rv); err != nil {
			return nil, err
		}
		tbl, err = resolveTable(ctx, rv)
	}
	if err != nil {
		return nil, err
	}
	rels := []scopeRel{{table: applyRangeVarColumnAliases(rv, tbl), alias: rv.Alias, function: rv.TableFunc != nil, qualifiedOnly: rv.OfTarget,
		scalar: IsScalarFunction(ctx.cat, rv, tbl)}}
	return rels, checkSample(rv.TableSample, beside, rels)
}

// IsScalarFunction reports a function in FROM, with the columns of tbl, that
// returns no row: its name means its one column (makeWholeRowVar with
// allowScalar). Several functions, or one with an ordinality, make a record.
func IsScalarFunction(cat catalog.Catalog, rv parser.RangeVar, tbl *catalog.Table) bool {
	tf := rv.TableFunc
	if tf == nil || tf.WithOrdinality || len(tf.RowsFuncs) > 1 || len(tf.ColDefs) > 0 || tbl == nil || len(tbl.Columns) != 1 {
		return false
	}
	if len(tf.RowsFuncs) == 1 {
		f := tf.RowsFuncs[0]
		if len(f.ColDefs) > 0 {
			return false
		}
		tf = &parser.TableFuncRef{Name: f.Name, Args: f.Args, ArgNames: f.ArgNames, Variadic: f.Variadic}
	}
	return functionResultClass(cat, rv.Schema, tf) == resultScalar
}

// checkFunctionItem checks the arguments of a function in FROM, which is always
// LATERAL. Without the check, generate_series(0, a.f1) on the right side of a
// RIGHT JOIN ran the series up to 2^31.
func checkFunctionItem(tf *parser.TableFuncRef, beside *scope) error {
	if tf == nil {
		return nil
	}
	lists := [][]parser.Expr{tf.Args}
	for _, rf := range tf.RowsFuncs {
		lists = append(lists, rf.Args)
	}
	return checkRelationRefs(lists, beside)
}

// checkSample checks the names in a TABLESAMPLE clause of rels. It reads columns of
// outer queries only, but rels are in the range table already (transformRangeTableSample).
func checkSample(ts *parser.RangeTableSample, beside *scope, rels []scopeRel) error {
	if ts == nil {
		return nil
	}
	ctx := &scope{parent: beside.parent, cat: beside.cat, hidden: append(hideRels(beside.rels, true), beside.hidden...)}
	ctx.hideAt(0, hideRels(rels, false))
	for _, e := range append(ts.Args[:len(ts.Args):len(ts.Args)], ts.Repeatable) {
		if e == nil {
			continue
		}
		if _, err := analyzeExpr(e, ctx); nameError(err) != nil {
			return err
		}
	}
	return nil
}

// nameError is err if it is about a name. The other checks are left to the
// planner where the types here are not exact enough for them.
func nameError(err error) error {
	if ae, ok := err.(*AnalyzeError); ok {
		switch ae.Code {
		case "42P01", "42P10", "42P20", "42702", "42703":
			return err
		}
	}
	return nil
}

// checkRelationRefs reports a name in lists that cannot be read in ctx.
func checkRelationRefs(lists [][]parser.Expr, ctx *scope) error {
	var found error
	for _, l := range lists {
		for _, e := range l {
			visitColumnRefsOutsideSubqueries(reflect.ValueOf(e), func(cr *parser.ColumnRef) {
				if found != nil {
					return
				}
				_, err := analyzeExpr(cr, ctx)
				found = nameError(err)
			}, 0)
		}
	}
	return found
}

// addFromList adds the items in FROM of UPDATE or USING of DELETE to s, whose
// only relation is the target.
func (s *scope) addFromList(items []parser.RangeVar) error {
	from := &scope{parent: &scope{parent: s.parent, cat: s.cat, ctes: s.ctes}, cat: s.cat, checkOn: true}
	target := barred(s.rels, lateralTarget)
	for _, rv := range items {
		rels, err := fromItemRels(rv, from, append(target[:len(target):len(target)], s.rels[1:]...), 0, lateralOK)
		if err != nil {
			return err
		}
		if err := checkNameSpace(s.rels, rels); err != nil {
			return err
		}
		s.rels = append(s.rels, rels...)
	}
	s.hidden = append(s.hidden, from.hidden...)
	return nil
}
