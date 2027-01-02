package executor

import (
	"slices"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// pg_get_viewdef as ruleutils.c prints it (get_query_def). viewdef_query.go makes
// the tree and viewdef_names.go chooses the names. What they do not know is an
// error, and pg_get_viewdef returns the stored text then.

const (
	prettyIndentStd   = 8 // PRETTYINDENT_STD
	prettyIndentVar   = 4 // PRETTYINDENT_VAR
	prettyIndentJoin  = 4 // PRETTYINDENT_JOIN
	prettyIndentLimit = 40
)

// deparseViewDef returns the text with the `;` at its end. pretty is
// PRETTYFLAG_PAREN; visible is RelationIsVisible.
func deparseViewDef(ctx *Context, view *catalog.Table, cat *catalog.InMemory, db uint32, visible func(schema, name string) bool, pretty bool) (string, bool) {
	if view == nil || view.ViewDef == "" || cat == nil {
		return "", false
	}
	sel, ok := viewDefSelect(view)
	if !ok {
		return "", false
	}
	q, err := analyzeView(&viewEnv{ctx: ctx, cat: cat, db: db, visible: visible}, sel)
	if err != nil {
		return "", false
	}
	var names []string
	for _, c := range view.Columns {
		names = append(names, c.Name)
	}
	p := &exprPrinter{ctx: ctx, funcs: q.env.funcs, pretty: pretty}
	p.viewQuery(q, names, true)
	return string(p.buf) + ";", true
}

// viewDefSelect is the query of a view. After a restart ViewDef can be the tree in
// pg_rewrite.ev_action, of which view.View was made then.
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

// printedQuery is the part of deparse_context that each query has of its own.
type printedQuery struct {
	q      *viewQuery
	prefix bool     // varprefix
	names  []string // resultDesc
	shown  bool     // colNamesVisible
}

func (p *exprPrinter) trimSpaces() {
	for len(p.buf) > 0 && p.buf[len(p.buf)-1] == ' ' {
		p.buf = p.buf[:len(p.buf)-1]
	}
}

// contextKeyword is appendContextKeyword with PRETTYFLAG_INDENT.
func (p *exprPrinter) contextKeyword(s string, before, after, plus int) {
	if p.flat { // appendContextKeyword without PRETTYFLAG_INDENT
		p.add(s)
		return
	}
	p.indent += before
	p.trimSpaces()
	amount := max(p.indent, 0)
	if p.indent >= prettyIndentLimit {
		amount = (prettyIndentLimit + (p.indent-prettyIndentLimit)/(prettyIndentStd/2)) % prettyIndentLimit
	}
	p.add("\n" + strings.Repeat(" ", amount+plus) + s)
	p.indent = max(p.indent+after, 0)
}

func (p *exprPrinter) clause(s string, plus int) {
	p.contextKeyword(s, -prettyIndentStd, prettyIndentStd, plus)
}

// commas calls print for each of n items.
func (p *exprPrinter) commas(n int, print func(i int)) {
	for i := range n {
		if i > 0 {
			p.add(", ")
		}
		print(i)
	}
}

// viewQuery is get_query_def and get_select_query_def.
func (p *exprPrinter) viewQuery(q *viewQuery, names []string, shown bool) {
	outer, indent := p.printed, p.indent
	defer func() { p.printed, p.indent = outer, indent }()
	q.setNames()
	// A SQL function's body has the function's namespace above it
	// (print_function_sqlbody's parentnamespace), so varprefix is always on.
	p.printed = printedQuery{q: q, prefix: q.parent != nil || len(q.rtes) != 1 || q.env.funcName != "", names: names, shown: shown}
	p.with(q)
	if q.set != nil {
		p.setOperation(q.set)
	} else {
		p.basicSelect(q)
	}
	if len(q.order) > 0 {
		p.clause(" ORDER BY ", 1)
		p.orderBy(q.order)
	}
	if q.offset != nil {
		p.clause(" OFFSET ", 0)
		p.expr(q.offset, false)
	}
	switch {
	case q.limit == nil:
	case q.ties:
		p.clause(" FETCH FIRST ", 0)
		p.add("(")
		p.expr(q.limit, false)
		p.add(") ROWS WITH TIES")
	default:
		p.clause(" LIMIT ", 0)
		if q.limit.kind == ruleConst && q.limit.null {
			p.add("ALL")
		} else {
			p.expr(q.limit, false)
		}
	}
	for _, l := range q.locks {
		p.clause(" "+l.strength.String(), 0)
		p.add(" OF " + pgQuoteIdent(l.rte.refname))
		switch l.wait {
		case parser.LockWaitNoWait:
			p.add(" NOWAIT")
		case parser.LockWaitSkipLocked:
			p.add(" SKIP LOCKED")
		}
	}
}

// with is get_with_clause.
func (p *exprPrinter) with(q *viewQuery) {
	if len(q.ctes) == 0 {
		return
	}
	p.indent += prettyIndentStd
	p.add(" WITH ")
	if q.recursive {
		p.add("RECURSIVE ")
	}
	p.commas(len(q.ctes), func(i int) {
		c := q.ctes[i]
		p.add(pgQuoteIdent(c.name))
		if len(c.aliases) > 0 {
			p.names(c.aliases)
		}
		p.add(" AS ")
		if c.materialized != "" {
			p.add(c.materialized + " ")
		}
		p.add("(")
		p.contextKeyword("", 0, 0, 0)
		p.viewQuery(c.query, nil, true)
		p.contextKeyword("", 0, 0, 0)
		p.add(")")
	})
	p.indent -= prettyIndentStd
	p.contextKeyword("", 0, 0, 0)
}

func (p *exprPrinter) names(names []string) {
	p.add("(")
	p.commas(len(names), func(i int) { p.add(pgQuoteIdent(names[i])) })
	p.add(")")
}

// setOperation is get_setop_query.
func (p *exprPrinter) setOperation(s *viewSet) {
	if q := s.leaf; q != nil {
		paren := len(q.ctes) > 0 || len(q.order) > 0 || len(q.locks) > 0 || q.offset != nil || q.limit != nil || q.set != nil
		if paren {
			p.add("(")
		}
		p.viewQuery(q, p.printed.names, p.printed.shown)
		if paren {
			p.add(")")
		}
		return
	}
	if l := s.left; l.leaf == nil && (l.op != s.op || l.all != s.all) {
		p.add("(")
		p.contextKeyword("", prettyIndentStd, 0, 0)
		p.setOperation(l)
		p.contextKeyword(") ", -prettyIndentStd, 0, 0)
	} else {
		p.setOperation(l)
		p.contextKeyword("", 0, 0, 0)
	}
	p.add([]string{parser.SetOpUnion: "UNION ", parser.SetOpIntersect: "INTERSECT ", parser.SetOpExcept: "EXCEPT "}[s.op])
	if s.all {
		p.add("ALL ")
	}
	indent := 0
	if s.right.leaf == nil {
		p.add("(")
		indent = prettyIndentStd
	}
	p.contextKeyword("", indent, 0, 0)
	shown := p.printed.shown
	p.printed.shown = false
	p.setOperation(s.right)
	p.printed.shown = shown
	p.indent -= indent
	if indent > 0 {
		p.contextKeyword(")", 0, 0, 0)
	}
}

// simpleValues is get_simple_values_rte.
func (p *exprPrinter) simpleValues(q *viewQuery) bool {
	if len(q.rtes) != 1 || q.rtes[0].kind != 'v' {
		return false
	}
	for i, t := range q.targets {
		if p.targetName(i, t) != q.rtes[0].cols[i].name {
			return false
		}
	}
	return true
}

func (p *exprPrinter) targetName(i int, t viewTarget) string {
	if i < len(p.printed.names) {
		return p.printed.names[i]
	}
	return t.name
}

// basicSelect is get_basic_select_query.
func (p *exprPrinter) basicSelect(q *viewQuery) {
	p.indent += prettyIndentStd
	if !p.flat { // PRETTY_INDENT
		p.add(" ")
	}
	if p.simpleValues(q) {
		p.values(q.rtes[0].values)
		return
	}
	p.add("SELECT")
	if len(q.on) > 0 {
		p.add(" DISTINCT ON (")
		p.commas(len(q.on), func(i int) { p.sortItem(q.on[i], false) })
		p.add(")")
	} else if q.distinct {
		p.add(" DISTINCT")
	}
	p.targetList(q.targets)
	for i, r := range q.from {
		if i == 0 {
			p.clause(" FROM ", 2)
			p.fromItem(r)
			continue
		}
		p.add(", ")
		p.fromNext(r)
	}
	if q.where != nil {
		p.clause(" WHERE ", 1)
		p.expr(q.where, false)
	}
	if len(q.group) > 0 || len(q.groupSets) > 0 {
		p.clause(" GROUP BY ", 1)
		if q.groupDistinct {
			p.add("DISTINCT ")
		}
		p.commas(len(q.group), func(i int) { p.sortItem(q.group[i], true) })
		p.commas(len(q.groupSets), func(i int) { p.groupingSet(q.groupSets[i], true) })
	}
	if q.having != nil {
		p.clause(" HAVING ", 0)
		p.expr(q.having, false)
	}
	if len(q.windows) > 0 {
		p.clause(" WINDOW ", 1)
		p.commas(len(q.windows), func(i int) {
			p.add(pgQuoteIdent(q.windows[i].name) + " AS ")
			p.window(q.windows[i])
		})
	}
}

// apart returns what print adds, without adding it.
func (p *exprPrinter) apart(print func()) []byte {
	before := p.buf
	p.buf = nil
	print()
	text := p.buf
	p.buf = before
	return text
}

// targetList is get_target_list with WRAP_COLUMN_DEFAULT: each target after the
// first starts a new line.
func (p *exprPrinter) targetList(targets []viewTarget) {
	sep := " "
	for i, t := range targets {
		p.add(sep)
		sep = ", "
		text := p.apart(func() {
			has := ""
			if t.node.kind == ruleVar {
				has = p.variable(t.node, p.printed.prefix, true)
			} else {
				p.expr(t.node, true)
				if !p.printed.shown {
					has = "?column?"
				}
			}
			if name := p.targetName(i, t); has != name {
				p.add(" AS " + pgQuoteIdent(name))
			}
		})
		if text[0] == '\n' {
			p.trimSpaces()
		} else if i > 0 {
			p.clause("", prettyIndentVar)
		}
		p.add(string(text))
	}
}

// fromNext is get_from_clause for an item after the first.
func (p *exprPrinter) fromNext(r *viewRTE) {
	text := p.apart(func() { p.fromItem(r) })
	if len(text) > 0 && text[0] == '\n' {
		p.trimSpaces()
	} else {
		p.clause("", prettyIndentVar)
	}
	p.add(string(text))
}

// variable is get_variable. It returns the name of the column.
func (p *exprPrinter) variable(n *ruleNode, prefix, top bool) string {
	v := n.variable
	if v == nil {
		p.add(n.name)
		return ""
	}
	name := v.system
	if v.col >= 0 {
		name = v.rte.colnames[v.col]
	}
	if v.rte.refname != "" && (prefix || v.col == wholeRow) {
		p.add(pgQuoteIdent(v.rte.refname) + ".")
	}
	if v.col != wholeRow {
		p.add(pgQuoteIdent(name))
		return name
	}
	p.add("*")
	if top {
		p.add("::" + p.typeName(n.typ, n.typmod))
	}
	return ""
}

// sortItem is get_rule_sortgroupclause.
func (p *exprPrinter) sortItem(s viewSort, group bool) {
	n := s.node
	switch {
	case n == nil:
		p.add(strconv.Itoa(s.colno))
	case n.kind == ruleConst:
		p.constant(n, true)
		if text := string(p.buf); !n.null && !strings.HasSuffix(text, "::"+p.typeName(n.typ, n.typmod)) {
			p.add("::" + p.typeName(n.typ, n.typmod))
		}
	case n.kind == ruleVar:
		prefix := p.printed.prefix
		if !prefix && !group && n.variable != nil && n.variable.col != wholeRow {
			// The name would mean an output column.
			name := string(p.apart(func() { p.variable(n, false, false) }))
			for i, t := range p.printed.q.targets {
				if pgQuoteIdent(p.targetName(i, t)) == name && !sameNode(t.node, n) {
					prefix = true
				}
			}
		}
		p.variable(n, prefix, false)
	default:
		// A function would look like the start of ROLLUP and such.
		paren := p.pretty || n.kind == ruleFunc || n.kind == ruleSyntax || n.kind == ruleCastFunc || n.kind == ruleAggregate
		if paren {
			p.add("(")
		}
		p.expr(n, true)
		if paren {
			p.add(")")
		}
	}
}

// groupingSet is get_rule_groupingset.
func (p *exprPrinter) groupingSet(g *viewGroupingSet, omitParens bool) {
	open, end := "", ")"
	switch g.kind {
	case parser.GroupingSetRollup:
		open = "ROLLUP("
	case parser.GroupingSetCube:
		open = "CUBE("
	case parser.GroupingSetSets:
		open = "GROUPING SETS ("
	default:
		if open = "("; omitParens && len(g.exprs) == 1 {
			open, end = "", ""
		}
	}
	p.add(open)
	p.commas(len(g.exprs), func(i int) { p.sortItem(g.exprs[i], true) })
	p.commas(len(g.items), func(i int) { p.groupingSet(g.items[i], g.kind != parser.GroupingSetSets) })
	p.add(end)
}

// orderBy is get_rule_orderby.
func (p *exprPrinter) orderBy(list []viewSort) {
	p.commas(len(list), func(i int) {
		p.sortItem(list[i], false)
		p.sortOptions(list[i].by)
	})
}

func (p *exprPrinter) sortOptions(sb parser.SortBy) {
	nulls := func(def bool) (first bool) {
		if sb.NullsFirst != nil {
			return *sb.NullsFirst
		}
		return def
	}
	switch {
	case sb.UsingOp == ">" || sb.UsingOp == "" && sb.Desc:
		p.add(" DESC")
		if !nulls(true) {
			p.add(" NULLS LAST")
		}
	case sb.UsingOp == "<" || sb.UsingOp == "":
		if nulls(false) {
			p.add(" NULLS FIRST")
		}
	default:
		name := parser.OperatorName{Name: sb.UsingOp}
		if schema, bare, ok := strings.Cut(sb.UsingOp, "."); ok {
			name.Schema, name.Name = schema, bare
		}
		p.add(" USING " + name.String())
		if nulls(p.sortsDescending(name)) {
			p.add(" NULLS FIRST")
		} else {
			p.add(" NULLS LAST")
		}
	}
}

// sortsDescending reports whether op is the ">" of a btree operator family.
func (p *exprPrinter) sortsDescending(op parser.OperatorName) bool {
	env := p.printed.q.env
	for _, o := range env.cat.UserOperatorsByName(op.Name, env.db) {
		if op.Schema != "" && env.cat.SchemaNameForOID(o.NamespaceOIDOrDefault()) != op.Schema {
			continue
		}
		for _, m := range env.cat.ListAmOpMembers() {
			if m.OperOID == o.OID && m.Method == 403 /* btree */ && (m.Strategy == 1 || m.Strategy == 5) {
				return m.Strategy == 5
			}
		}
	}
	return false
}

// window is get_rule_windowspec.
func (p *exprPrinter) window(w *viewWindow) {
	var parts []string
	part := func(print func()) { parts = append(parts, string(p.apart(print))) }
	if w.ref != "" {
		parts = append(parts, pgQuoteIdent(w.ref))
	}
	if len(w.partition) > 0 {
		part(func() {
			p.add("PARTITION BY ")
			p.commas(len(w.partition), func(i int) { p.sortItem(w.partition[i], false) })
		})
	}
	if len(w.order) > 0 {
		part(func() {
			p.add("ORDER BY ")
			p.orderBy(w.order)
		})
	}
	if f := w.frame; f != nil {
		part(func() {
			p.add([]string{parser.FrameModeRows: "ROWS ", parser.FrameModeRange: "RANGE ", parser.FrameModeGroups: "GROUPS "}[f.Mode])
			if f.HasBetween {
				p.add("BETWEEN ")
			}
			p.frameBound(f.StartKind, w.start)
			if f.HasBetween {
				p.add(" AND ")
				p.frameBound(f.EndKind, w.end)
			}
			p.add([]string{parser.FrameExcludeNone: "", parser.FrameExcludeCurrentRow: " EXCLUDE CURRENT ROW",
				parser.FrameExcludeGroup: " EXCLUDE GROUP", parser.FrameExcludeTies: " EXCLUDE TIES"}[f.Exclusion])
		})
	}
	p.add("(" + strings.Join(parts, " ") + ")")
}

func (p *exprPrinter) frameBound(kind parser.FrameBoundKind, offset *ruleNode) {
	if offset != nil {
		p.expr(offset, false)
	}
	p.add([]string{parser.FrameBoundUnboundedPreceding: "UNBOUNDED PRECEDING", parser.FrameBoundOffsetPreceding: " PRECEDING",
		parser.FrameBoundCurrentRow: "CURRENT ROW", parser.FrameBoundOffsetFollowing: " FOLLOWING",
		parser.FrameBoundUnboundedFollowing: "UNBOUNDED FOLLOWING"}[kind])
}

// values is get_values_def.
func (p *exprPrinter) values(rows [][]*ruleNode) {
	p.add("VALUES ")
	p.commas(len(rows), func(i int) {
		p.add("(")
		for j, n := range rows[i] {
			if j > 0 {
				p.add(",")
			}
			p.topExpr(n, false)
		}
		p.add(")")
	})
}

// topExpr is get_rule_expr_toplevel.
func (p *exprPrinter) topExpr(n *ruleNode, implicit bool) {
	if n.kind == ruleVar {
		p.variable(n, p.printed.prefix, true)
	} else {
		p.expr(n, implicit)
	}
}

// fromItem is get_from_clause_item.
func (p *exprPrinter) fromItem(r *viewRTE) {
	if r.kind == 'j' {
		p.joinItem(r)
		return
	}
	if r.lateral {
		p.add("LATERAL ")
	}
	alias := r.alias != "" || r.printAliases
	defs := []parser.ColumnDefinition(nil)
	switch r.kind {
	case 'r':
		if r.only {
			p.add("ONLY ")
		}
		p.add(p.relationName(r.tbl))
		alias = alias || r.refname != r.tbl.Name
	case 'q':
		p.add("(")
		p.viewQuery(r.query, nil, true)
		p.add(")")
		alias = true
	case 'v':
		p.add("(")
		p.values(r.values)
		p.add(")")
		alias = true
	case 'c':
		p.add(pgQuoteIdent(r.cte.name))
		alias = alias || r.refname != r.cte.name
	case 'f':
		defs = p.functions(r)
		alias = true
	}
	if alias {
		p.add(" " + pgQuoteIdent(r.refname))
	}
	if defs != nil {
		p.columnDefinitions(defs)
	} else {
		p.columnAliases(r)
	}
	if s := r.sample; s != nil { // get_tablesample_def
		p.add(" TABLESAMPLE " + pgQuoteIdent(s.method) + " (")
		p.commas(len(s.args), func(i int) { p.expr(s.args[i], false) })
		p.add(")")
		if s.repeat != nil {
			p.add(" REPEATABLE (")
			p.expr(s.repeat, false)
			p.add(")")
		}
	}
}

// relationName is generate_relation_name.
func (p *exprPrinter) relationName(tbl *catalog.Table) string {
	env := p.printed.q.env
	schema := tbl.Schema
	if schema == "" {
		schema = "public"
	}
	hidden := !env.visible(schema, tbl.Name)
	for q := p.printed.q; q != nil && !hidden; q = q.parent {
		hidden = slices.ContainsFunc(q.ctes, func(c *viewCTE) bool { return c.name == tbl.Name })
	}
	if !hidden {
		return pgQuoteIdent(tbl.Name)
	}
	if isOwnTempSchema(env.ctx, schema) {
		schema = "pg_temp"
	}
	return pgQuoteIdent(schema) + "." + pgQuoteIdent(tbl.Name)
}

// columnAliases is get_column_alias_list.
func (p *exprPrinter) columnAliases(r *viewRTE) {
	if !r.printAliases {
		return
	}
	if names := slices.DeleteFunc(slices.Clone(r.colnames), func(s string) bool { return s == "" }); len(names) > 0 {
		p.names(names)
	}
}

// functions prints the calls of a function item. It returns the column
// definitions that take the place of the alias list.
func (p *exprPrinter) functions(r *viewRTE) []parser.ColumnDefinition {
	first := r.funcs[0]
	switch {
	case len(r.funcs) == 1 && (len(first.defs) == 0 || !r.ordinality):
		p.expr(first.call, true)
		if r.ordinality {
			p.add(" WITH ORDINALITY")
		}
		return first.defs
	case !slices.ContainsFunc(r.funcs, func(f viewFunction) bool {
		return len(f.defs) > 0 || f.call.kind != ruleFunc || strings.TrimPrefix(f.call.name, "pg_catalog.") != "unnest" || p.funcs.GetElementType(f.call.args[0].typ) == 0
	}):
		p.add("UNNEST(")
		p.commas(len(r.funcs), func(i int) { p.expr(r.funcs[i].call.args[0], true) })
		p.add(")")
	default:
		p.add("ROWS FROM(")
		p.commas(len(r.funcs), func(i int) {
			p.expr(r.funcs[i].call, true)
			if len(r.funcs[i].defs) > 0 {
				p.add(" AS ")
				p.columnDefinitions(r.funcs[i].defs)
			}
		})
		p.add(")")
	}
	if r.ordinality {
		p.add(" WITH ORDINALITY")
	}
	return nil
}

// columnDefinitions is get_from_clause_coldeflist.
func (p *exprPrinter) columnDefinitions(defs []parser.ColumnDefinition) {
	p.add("(")
	p.commas(len(defs), func(i int) {
		def := defs[i]
		c, err := resolveColumnDefinition(p.printed.q.env.cat, def)
		if err != nil {
			notPrintable()
		}
		p.add(pgQuoteIdent(def.Name) + " " + columnTypeOf(p.ctx, c).name(p.ctx, true))
		if def.Collation != nil {
			p.add(" COLLATE ")
			if def.Collation.Schema != "" {
				p.add(pgQuoteIdent(def.Collation.Schema) + ".")
			}
			p.add(pgQuoteIdent(def.Collation.Name))
		}
	})
	p.add(")")
}

func (p *exprPrinter) joinItem(r *viewRTE) {
	open, end := "(", ")"
	if p.pretty {
		open, end = "", ""
	}
	if r.alias != "" {
		p.add("(")
	} else {
		p.add(open)
	}
	p.fromItem(r.left)
	word := map[parser.JoinType]string{parser.JoinLeft: " LEFT JOIN ", parser.JoinRight: " RIGHT JOIN ", parser.JoinFull: " FULL JOIN "}[r.join]
	if word == "" {
		if word = " JOIN "; r.quals == nil && r.merged == 0 {
			word = " CROSS JOIN "
		}
	}
	p.clause(word, prettyIndentJoin)
	paren := p.pretty && r.right.kind == 'j' && r.right.alias == ""
	if paren {
		p.add("(")
	}
	p.fromItem(r.right)
	if paren {
		p.add(")")
	}
	switch {
	case r.merged > 0:
		p.add(" USING ")
		p.names(r.usingNames)
		if r.usingAlias != "" {
			p.add(" AS " + pgQuoteIdent(r.usingAlias))
		}
	case r.quals != nil:
		p.add(" ON " + open)
		p.expr(r.quals, false)
		p.add(end)
	case word != " CROSS JOIN ":
		p.add(" ON TRUE")
	}
	if r.alias == "" {
		p.add(end)
		return
	}
	p.add(") " + pgQuoteIdent(r.refname))
	p.columnAliases(r)
}

// sublink is get_sublink_expr.
func (p *exprPrinter) sublink(n *ruleNode) {
	if n.name == "ARRAY" {
		p.add("ARRAY")
	}
	p.add("(")
	if len(n.args) > 1 {
		p.add("(")
	}
	p.list(n.args)
	if len(n.args) > 1 {
		p.add(")")
	}
	end := ")"
	switch {
	case n.name == "EXISTS":
		p.add("EXISTS (")
	case len(n.args) == 0:
		end = ""
	case n.all:
		p.add(" " + n.name + " ALL (")
	case n.name == "=":
		p.add(" IN (")
	default:
		p.add(" " + n.name + " ANY (")
	}
	p.viewQuery(n.query, nil, false)
	p.add(end + ")")
}

// aggregate is get_agg_expr and get_windowfunc_expr.
func (p *exprPrinter) aggregate(n *ruleNode) {
	c := n.call
	p.add(n.name + "(")
	if c.distinct {
		p.add("DISTINCT ")
	}
	if c.star {
		p.add("*")
	}
	p.commas(len(n.args), func(i int) {
		if n.variadic && i == len(n.args)-1 {
			p.add("VARIADIC ")
		}
		p.expr(n.args[i], true)
	})
	if len(c.order) > 0 {
		if c.direct >= 0 {
			p.add(") WITHIN GROUP (ORDER BY ")
		} else {
			p.add(" ORDER BY ")
		}
		p.orderBy(c.order)
	}
	if c.filter != nil {
		p.add(") FILTER (WHERE ")
		p.expr(c.filter, false)
	}
	p.add(")")
	if w := c.window; w != nil {
		p.add(" OVER ")
		if w.name != "" {
			p.add(pgQuoteIdent(w.name))
		} else {
			p.window(w)
		}
	}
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
