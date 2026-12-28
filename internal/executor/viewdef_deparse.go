package executor

import (
	"cmp"
	"slices"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/analyzer"
)

// viewdef_deparse.go — M0148-0001g: pg_get_viewdef as PG's ruleutils.c
// prints it, for the subset of view queries this file understands.
//
// PG stores a view's analysed Query and deparses it on demand
// (pg_get_viewdef_worker -> make_viewdef -> get_query_def with
// PRETTYFLAG_INDENT and WRAP_COLUMN_DEFAULT = 0). goopg keeps the view body's
// source text; this deparser re-parses it and prints the PG form:
// upper-case keywords, PG's pretty-indent layout (appendContextKeyword),
// column references qualified when the query's range table holds more than
// one entry, output names (`AS aggfns`), FROM-item aliases and column-alias
// lists, VALUES constants labelled with their resolved column type, and
// aggregate DISTINCT / ORDER BY / USING / FILTER clauses.
//
// Anything outside the subset (joins, set operations, CTEs, window functions,
// constants whose type depends on coercion this file does not model, …)
// reports ok=false and pg_get_viewdef keeps echoing the stored text.

const (
	prettyIndentStd   = 8 // PRETTYINDENT_STD
	prettyIndentVar   = 4 // PRETTYINDENT_VAR
	prettyIndentLimit = 40
)

// viewDeparser is ruleutils' deparse_context for one query level.
type viewDeparser struct {
	buf         []byte
	indentLevel int
	cat         *catalog.InMemory
	db          uint32
	visible     func(schema, name string) bool
	pretty      bool
	rtes        []*vdRTE
	useprefix   bool
	ok          bool
	// printer prints the expressions it can; the rest has aggregates and the like.
	printer *exprPrinter
}

// vdRTE is one FROM item: its printed refname and output columns.
type vdRTE struct {
	refname string
	relname string // relation RTEs: generate_relation_name's text
	cols    []string
	types   []string // catalog type names, relation RTEs only
	dropped bool     // a column of the relation was dropped
	system  bool     // it has system columns
	// shown is the name to print, if it is not refname: a relation without an
	// alias is called as it is now.
	shown string
	tbl *catalog.Table // relation RTEs only
	// now has the present names of the columns in cols, if they can be others.
	now map[string]string
}

// deparseViewDef returns view's pg_get_viewdef text (with the trailing ';'),
// or ok=false when the stored body falls outside the supported subset.
// pretty is pg_get_viewdef's second argument (psql's \d+ passes true):
// PRETTYFLAG_PAREN elides operator parentheses by precedence (isSimpleNode).
// visible is RelationIsVisible over the session's search_path (schema ""
// is public); a relation it does not reach prints schema-qualified.
func deparseViewDef(ctx *Context, view *catalog.Table, cat *catalog.InMemory, db uint32, visible func(schema, name string) bool, pretty bool) (string, bool) {
	if view == nil || view.ViewDef == "" || cat == nil {
		return "", false
	}
	sel, ok := viewDefSelect(view)
	if !ok {
		return "", false
	}
	var colnames []string
	for _, c := range view.Columns {
		colnames = append(colnames, c.Name)
	}
	d := &viewDeparser{cat: cat, db: db, visible: visible, ok: true, pretty: pretty}
	d.printer = &exprPrinter{ctx: ctx, pretty: pretty, column: d.columnType}
	d.selectQuery(sel, colnames)
	if !d.ok {
		return "", false
	}
	return string(d.buf) + ";", true
}

// viewDefSelect is the view's defining SELECT. ViewDef is the captured SQL
// text until a restart; the catalog reload then stores pg_rewrite.ev_action
// there, which for a canonical rule is the node tree `({QUERY ...})` and not
// SQL. The reload also rebuilds view.View from that tree
// (nodes.RebuildViewQuery), so a node-tree ViewDef deparses from the rebuilt
// AST instead of being parsed. M0149-0001h1a81b.
func viewDefSelect(view *catalog.Table) (*parser.SelectStmt, bool) {
	if viewDefIsNodeTree(view.ViewDef) {
		return view.View, view.View != nil
	}
	stmts, err := parser.Parse(view.ViewDef)
	if err != nil || len(stmts) != 1 {
		return nil, false
	}
	sel, ok := stmts[0].(*parser.SelectStmt)
	return sel, ok
}

// viewDefIsNodeTree reports a ViewDef holding a canonical rule action.
func viewDefIsNodeTree(def string) bool { return strings.HasPrefix(def, "({") }

func (d *viewDeparser) fail() { d.ok = false }

func (d *viewDeparser) appendString(s string) { d.buf = append(d.buf, s...) }

// removeTrailingSpaces is removeStringInfoSpaces.
func (d *viewDeparser) removeTrailingSpaces() {
	for len(d.buf) > 0 && d.buf[len(d.buf)-1] == ' ' {
		d.buf = d.buf[:len(d.buf)-1]
	}
}

// contextKeyword is appendContextKeyword under PRETTYFLAG_INDENT.
func (d *viewDeparser) contextKeyword(s string, indentBefore, indentAfter, indentPlus int) {
	d.indentLevel += indentBefore
	d.removeTrailingSpaces()
	d.buf = append(d.buf, '\n')
	var amount int
	if d.indentLevel < prettyIndentLimit {
		amount = max(d.indentLevel, 0) + indentPlus
	} else {
		amount = prettyIndentLimit + (d.indentLevel-prettyIndentLimit)/(prettyIndentStd/2)
		amount %= prettyIndentLimit
		amount += indentPlus
	}
	d.buf = append(d.buf, strings.Repeat(" ", amount)...)
	d.buf = append(d.buf, s...)
	d.indentLevel += indentAfter
	if d.indentLevel < 0 {
		d.indentLevel = 0
	}
}

// selectQuery is get_query_def -> get_select_query_def for a plain SELECT.
// colnames are the result descriptor's names (the view's columns) or nil.
func (d *viewDeparser) selectQuery(sel *parser.SelectStmt, colnames []string) {
	if sel.With != nil || sel.SetOp != nil || sel.SetOpOperand != nil || len(sel.Locking) > 0 ||
		len(sel.WindowClause) > 0 || len(sel.DistinctOn) > 0 || sel.WithTies {
		d.fail()
		return
	}
	for _, fe := range sel.FromExprs {
		if len(fe.Joins) > 0 {
			d.fail()
			return
		}
	}
	// get_basic_select_query: PRETTY_INDENT adds PRETTYINDENT_STD and a space.
	d.indentLevel += prettyIndentStd
	d.appendString(" ")
	if sel.ValuesRows != nil {
		// get_simple_values_rte: a bare VALUES prints as such only while the
		// result columns keep the VALUES RTE's own names (column1, …);
		// renamed view columns print the SELECT over "*VALUES*" form.
		simple := true
		for i, n := range colnames {
			if n != "column"+strconv.Itoa(i+1) {
				simple = false
			}
		}
		if simple {
			d.valuesDef(sel.ValuesRows)
			return
		}
		if len(sel.ValuesRows) == 0 || len(colnames) != len(sel.ValuesRows[0]) {
			d.fail()
			return
		}
		d.appendString("SELECT")
		var targets []parser.ResTarget
		for i := range colnames {
			targets = append(targets, parser.ResTarget{Expr: &parser.ColumnRef{Column: "column" + strconv.Itoa(i+1)}})
		}
		d.rtes = []*vdRTE{{refname: "*VALUES*"}}
		for i := range colnames {
			d.rtes[0].cols = append(d.rtes[0].cols, "column"+strconv.Itoa(i+1))
		}
		d.targetList(targets, colnames)
		d.contextKeyword(" FROM ", -prettyIndentStd, prettyIndentStd, 2)
		d.appendString("(")
		d.valuesDef(sel.ValuesRows)
		d.appendString(") " + pgQuoteIdent("*VALUES*"))
		return
	}
	d.buildRangeTable(sel.From)
	if !d.ok {
		return
	}
	d.appendString("SELECT")
	if sel.Distinct {
		d.appendString(" DISTINCT")
	}
	targets := d.expandStar(sel.Targets, colnames)
	d.targetList(targets, colnames)
	d.fromClause(sel.From)
	if sel.Where != nil {
		d.contextKeyword(" WHERE ", -prettyIndentStd, prettyIndentStd, 1)
		d.expr(sel.Where)
	}
	if len(sel.GroupBy) > 0 || sel.GroupingSets != nil {
		d.contextKeyword(" GROUP BY ", -prettyIndentStd, prettyIndentStd, 1)
		var plain []parser.Expr
		if gs := sel.GroupingSets; gs == nil {
			plain = sel.GroupBy
		} else {
			if gs.Distinct {
				d.appendString("DISTINCT ")
			}
			for i, g := range gs.Items {
				if i > 0 {
					d.appendString(", ")
				}
				d.groupingSet(g, targets, true)
			}
		}
		for i, g := range plain {
			if i > 0 {
				d.appendString(", ")
			}
			d.sortGroupExpr(g, targets, nil)
		}
	}
	if sel.Having != nil {
		d.contextKeyword(" HAVING ", -prettyIndentStd, prettyIndentStd, 0)
		d.expr(sel.Having)
	}
	if len(sel.OrderBy) > 0 {
		d.contextKeyword(" ORDER BY ", -prettyIndentStd, prettyIndentStd, 1)
		for i, sb := range sel.OrderBy {
			if i > 0 {
				d.appendString(", ")
			}
			d.sortGroupExpr(sb.Expr, targets, targets)
			d.sortOptions(sb)
		}
	}
	if sel.Offset != nil {
		d.contextKeyword(" OFFSET ", -prettyIndentStd, prettyIndentStd, 0)
		d.expr(sel.Offset)
	}
	if sel.Limit != nil {
		d.contextKeyword(" LIMIT ", -prettyIndentStd, prettyIndentStd, 0)
		d.expr(sel.Limit)
	}
}

// buildRangeTable resolves each FROM item's refname and column names, and
// the varprefix rule: columns are qualified when the range table does not
// hold exactly one entry (get_query_def: `list_length(query->rtable) != 1`).
func (d *viewDeparser) buildRangeTable(from []parser.RangeVar) {
	for _, rv := range from {
		r := &vdRTE{}
		switch {
		case rv.Subquery != nil:
			r.refname = rv.Alias
			if r.refname == "" {
				d.fail()
				return
			}
			if len(rv.Columns) > 0 {
				r.cols = append([]string(nil), rv.Columns...)
			} else if rv.Subquery.ValuesRows != nil {
				for i := range rv.Subquery.ValuesRows[0] {
					r.cols = append(r.cols, "column"+strconv.Itoa(i+1))
				}
			} else {
				for _, t := range rv.Subquery.Targets {
					r.cols = append(r.cols, parser.OutputName(t))
				}
			}
		case rv.TableFunc != nil:
			tf := rv.TableFunc
			if fns := definedFunctions(tf); fns != nil {
				r.refname = rv.Alias
				if r.refname == "" {
					r.refname = fns[0].Name
				}
				for _, f := range fns {
					for _, def := range f.ColDefs {
						r.cols = append(r.cols, def.Name)
					}
				}
				if tf.WithOrdinality {
					r.cols = append(r.cols, "ordinality")
				}
				copy(r.cols, rv.Columns)
				r.types = make([]string, len(r.cols))
				break
			}
			// A function returning a scalar names its one column after the
			// alias; a composite result lists its attributes instead. Only
			// generate_series is known scalar here.
			if tf.WithOrdinality || tf.RowsFuncs != nil || len(rv.Columns) > 1 || tf.Name != "generate_series" {
				d.fail()
				return
			}
			r.refname = rv.Alias
			if r.refname == "" {
				r.refname = tf.Name
			}
			col := r.refname
			if len(rv.Columns) == 1 {
				col = rv.Columns[0]
			}
			r.cols = []string{col}
		default:
			if rv.Only || rv.TableSample != nil || len(rv.Columns) > 0 && !catalog.HasOwnColumns(rv.Schema) {
				d.fail()
				return
			}
			tbl, found := d.cat.LookupTable(parser.ObjectName{Schema: rv.Schema, Name: rv.Name}, d.db)
			if !found || d.visible == nil {
				d.fail()
				return
			}
			// generate_relation_name: qualify a relation the search path
			// does not reach (RelationIsVisible).
			schema := tbl.Schema
			if schema == "" {
				schema = "public"
			}
			r.tbl = tbl
			r.system = catalog.HasSystemColumns(tbl)
			r.relname = pgQuoteIdent(tbl.Name)
			if !d.visible(schema, tbl.Name) {
				r.relname = pgQuoteIdent(schema) + "." + r.relname
			}
			r.refname = rv.Alias
			if r.refname == "" {
				r.refname = rv.Name
			}
			if catalog.IsStoredName(rv.Schema) && rv.Alias == rv.Name {
				r.shown = tbl.Name
			}
			for i, c := range tbl.Columns {
				if i < len(rv.Columns) { // see followColumnInViews
					if r.now == nil {
						r.now = map[string]string{}
					}
					r.now[rv.Columns[i]] = c.Name
					c.Name = rv.Columns[i]
				}
				r.cols = append(r.cols, c.Name)
				typ := c.Type.Name
				if c.Type.IsArray {
					typ = ""
				}
				r.types = append(r.types, typ)
				r.dropped = r.dropped || c.Dropped
			}
		}
		d.rtes = append(d.rtes, r)
	}
	d.useprefix = len(d.rtes) != 1
}

// expandStar replaces each `*` over one relation by the columns it stood for
// when the view was made: the first ones, as columns are only added at the end.
func (d *viewDeparser) expandStar(targets []parser.ResTarget, colnames []string) []parser.ResTarget {
	stars := 0
	for _, t := range targets {
		if star, ok := t.Expr.(*parser.StarExpr); ok {
			if stars++; len(d.rtes) != 1 || star.Table != "" && star.Table != d.rtes[0].refname {
				return targets
			}
		}
	}
	if stars == 0 || d.rtes[0].dropped || d.rtes[0].types == nil {
		return targets
	}
	n := len(colnames) - (len(targets) - stars)
	if n < 0 || n%stars != 0 || n/stars > len(d.rtes[0].cols) {
		return targets
	}
	var out []parser.ResTarget
	for _, t := range targets {
		if _, ok := t.Expr.(*parser.StarExpr); !ok {
			out = append(out, t)
			continue
		}
		for _, c := range d.rtes[0].cols[:n/stars] {
			out = append(out, parser.ResTarget{Expr: &parser.ColumnRef{Column: c}})
		}
	}
	return out
}

// targetList is get_target_list with WRAP_COLUMN_DEFAULT (every target after
// the first starts a new line at PRETTYINDENT_VAR).
func (d *viewDeparser) targetList(targets []parser.ResTarget, colnames []string) {
	sep := " "
	for i, t := range targets {
		if _, isStar := t.Expr.(*parser.StarExpr); isStar {
			d.fail()
			return
		}
		d.appendString(sep)
		sep = ", "
		before := d.buf
		d.buf = nil
		attname := ""
		isVar := false
		if c, ok := t.Expr.(*parser.ColumnRef); ok {
			d.columnRef(c)
			attname, isVar = c.Column, true
			if text := string(d.buf); !strings.HasSuffix("."+text, "."+pgQuoteIdent(attname)) {
				attname = "" // renamed since
			}
		} else {
			d.expr(t.Expr)
			// A cast to the column's own type is not in PostgreSQL's tree.
			if x, ok := t.Expr.(*parser.CastExpr); ok {
				if c, ok := x.Operand.(*parser.ColumnRef); ok && strings.HasSuffix("."+string(d.buf), "."+pgQuoteIdent(c.Column)) {
					attname, isVar = c.Column, true
				}
			}
		}
		colname := parser.OutputName(t)
		if i < len(colnames) {
			colname = colnames[i]
		}
		if !isVar || attname != colname {
			d.appendString(" AS " + pgQuoteIdent(colname))
		}
		if !d.ok {
			return
		}
		item := d.buf
		d.buf = before
		if item[0] == '\n' {
			d.removeTrailingSpaces()
		} else if i > 0 {
			// colno > 1 with wrapColumn 0: always wrap.
			d.contextKeyword("", -prettyIndentStd, prettyIndentStd, prettyIndentVar)
		}
		d.buf = append(d.buf, item...)
	}
}

// fromClause is get_from_clause: the first item after " FROM " on a new
// line, every later one on its own line at PRETTYINDENT_VAR.
func (d *viewDeparser) fromClause(from []parser.RangeVar) {
	for i, rv := range from {
		if i == 0 {
			d.contextKeyword(" FROM ", -prettyIndentStd, prettyIndentStd, 2)
			d.fromItem(rv, d.rtes[i])
			continue
		}
		d.appendString(", ")
		d.contextKeyword("", -prettyIndentStd, prettyIndentStd, prettyIndentVar)
		d.fromItem(rv, d.rtes[i])
	}
}

// fromItem is get_from_clause_item + get_rte_alias + get_column_alias_list.
func (d *viewDeparser) fromItem(rv parser.RangeVar, r *vdRTE) {
	switch {
	case rv.Subquery != nil:
		d.appendString("(")
		sub := &viewDeparser{cat: d.cat, db: d.db, visible: d.visible, ok: true, pretty: d.pretty, indentLevel: d.indentLevel}
		sub.selectQuery(rv.Subquery, nil)
		if !sub.ok {
			d.fail()
			return
		}
		d.buf = append(d.buf, sub.buf...)
		d.appendString(")")
		// A subquery always prints its alias; its column aliases print when
		// the user wrote them (set_relation_column_names).
		d.appendString(" " + pgQuoteIdent(r.refname))
		if len(rv.Columns) > 0 {
			d.columnAliasList(r.cols)
		}
	case definedFunctions(rv.TableFunc) != nil:
		d.definedFunctions(rv, r)
	case rv.TableFunc != nil:
		d.appendString(rv.TableFunc.Name + "(")
		for i, a := range rv.TableFunc.Args {
			if i > 0 {
				d.appendString(", ")
			}
			d.argName(rv.TableFunc.ArgNames, i)
			d.funcArg(a)
		}
		d.appendString(")")
		// A function RTE always prints its alias and a full column-alias list.
		d.appendString(" " + pgQuoteIdent(r.refname))
		d.columnAliasList(r.cols)
	default:
		d.appendString(r.relname)
		if rv.Alias != "" && r.shown == "" {
			d.appendString(" " + pgQuoteIdent(rv.Alias))
		}
	}
}

// definedFunctions are the functions of an item in FROM if each has a column
// definition list.
func definedFunctions(tf *parser.TableFuncRef) []parser.RowsFromEntry {
	if tf == nil {
		return nil
	}
	fns := tf.RowsFuncs
	if len(fns) == 0 {
		fns = []parser.RowsFromEntry{{Name: tf.Name, Args: tf.Args}}
	}
	if len(tf.ColDefs) > 0 {
		f := fns[0]
		f.ColDefs = tf.ColDefs
		return []parser.RowsFromEntry{f}
	}
	for _, f := range fns {
		if len(f.ColDefs) == 0 {
			return nil
		}
	}
	return fns
}

// definedFunctions prints them: the list of a single function takes the place
// of its alias list (get_from_clause_item).
func (d *viewDeparser) definedFunctions(rv parser.RangeVar, r *vdRTE) {
	tf, fns := rv.TableFunc, definedFunctions(rv.TableFunc)
	rowsFrom := len(fns) > 1 || tf.WithOrdinality
	if rowsFrom {
		d.appendString("ROWS FROM(")
	}
	for i, f := range fns {
		if i > 0 {
			d.appendString(", ")
		}
		d.appendString(pgQuoteIdent(f.Name) + "(")
		for j, a := range f.Args {
			if j > 0 {
				d.appendString(", ")
			}
			if s, ok := a.(*parser.StringConst); ok && analyzer.IsRecordFunction(f.Name) {
				typ, _, _ := strings.Cut(strings.ToLower(f.Name), "_")
				d.appendString(pgQuoteLiteral(s.Value) + "::" + typ)
				continue
			}
			d.funcArg(a)
		}
		d.appendString(")")
		if rowsFrom {
			d.appendString(" AS ")
			d.columnDefinitions(f.ColDefs)
		}
	}
	if rowsFrom {
		d.appendString(")")
	}
	if tf.WithOrdinality {
		d.appendString(" WITH ORDINALITY")
	}
	d.appendString(" " + pgQuoteIdent(r.refname))
	if rowsFrom {
		d.columnAliasList(r.cols)
	} else {
		d.columnDefinitions(fns[0].ColDefs)
	}
}

// columnDefinitions is get_from_clause_coldeflist.
func (d *viewDeparser) columnDefinitions(defs []parser.ColumnDefinition) {
	ctx := &Context{Catalog: d.cat, CurrentDatabaseOid: d.db}
	d.appendString("(")
	for i, def := range defs {
		c, err := resolveColumnDefinition(d.cat, def)
		if err != nil {
			d.fail()
			return
		}
		if i > 0 {
			d.appendString(", ")
		}
		d.appendString(pgQuoteIdent(def.Name) + " " + columnTypeOf(ctx, c).name(ctx, true))
		if def.Collation != nil {
			d.appendString(" COLLATE ")
			if def.Collation.Schema != "" {
				d.appendString(pgQuoteIdent(def.Collation.Schema) + ".")
			}
			d.appendString(pgQuoteIdent(def.Collation.Name))
		}
	}
	d.appendString(")")
}

func (d *viewDeparser) columnAliasList(cols []string) {
	d.appendString("(")
	for i, c := range cols {
		if i > 0 {
			d.appendString(", ")
		}
		d.appendString(pgQuoteIdent(c))
	}
	d.appendString(")")
}

// vdType is the resolved type of a VALUES column (select_common_type over
// the literals this deparser supports).
type vdType int

const (
	vdUnknown vdType = iota
	vdInt
	vdNumeric
	vdText
)

// valuesDef is get_values_def: rows separated by ", ", columns by ",", each
// constant printed as its column's resolved type labels it.
func (d *viewDeparser) valuesDef(rows [][]parser.Expr) {
	if len(rows) == 0 {
		d.fail()
		return
	}
	ncol := len(rows[0])
	types := make([]vdType, ncol)
	for c := 0; c < ncol; c++ {
		t := vdUnknown
		for _, row := range rows {
			if len(row) != ncol {
				d.fail()
				return
			}
			var lt vdType
			switch e := row[c].(type) {
			case *parser.NullConst:
				continue
			case *parser.IntegerConst:
				if e.Value < -2147483648 || e.Value > 2147483647 {
					d.fail()
					return
				}
				lt = vdInt
			case *parser.NumericConst:
				lt = vdNumeric
			case *parser.StringConst:
				lt = vdText
			default:
				d.fail()
				return
			}
			switch {
			case t == vdUnknown:
				t = lt
			case t == lt:
			case (t == vdInt && lt == vdNumeric) || (t == vdNumeric && lt == vdInt):
				t = vdNumeric
			default:
				d.fail()
				return
			}
		}
		if t == vdUnknown {
			t = vdText // an all-NULL / unknown column resolves to text
		}
		types[c] = t
	}
	d.appendString("VALUES ")
	for r, row := range rows {
		if r > 0 {
			d.appendString(", ")
		}
		d.appendString("(")
		for c, e := range row {
			if c > 0 {
				d.appendString(",")
			}
			d.typedConst(e, types[c])
		}
		d.appendString(")")
	}
}

// typedConst is get_const_expr for a constant coerced to t.
func (d *viewDeparser) typedConst(e parser.Expr, t vdType) {
	switch x := e.(type) {
	case *parser.NullConst:
		d.appendString("NULL::" + vdTypeName(t))
	case *parser.IntegerConst:
		switch t {
		case vdInt:
			if x.Value < 0 {
				d.appendString("'" + strconv.FormatInt(x.Value, 10) + "'::integer")
			} else {
				d.appendString(strconv.FormatInt(x.Value, 10))
			}
		case vdNumeric:
			// A numeric constant without '.'/'e' needs its label.
			d.appendString(strconv.FormatInt(x.Value, 10) + "::numeric")
		default:
			d.fail()
		}
	case *parser.NumericConst:
		if t != vdNumeric || strings.HasPrefix(x.Value, "-") {
			d.fail()
			return
		}
		d.appendString(x.Value)
	case *parser.StringConst:
		if t != vdText || strings.Contains(x.Value, `\`) {
			d.fail()
			return
		}
		d.appendString("'" + strings.ReplaceAll(x.Value, "'", "''") + "'::text")
	default:
		d.fail()
	}
}

func vdTypeName(t vdType) string {
	switch t {
	case vdInt:
		return "integer"
	case vdNumeric:
		return "numeric"
	}
	return "text"
}

// columnType is the type of a column of a relation, and its name as columnRef
// prints it.
func (d *viewDeparser) columnType(c *parser.ColumnRef) (typ uint32, typmod int32, name string, ok bool) {
	mark, before := len(d.buf), d.ok
	owner := d.columnRef(c)
	name = string(d.buf[mark:])
	d.buf = d.buf[:mark]
	if !d.ok || owner == nil || owner.tbl == nil {
		d.ok = before
		return 0, 0, "", false
	}
	was := *c
	was.Column = cmp.Or(owner.now[c.Column], c.Column)
	typ, typmod, _, ok = tableColumn(d.printer.ctx, owner.tbl, &was)
	return typ, typmod, name, ok
}

// columnRef is get_variable: the column, qualified by its RTE's refname when
// the range table holds more than one entry. It returns the entry.
func (d *viewDeparser) columnRef(c *parser.ColumnRef) *vdRTE {
	if c.Schema != "" || c.Column == "" || c.Column == "*" {
		d.fail()
		return nil
	}
	var owner *vdRTE
	if c.Table != "" {
		for _, r := range d.rtes {
			if r.refname == c.Table {
				owner = r
				break
			}
		}
	} else {
		for _, r := range d.rtes {
			for _, col := range r.cols {
				if col == c.Column {
					if owner != nil && owner != r {
						d.fail() // ambiguous; the analyzer would have refused it
						return nil
					}
					owner = r
				}
			}
		}
	}
	if owner == nil && c.Table == "" && isSystemColumn(c.Column) {
		for _, r := range d.rtes {
			if r.system {
				if owner != nil {
					d.fail()
					return nil
				}
				owner = r
			}
		}
	}
	if owner == nil {
		d.fail()
		return nil
	}
	if d.useprefix {
		d.appendString(pgQuoteIdent(cmp.Or(owner.shown, owner.refname)) + ".")
	}
	d.appendString(pgQuoteIdent(cmp.Or(owner.now[c.Column], c.Column)))
	return owner
}

// typedExpr prints e if it has only what exprPrinter knows.
func (d *viewDeparser) typedExpr(e parser.Expr) (*ruleNode, bool) {
	p := d.printer
	if p == nil || p.ctx == nil {
		return nil, false
	}
	n, err := p.analyze(e)
	if err != nil {
		return nil, false
	}
	p.buf, p.indent = d.buf, d.indentLevel
	p.expr(n, false)
	d.buf = p.buf
	return n, true
}

// expr is get_rule_expr for the supported node kinds (non-pretty
// parenthesisation: every operator expression is wrapped).
func (d *viewDeparser) expr(e parser.Expr) {
	if !d.ok {
		return
	}
	if _, ok := d.typedExpr(e); ok {
		return
	}
	switch x := e.(type) {
	case *parser.ColumnRef:
		d.columnRef(x)
	case *parser.IntegerConst:
		if x.Value < 0 || x.Value > 2147483647 {
			d.fail()
			return
		}
		d.appendString(strconv.FormatInt(x.Value, 10))
	case *parser.BinaryOp:
		open, end := "(", ")"
		if d.pretty {
			open, end = "", ""
		}
		switch x.Op {
		case parser.OpAnd, parser.OpOr:
			// BoolExpr: PG flattens an AND/OR chain into one list.
			var args []parser.Expr
			var flatten func(parser.Expr)
			flatten = func(n parser.Expr) {
				if b, ok := n.(*parser.BinaryOp); ok && b.Op == x.Op {
					flatten(b.Left)
					flatten(b.Right)
					return
				}
				args = append(args, n)
			}
			flatten(x)
			d.appendString(open)
			for i, a := range args {
				if i > 0 {
					d.appendString(" " + x.Op.String() + " ")
				}
				d.operand(a, x, i == 0)
			}
			d.appendString(end)
		case parser.OpAdd, parser.OpSub, parser.OpMul, parser.OpDiv, parser.OpMod,
			parser.OpEq, parser.OpLt, parser.OpGt, parser.OpLe, parser.OpGe, parser.OpNe:
			if !vdOperandOK(x.Left) || !vdOperandOK(x.Right) {
				d.fail()
				return
			}
			d.appendString(open)
			d.operand(x.Left, x, true)
			d.appendString(" " + x.Op.String() + " ")
			d.operand(x.Right, x, false)
			d.appendString(end)
		default:
			d.fail()
		}
	case *parser.FuncCall:
		if x.Name.Schema == "pg_catalog" && x.Name.Name == "overlaps" && len(x.Args) == 4 { // get_func_sql_syntax
			for i, before := range []string{"((", ", ", ") OVERLAPS (", ", "} {
				d.appendString(before)
				d.expr(x.Args[i])
			}
			d.appendString("))")
			return
		}
		d.funcCall(x)
	default:
		d.fail()
	}
}

// operand is get_rule_expr_paren for an argument of the operator parent.
func (d *viewDeparser) operand(e parser.Expr, parent *parser.BinaryOp, first bool) {
	op, ok := e.(*parser.BinaryOp)
	if !d.pretty || !ok || vdSimpleOperand(op.Op, parent.Op, first) {
		d.expr(e)
		return
	}
	d.appendString("(")
	d.expr(e)
	d.appendString(")")
}

// vdSimpleOperand is isSimpleNode for an operator below another one.
func vdSimpleOperand(op, parent parser.OpCode, first bool) bool {
	low := func(o parser.OpCode) bool { return o == parser.OpAdd || o == parser.OpSub }
	high := func(o parser.OpCode) bool { return o == parser.OpMul || o == parser.OpDiv || o == parser.OpMod }
	switch {
	case parent == parser.OpAnd || parent == parser.OpOr:
		return op != parser.OpOr || parent == parser.OpOr
	case low(parent):
		return high(op) || low(op) && first
	case high(parent):
		return high(op) && first
	}
	return false
}

// vdOperandOK limits operator operands to forms whose deparse needs no type
// coercion knowledge: columns, non-negative int4 literals, nested
// operators and calls over those.
func vdOperandOK(e parser.Expr) bool {
	switch x := e.(type) {
	case *parser.ColumnRef, *parser.BinaryOp, *parser.FuncCall:
		return true
	case *parser.IntegerConst:
		return x.Value >= 0 && x.Value <= 2147483647
	}
	return false
}

// funcArg prints a function argument: get_rule_expr, with integer literals
// bare (generate_series(1, 3)); other literal kinds need the function's
// argument types to label and are not supported.
func (d *viewDeparser) funcArg(a parser.Expr) {
	d.expr(a)
}

func (d *viewDeparser) argName(names []string, i int) {
	if i < len(names) && names[i] != "" {
		d.appendString(pgQuoteIdent(names[i]) + " => ")
	}
}

// funcCall is get_func_expr / get_agg_expr for a plain or aggregate call.
func (d *viewDeparser) funcCall(f *parser.FuncCall) {
	if f.Operator != nil {
		d.operatorCall(f)
		return
	}
	if f.Over != nil || f.Name.Schema != "" && f.Name.Schema != "pg_catalog" && !catalog.IsStoredName(f.Name.Schema) {
		d.fail()
		return
	}
	if len(f.WithinGroup) > 0 {
		d.orderedSetCall(f)
		return
	}
	for _, v := range f.Variadic {
		if v {
			d.fail()
			return
		}
	}
	if f.Name.Schema != "" { // displayNames shortens it
		d.appendString(pgQuoteIdent(f.Name.Schema) + ".")
	}
	d.appendString(pgQuoteIdent(f.Name.Name) + "(")
	if f.Star {
		d.appendString("*")
	} else {
		if f.Distinct {
			d.appendString("DISTINCT ")
		}
		for i, a := range f.Args {
			if i > 0 {
				d.appendString(", ")
			}
			d.argName(f.ArgNames, i)
			d.funcArg(a)
		}
	}
	if len(f.OrderBy) > 0 {
		d.appendString(" ORDER BY ")
		for i, sb := range f.OrderBy {
			if i > 0 {
				d.appendString(", ")
			}
			d.expr(sb.Expr)
			d.sortOptions(sb)
		}
	}
	d.appendString(")")
	if f.Filter != nil {
		d.appendString(" FILTER (WHERE ")
		d.expr(f.Filter)
		d.appendString(")")
	}
}

// sortsDescending reports whether op is the ">" of a btree operator family.
func (d *viewDeparser) sortsDescending(op parser.OperatorName) bool {
	for _, o := range d.cat.UserOperatorsByName(op.Name, d.db) {
		if op.Schema != "" && d.cat.SchemaNameForOID(o.NamespaceOIDOrDefault()) != op.Schema {
			continue
		}
		for _, m := range d.cat.ListAmOpMembers() {
			if m.OperOID == o.OID && m.Method == 403 /* btree */ && (m.Strategy == 1 || m.Strategy == 5) {
				return m.Strategy == 5
			}
		}
	}
	return false
}

// operatorCall is get_oper_expr for an operator made by CREATE OPERATOR.
func (d *viewDeparser) operatorCall(f *parser.FuncCall) {
	if d.pretty || f.Operator.Quantifier != "" {
		d.fail()
		return
	}
	d.appendString("(")
	for i, a := range f.Args {
		if !vdOperandOK(a) {
			d.fail()
			return
		}
		if i > 0 || len(f.Args) == 1 {
			d.appendString(f.Operator.String() + " ")
		}
		d.expr(a)
		if i < len(f.Args)-1 {
			d.appendString(" ")
		}
	}
	d.appendString(")")
}

// sortOptions is get_rule_orderby's decoration: ASC default prints nothing
// (NULLS FIRST if asked), DESC prints " DESC" (NULLS LAST if asked), and a
// USING operator other than the type's default < / > always states its
// nulls placement.
func (d *viewDeparser) sortOptions(sb parser.SortBy) {
	switch {
	case sb.UsingOp == "" || sb.UsingOp == "<":
		if sb.Desc {
			d.appendString(" DESC")
			if sb.NullsFirst != nil && !*sb.NullsFirst {
				d.appendString(" NULLS LAST")
			}
		} else if sb.NullsFirst != nil && *sb.NullsFirst {
			d.appendString(" NULLS FIRST")
		}
	case sb.UsingOp == ">":
		d.appendString(" DESC")
		if sb.NullsFirst != nil && !*sb.NullsFirst {
			d.appendString(" NULLS LAST")
		}
	default:
		name := parser.OperatorName{Name: sb.UsingOp}
		if schema, bare, ok := strings.Cut(sb.UsingOp, "."); ok {
			name.Schema, name.Name = schema, bare
		}
		d.appendString(" USING " + name.String())
		nullsFirst := d.sortsDescending(name)
		if sb.NullsFirst != nil {
			nullsFirst = *sb.NullsFirst
		}
		if nullsFirst {
			d.appendString(" NULLS FIRST")
		} else {
			d.appendString(" NULLS LAST")
		}
	}
}

// sortGroupExpr is get_rule_sortgroupclause: a positional reference names a
// target entry, printed as its expression, and so does a name that one of named
// has (findTargetlistEntrySQL92).
func (d *viewDeparser) sortGroupExpr(e parser.Expr, targets, named []parser.ResTarget) {
	if c, ok := e.(*parser.ColumnRef); ok && c.Table == "" {
		for _, t := range named {
			if parser.OutputName(t) == c.Column {
				e = t.Expr
				break
			}
		}
	}
	if ic, ok := e.(*parser.IntegerConst); ok {
		if ic.Value < 1 || int(ic.Value) > len(targets) {
			d.fail()
			return
		}
		e = targets[ic.Value-1].Expr
		if _, isConst := e.(*parser.IntegerConst); isConst {
			d.fail() // PG prints a constant sort key specially
			return
		}
	}
	mark := len(d.buf)
	n, typed := d.typedExpr(e)
	if !typed {
		d.expr(e)
	}
	_, column := e.(*parser.ColumnRef)
	_, call := e.(*parser.FuncCall)
	if column || typed && (n.kind == ruleVar || n.kind == ruleConst) {
		return
	}
	// A function would look like the start of ROLLUP and such.
	if d.pretty || typed && (n.kind == ruleFunc || n.kind == ruleSyntax || n.kind == ruleCastFunc) || !typed && call {
		d.buf = append(slices.Insert(d.buf, mark, '('), ')')
	}
}

// groupingSet is get_rule_groupingset.
func (d *viewDeparser) groupingSet(g *parser.GroupingSet, targets []parser.ResTarget, omitParens bool) {
	open, end := "", ")"
	switch g.Kind {
	case parser.GroupingSetRollup:
		open = "ROLLUP("
	case parser.GroupingSetCube:
		open = "CUBE("
	case parser.GroupingSetSets:
		open = "GROUPING SETS ("
	default:
		if open = "("; omitParens && len(g.Exprs) == 1 {
			open, end = "", ""
		}
	}
	d.appendString(open)
	for i, e := range g.Exprs {
		if i > 0 {
			d.appendString(", ")
		}
		d.sortGroupExpr(e, targets, nil)
	}
	for i, item := range g.Items {
		if i > 0 {
			d.appendString(", ")
		}
		d.groupingSet(item, targets, g.Kind != parser.GroupingSetSets)
	}
	d.appendString(end)
}

// orderedSetCall is get_agg_expr for an ordered-set aggregate:
// `name(direct args) WITHIN GROUP (ORDER BY …) [FILTER (WHERE …)]`. The
// direct arguments print as the analyser coerced them: percentile_disc /
// percentile_cont take double precision, so a numeric or integer literal is
// an implicit cast shown with its label (`(0.5)::double precision` —
// get_func_expr prints arguments with showimplicit); a hypothetical-set
// aggregate's direct arguments take their ORDER BY column's type, so an
// unknown literal resolves to it (`'AZZZZ'::name`) and an int4 literal
// against an int4 column stays bare.
func (d *viewDeparser) orderedSetCall(f *parser.FuncCall) {
	if f.Distinct || f.Star || len(f.OrderBy) > 0 {
		d.fail()
		return
	}
	name := strings.ToLower(f.Name.Name)
	d.appendString(pgQuoteIdent(f.Name.Name) + "(")
	switch name {
	case "percentile_disc", "percentile_cont":
		if len(f.Args) != 1 || len(f.WithinGroup) != 1 {
			d.fail()
			return
		}
		switch a := f.Args[0].(type) {
		case *parser.NumericConst:
			if strings.HasPrefix(a.Value, "-") {
				d.fail()
				return
			}
			d.appendString("(" + a.Value + ")::double precision")
		case *parser.IntegerConst:
			if a.Value < 0 {
				d.fail()
				return
			}
			d.appendString("(" + strconv.FormatInt(a.Value, 10) + ")::double precision")
		default:
			d.fail()
			return
		}
	case "rank", "dense_rank", "percent_rank", "cume_dist":
		if len(f.Args) != len(f.WithinGroup) {
			d.fail()
			return
		}
		for i, a := range f.Args {
			if i > 0 {
				d.appendString(", ")
			}
			typ := d.exprColumnType(f.WithinGroup[i].Expr)
			switch x := a.(type) {
			case *parser.IntegerConst:
				if pgFormatTypeName(typ) != "integer" || x.Value < 0 || x.Value > 2147483647 {
					d.fail()
					return
				}
				d.appendString(strconv.FormatInt(x.Value, 10))
			case *parser.StringConst:
				if typ == "" || strings.Contains(x.Value, `\`) {
					d.fail()
					return
				}
				d.appendString("'" + strings.ReplaceAll(x.Value, "'", "''") + "'::" + pgFormatTypeName(typ))
			default:
				d.fail()
				return
			}
		}
	default:
		d.fail()
		return
	}
	d.appendString(") WITHIN GROUP (ORDER BY ")
	for i, sb := range f.WithinGroup {
		if i > 0 {
			d.appendString(", ")
		}
		d.expr(sb.Expr)
		d.sortOptions(sb)
	}
	d.appendString(")")
	if f.Filter != nil {
		d.appendString(" FILTER (WHERE ")
		d.expr(f.Filter)
		d.appendString(")")
	}
}

// exprColumnType is the catalog type name of a column reference to a
// relation RTE, or "" when e is not one.
func (d *viewDeparser) exprColumnType(e parser.Expr) string {
	c, ok := e.(*parser.ColumnRef)
	if !ok || c.Schema != "" {
		return ""
	}
	for _, r := range d.rtes {
		if c.Table != "" && r.refname != c.Table {
			continue
		}
		for i, col := range r.cols {
			if col == c.Column && i < len(r.types) {
				return r.types[i]
			}
		}
	}
	return ""
}

// relationVisibleFunc is RelationIsVisible (namespace.c) over the session's
// effective search_path: pg_catalog is searched first unless the path lists
// it, and a relation is visible when the first path schema holding its name
// is its own schema.
func relationVisibleFunc(ctx *Context, cat *catalog.InMemory) func(schema, name string) bool {
	path := slices.Clone(searchPathSchemas(ctx))
	if own := sessionTempOwner(ctx); own != "" {
		temp := catalog.TempNamespaceName(own)
		if i := slices.Index(path, "pg_temp"); i >= 0 {
			path[i] = temp
		} else {
			path = append([]string{temp}, path...)
		}
	}
	if !slices.Contains(path, "pg_catalog") {
		path = append([]string{"pg_catalog"}, path...)
	}
	return func(schema, name string) bool {
		if !slices.Contains(path, schema) {
			return false
		}
		for _, s := range path {
			t, ok := cat.LookupTable(parser.ObjectName{Schema: s, Name: name}, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid))
			if !ok {
				continue
			}
			ts := t.Schema
			if ts == "" {
				ts = "public"
			}
			return ts == schema
		}
		return false
	}
}
