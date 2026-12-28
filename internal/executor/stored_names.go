package executor

import (
	"cmp"
	"errors"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
	"github.com/goopg/goopg/internal/storage/lmgr"
)

// namesFound is what the names in a text were found to mean, by position.
type namesFound struct {
	functions map[int]calledFunction
	stars     map[int][]parser.ResTarget
}

type calledFunction struct {
	oid     uint32
	inexact bool
}

// watchNames is cat with a record of the names looked up through it.
func watchNames(ctx *Context, cat catalog.Catalog) (catalog.Catalog, namesFound) {
	watch := catalog.WithSearchPath(cat, nil)
	if sp, ok := cat.(*catalog.SearchPathCatalog); ok {
		*watch = *sp
	} else {
		watch.DBOid = ctx.CurrentDatabaseOid
	}
	found := namesFound{map[int]calledFunction{}, map[int][]parser.ResTarget{}}
	watch.OnUserOperator = nil
	watch.OnFunction = func(pos int, oid uint32, inexact bool) { found.functions[pos] = calledFunction{oid, inexact} }
	watch.OnStar = func(pos int, targets []parser.ResTarget) { found.stars[pos] = targets }
	return optimizer.WithSchemaOnly(optimizer.WithFdwSession(watch, ctx)), found
}

// storeNames puts what the names in sql, which was parsed to node, mean now in
// their place; see catalog.StoredName. A name that means nothing stays.
func storeNames(ctx *Context, sql string, node any, found namesFound) string {
	cat := withSchemaUsage(ctx, ctxPlanCatalogBase(ctx))
	refs := parser.NameRefs(node)

	// s.t.a needs t to be one relation of the text once the schema is gone.
	relation := func(r parser.NameRef) string {
		if schema := storedRelation(cat, r.Schema, r.Name); catalog.IsStoredName(schema) {
			return schema
		}
		return ""
	}
	named := map[string]string{}
	for _, r := range refs {
		if r.Kind == parser.RelationRef && !r.Alias {
			schema := relation(r)
			if other, ok := named[r.Name]; ok && other != schema {
				schema = ""
			}
			named[r.Name] = schema
		}
	}
	for pos := range found.stars {
		refs = append(refs, parser.NameRef{Pos: pos, Kind: starRef})
	}
	slices.SortStableFunc(refs, func(a, b parser.NameRef) int { return b.Pos - a.Pos })
	for _, r := range refs {
		if catalog.IsStoredName(r.Schema) {
			continue
		}
		schema := ""
		switch r.Kind {
		case starRef:
			sql = writeStar(sql, r.Pos, found.stars[r.Pos], named)
			continue
		case parser.ColumnRelRef:
			if start, _, ok := parser.NameSpan(sql, r.Pos); ok && named[r.Name] != "" && named[r.Name] == relation(r) {
				if q := parser.QualifiedNames(sql[start:]); len(q) > 0 && q[0].Start == 0 {
					sql = sql[:start] + pgQuoteIdent(r.Name) + sql[start+q[0].End:]
				}
			}
			continue
		case parser.RelationRef:
			if schema = storedRelation(cat, r.Schema, r.Name); catalog.IsStoredName(schema) && !r.Alias && named[r.Name] == "" {
				continue
			}
		case parser.RegclassRef:
			start, end, text, ok := quotedLiteralAt(sql, r.Pos)
			s, name, parsed := splitRegQualifiedName(text)
			if !ok || !parsed || catalog.IsStoredName(s) {
				continue
			}
			if stored := storedRelation(cat, s, name); stored != "" {
				sql = sql[:start] + "'" + strings.ReplaceAll(qualifiedText(stored, name), "'", "''") + "'" + sql[end:]
			}
			continue
		case parser.CollationRef:
			if oid, err := collationOID(ctx, 0, parser.ObjectName{Schema: r.Schema, Name: r.Name}); err == nil && oid >= catalog.FirstUserOID {
				schema = catalog.StoredName(oid)
			}
		default:
			switch f, ok := found.functions[r.Pos]; {
			case !ok:
			case f.oid >= parsefunc.FirstGenbkiObjectID:
				schema = catalog.StoredName(f.oid)
			case f.inexact && r.Schema == "":
				schema = "pg_catalog"
			}
		}
		if start, end, ok := parser.NameSpan(sql, r.Pos); ok && schema != "" {
			name := qualifiedText(schema, r.Name)
			if schema == "pg_catalog" && r.Kind != parser.RelationRef {
				// Not every call in a syntax of its own can have a schema.
				if text := sql[:start] + name + sql[end:]; strings.HasPrefix(strings.TrimLeft(sql[end:], " \t\r\n"), "(") && parses(text, node) {
					sql = text
				}
				continue
			}
			if r.Kind == parser.RelationRef && catalog.IsStoredName(schema) {
				rest := strings.TrimLeft(sql[end:], " \t\r\n")
				if strings.HasPrefix(rest, "*") {
					end = len(sql) - len(rest) + 1 // t * is the long form of t
					rest = strings.TrimLeft(rest[1:], " \t\r\n")
				}
				if !r.Alias {
					name += " AS " + pgQuoteIdent(r.Name)
				} else if len(rest) < 3 || !strings.EqualFold(rest[:2], "as") || !strings.ContainsAny(rest[2:3], " \t\r\n\"/-") {
					name += " AS"
				}
			}
			sql = sql[:start] + name + sql[end:]
		}
	}
	return sql
}

// starRef is a star in a list of parser.NameRef.
const starRef parser.NameRefKind = '*'

// writeStar writes the columns that the star at pos stands for. named are the
// relations that have lost their schema.
func writeStar(sql string, pos int, targets []parser.ResTarget, named map[string]string) string {
	source, end, ok := parser.StarEnd(sql, pos)
	if !ok || len(targets) == 0 {
		return sql
	}
	items := make([]string, len(targets))
	for i, t := range targets {
		switch x := t.Expr.(type) {
		case *parser.ColumnRef:
			if t.Alias != "" {
				return sql
			}
			items[i] = pgQuoteIdent(x.Column)
			if x.Table != "" {
				items[i] = qualifiedText(x.Table, x.Column)
				if source > pos && sql[pos] == '(' {
					items[i] = sql[pos:source] + "." + pgQuoteIdent(x.Column) // (f()).*
				}
			}
			if x.Schema != "" && named[x.Table] == "" {
				items[i] = pgQuoteIdent(x.Schema) + "." + items[i]
			}
		case *parser.FieldSelect:
			items[i] = sql[pos:source] + "." + pgQuoteIdent(x.Field)
		default:
			return sql
		}
	}
	return sql[:pos] + strings.Join(items, ", ") + sql[end:]
}

// storedRelation is the schema to store for a relation.
func storedRelation(cat catalog.Catalog, schema, name string) string {
	t, ok := cat.LookupTable(parser.ObjectName{Schema: schema, Name: name})
	switch {
	case !ok || t.OID == 0:
		return ""
	case t.OID < parsefunc.FirstGenbkiObjectID:
		if t.Schema == "" {
			return "pg_catalog"
		}
		return t.Schema
	}
	return catalog.StoredName(t.OID)
}

// displayNames prints the stored names in sql as generate_relation_name and
// generate_function_name do: as they are now, with the schema if search_path
// does not find them.
func displayNames(ctx *Context, sql string) string {
	im := catalog.BaseInMemory(ctx.Catalog)
	if im == nil || !strings.Contains(sql, storedNameText) && !strings.Contains(sql, "pg_catalog.") {
		return sql
	}
	db := catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)
	names := parser.QualifiedNames(sql)
	for i := len(names) - 1; i >= 0; i-- {
		q := names[i]
		oid, stored := catalog.StoredOID(q.Schema)
		switch {
		case !stored:
			if q.Schema == "pg_catalog" && q.Call && !builtinHidden(ctx, q.Name) {
				sql = sql[:q.Start] + pgQuoteIdent(q.Name) + sql[q.End:]
			}
			continue
		case q.Call:
			if name := displayFunction(ctx, im, oid); name != "" {
				sql = sql[:q.Start] + name + sql[q.End:]
			}
			continue
		}
		now, ok := im.LookupTableByOID(oid, db)
		if !ok {
			if c := im.CollationByOID(oid); c != nil {
				sql = sql[:q.Start] + displayCollation(ctx, im, c) + sql[q.End:]
			}
			continue
		}
		text, end := displayRelation(ctx, im, now), q.End
		if q.Alias != "" {
			end = q.AliasEnd
			var columns string
			if len(q.Columns) > 0 {
				end = q.ColumnsEnd
				columns = displayAliases(now, q)
			}
			if columns != "" || q.Alias != now.Name {
				text += " AS " + pgQuoteIdent(q.Alias) + columns
			}
		}
		sql = sql[:q.Start] + text + sql[end:]
	}
	return displayRegclass(ctx, im, sql)
}

// storedNameText starts a stored name in SQL text.
const storedNameText = "\"\x01"

func displayRelation(ctx *Context, im *catalog.InMemory, t *catalog.Table) string {
	schema := t.Schema
	if schema == "" {
		schema = "public"
	}
	if relationVisibleFunc(ctx, im)(schema, t.Name) {
		return pgQuoteIdent(t.Name)
	}
	return qualifiedText(schema, t.Name)
}

// displayCollation is generate_collation_name.
func displayCollation(ctx *Context, im *catalog.InMemory, c *catalog.UserCollation) string {
	db := catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)
	schema := im.SchemaNameForOID(c.NamespaceOID, db)
	if _, builtin := catalog.BuiltinCollationOIDByName(c.Name); !builtin {
		for _, s := range searchPathSchemas(ctx) {
			if im.FindCollation(c.Name, s, db) != nil {
				if s == schema {
					return pgQuoteIdent(c.Name)
				}
				break
			}
		}
	}
	return qualifiedText(schema, c.Name)
}

// displayFunction names a function or an aggregate of a user; "" if it is gone.
func displayFunction(ctx *Context, im *catalog.InMemory, oid uint32) string {
	if r := im.Routines().LookupByOID(oid); r != nil {
		return displayRoutine(ctx, r)
	}
	if a, ok := im.LookupUserAggregateByOID(oid); ok {
		return displayRoutine(ctx, &catalog.Routine{Schema: im.SchemaNameForOID(a.NamespaceOIDOrDefault()), Name: a.Name})
	}
	return ""
}

func displayRoutine(ctx *Context, r *catalog.Routine) string {
	schema := r.Schema
	if schema == "" {
		schema = "public"
	}
	if !parsefunc.IsBuiltinFunction(r.Name) {
		if first := functionsVisibleBefore(ctx, r.Name); len(first) > 0 && first[0] == schema {
			return pgQuoteIdent(r.Name)
		}
	}
	return qualifiedText(schema, r.Name)
}

// functionsVisibleBefore are the schemas of search_path, in its order, that
// have a function of this name.
func functionsVisibleBefore(ctx *Context, name string) (schemas []string) {
	rs := ctx.Catalog.Routines()
	if rs == nil {
		return nil
	}
	db := catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)
	for _, s := range searchPathSchemas(ctx) {
		if n := (parser.ObjectName{Schema: s, Name: name}); len(rs.LookupByName(n, db)) > 0 || len(ctx.Catalog.UserAggregatesNamed(n, db)) > 0 {
			schemas = append(schemas, s)
		}
	}
	return schemas
}

// builtinHidden says that search_path finds another function before the built-in
// one. pg_catalog is searched first unless the path has it further back.
func builtinHidden(ctx *Context, name string) bool {
	path := searchPathSchemas(ctx)
	at := slices.Index(path, "pg_catalog")
	if at <= 0 {
		return false
	}
	return slices.ContainsFunc(functionsVisibleBefore(ctx, name), func(s string) bool { return slices.Contains(path[:at], s) })
}

// displayAliases is the column alias list of q, a FROM item of t, without the
// columns that t got later. It is empty if it is not of the query and the columns
// still have these names.
func displayAliases(t *catalog.Table, q parser.QualifiedName) string {
	var names []string
	same := catalog.HasOwnColumns(q.Schema)
	for i, name := range q.Columns {
		if !catalog.IsLaterColumn(name) {
			names = append(names, pgQuoteIdent(name))
			same = same && i < len(t.Columns) && t.Columns[i].Name == name
		}
	}
	if same || len(names) == 0 {
		return ""
	}
	return "(" + strings.Join(names, ", ") + ")"
}

// displayRegclass prints the stored names in constants.
func displayRegclass(ctx *Context, im *catalog.InMemory, sql string) string {
	for from := 0; ; {
		at := strings.Index(sql[from:], "'"+storedNameText)
		if at < 0 {
			return sql
		}
		at += from
		from = at + 1
		start, end, text, ok := quotedLiteralAt(sql, at)
		if !ok {
			continue
		}
		schema, _, _ := splitRegQualifiedName(text)
		oid, _ := catalog.StoredOID(schema)
		if t, ok := im.LookupTableByOID(oid, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)); ok {
			shown := "'" + strings.ReplaceAll(displayRelation(ctx, im, t), "'", "''") + "'"
			if !strings.HasPrefix(sql[end:], "::") {
				shown += "::regclass"
			}
			sql = sql[:start] + shown + sql[end:]
		}
	}
}

var storedCall = regexp.MustCompile(`\x01([0-9]+)\.[^\s(]+`)

// displayCalls is displayNames for the names of functions as a plan has them.
func displayCalls(ctx *Context, text string) string {
	if !strings.Contains(text, "\x01") {
		return text
	}
	im := catalog.BaseInMemory(ctx.Catalog)
	return storedCall.ReplaceAllStringFunc(text, func(s string) string {
		schema, _, _ := strings.Cut(s, ".")
		if oid, ok := catalog.StoredOID(schema); ok && im != nil {
			if name := displayFunction(ctx, im, oid); name != "" {
				return name
			}
		}
		return s
	})
}

func qualifiedText(schema, name string) string {
	return pgQuoteIdent(schema) + "." + pgQuoteIdent(name)
}

// parses reports whether sql can be parsed as what node is.
func parses(sql string, node any) bool {
	if _, view := node.(*parser.SelectStmt); view {
		return parseView(sql) != nil
	}
	_, err := parser.ParseExpr(sql)
	return err == nil
}

func parseView(sql string) *parser.SelectStmt {
	stmts, err := parser.Parse(sql)
	if err != nil || len(stmts) != 1 {
		return nil
	}
	sel, _ := stmts[0].(*parser.SelectStmt)
	return sel
}

// bindViewNames is storeNames for the query of a view.
func bindViewNames(ctx *Context, rawDef string) (text string, query *parser.SelectStmt, ok bool) {
	sel := parseView(rawDef)
	if sel == nil {
		return "", nil, false
	}
	base := withSchemaUsage(ctx, ctxPlanCatalogBase(ctx))
	cat, found := watchNames(ctx, base)
	plan, err := optimizer.Plan(sel, cat)
	if err != nil {
		// What the planner cannot plan was accepted before.
		return "", nil, false
	}
	for _, stars := range []bool{true, false} {
		if !stars {
			clear(found.stars)
		}
		text = storeNames(ctx, rawDef, parseView(rawDef), found)
		if text == rawDef {
			return "", nil, false
		}
		// The names must mean the same.
		if query = parseView(text); query == nil {
			continue
		}
		again, err := optimizer.Plan(parseView(text), optimizer.WithoutWrappers(storedPlanCatalog(ctx)))
		if err == nil && sameOutput(base, plan.Output(), again.Output()) {
			return text, query, true
		}
	}
	return "", nil, false
}

func sameOutput(cat catalog.Catalog, a, b optimizer.Schema) bool {
	types := parsefunc.NewCatalog(cat)
	return slices.EqualFunc(a, b, func(x, y optimizer.SchemaColumn) bool {
		// The result of an inlined function can be int4 where that of the call is int.
		return x.Name == y.Name && (x.Type.Name == y.Type.Name || types.TypeOID(x.Type) != 0 && types.TypeOID(x.Type) == types.TypeOID(y.Type))
	})
}

// columnChange is a change of one column of a relation, for the queries of the
// views over it: at is its index, and columns are those from before.
type columnChange struct {
	kind    byte // 'r' renamed, 'a' added, 'd' dropped, 'h' hidden
	at      int
	columns []catalog.Column
}

// followColumnInViews keeps the names that the views over the relation oid have
// for its columns. They are in the alias list of the FROM item, which has all
// columns; one that the query does not know has a name that it cannot use.
func followColumnInViews(ctx *Context, im *catalog.InMemory, oid uint32, change columnChange) error {
	for _, v := range im.UserRelations(catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)) {
		if err := followColumnInPolicies(ctx, im, v, oid, change); err != nil {
			return err
		}
		if v.View == nil {
			continue
		}
		def := changeColumnAliases(v.ViewDef, oid, change)
		if def == v.ViewDef {
			continue
		}
		query := parseView(def)
		if query == nil {
			return &ExecError{Code: "XX000", Message: "cannot read the query of view " + v.Name}
		}
		// A query tree has the column by its number: a new name or a column at the
		// end changes nothing in it, and DROP COLUMN has the numbers changed
		// (rewriteStoredRules).
		tree := viewStoredAsTree(ctx, v.OID)
		if err := ctx.acquireDDLLockTxn(im.RelFileNode(v), lmgr.AccessExclusiveLock); err != nil {
			return err
		}
		catalog.Track(im, v)
		v.ViewDef, v.View = def, query
		if tree {
			continue
		}
		if err := rewriteTableCatalogRows(ctx, v); err != nil {
			return err
		}
	}
	return nil
}

// followColumnInPolicies does the same for the subqueries in tbl's policies.
func followColumnInPolicies(ctx *Context, im *catalog.InMemory, tbl *catalog.Table, oid uint32, change columnChange) error {
	var policies []catalog.PolicyInfo
	for i, p := range tbl.Policies {
		if !changePolicyAliases(&p, oid, change) {
			continue
		}
		if policies == nil {
			policies = slices.Clone(tbl.Policies)
		}
		policies[i] = p
	}
	if policies == nil {
		return nil
	}
	if err := ctx.acquireDDLLockTxn(im.RelFileNode(tbl), lmgr.AccessExclusiveLock); err != nil {
		return err
	}
	catalog.Track(im, tbl)
	tbl.Policies = policies
	return rewriteTableCatalogRows(ctx, tbl)
}

func changePolicyAliases(p *catalog.PolicyInfo, oid uint32, change columnChange) (changed bool) {
	for _, q := range []struct {
		e   *parser.Expr
		sql *string
	}{{&p.Using, &p.UsingSQL}, {&p.WithCheck, &p.WithCheckSQL}} {
		if *q.e == nil {
			continue
		}
		was := cmp.Or(*q.sql, defaultExprToSQL(*q.e))
		def := changeColumnAliases(was, oid, change)
		if def == was {
			continue
		}
		if e, err := parser.ParseExpr(def); err == nil {
			*q.e, *q.sql, changed = e, def, true
		}
	}
	return changed
}

func changeColumnAliases(def string, oid uint32, change columnChange) string {
	if !strings.Contains(def, storedNameText) {
		return def
	}
	names := parser.QualifiedNames(def)
	for i := len(names) - 1; i >= 0; i-- {
		q := names[i]
		if got, ok := catalog.StoredOID(q.Schema); !ok || got != oid || q.Alias == "" || q.Call {
			continue
		}
		schema, end := q.Schema, q.AliasEnd
		if len(q.Columns) > 0 {
			end = q.ColumnsEnd
		} else if change.kind == 'd' {
			continue
		} else {
			schema = catalog.StoredNameWithColumns(oid)
		}
		columns := make([]string, len(change.columns), len(change.columns)+1)
		for k, c := range change.columns {
			if columns[k] = c.Name; k < len(q.Columns) {
				columns[k] = q.Columns[k]
			}
		}
		switch change.kind {
		case 'a':
			columns = append(columns, catalog.LaterColumn(len(columns)+1, i))
		case 'd':
			columns = slices.Delete(columns, change.at, change.at+1)
		case 'h':
			columns[change.at] = catalog.LaterColumn(change.at+1, i)
		}
		for k := range columns {
			columns[k] = pgQuoteIdent(columns[k])
		}
		def = def[:q.Start] + qualifiedText(schema, q.Name) + " AS " + pgQuoteIdent(q.Alias) + "(" + strings.Join(columns, ", ") + ")" + def[end:]
	}
	return def
}

// viewsUsingColumn are the views whose query needs the column at of the relation
// tbl: without it, they cannot be planned.
func viewsUsingColumn(ctx *Context, im *catalog.InMemory, tbl *catalog.Table, at int) (views []*catalog.Table) {
	for _, v := range im.UserRelations(catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)) {
		if v.View == nil {
			continue
		}
		hidden := changeColumnAliases(v.ViewDef, tbl.OID, columnChange{kind: 'h', at: at, columns: tbl.Columns})
		if hidden == v.ViewDef {
			continue
		}
		q := parseView(hidden)
		if q != nil {
			var pe *optimizer.PlanError
			if _, err := optimizer.Plan(q, optimizer.WithoutWrappers(storedPlanCatalog(ctx))); !errors.As(err, &pe) || pe.Code != "42703" {
				continue
			}
		}
		views = append(views, v)
	}
	slices.SortFunc(views, func(a, b *catalog.Table) int { return cmp.Compare(a.OID, b.OID) })
	return views
}

// ViewQueryText is the SQL text of a query over one relation, as it is rebuilt
// from a stored query tree.
func ViewQueryText(sel *parser.SelectStmt) (string, *parser.SelectStmt, bool) {
	var items []string
	for _, t := range sel.Targets {
		text := defaultExprToSQL(t.Expr)
		if t.Alias != "" {
			text += " AS " + pgQuoteIdent(t.Alias)
		}
		items = append(items, text)
	}
	if len(sel.From) != 1 || len(items) == 0 {
		return "", nil, false
	}
	rv := sel.From[0]
	text := "SELECT " + strings.Join(items, ", ") + " FROM " + qualifiedText(rv.Schema, rv.Name) + " AS " + pgQuoteIdent(rv.Alias)
	if sel.Where != nil {
		text += " WHERE " + defaultExprToSQL(sel.Where)
	}
	query := parseView(text)
	if query == nil || !sameParse(reflect.ValueOf(query), reflect.ValueOf(sel)) {
		return "", nil, false
	}
	return text, query, true
}

// bindExprNames is storeNames for an expression over the relations of scope, and
// replaces its date/time literals by their values. One
// that the planner cannot resolve stays as it is.
func bindExprNames(ctx *Context, sql string, scope exprScope) string {
	sql = bindExprLiterals(ctx, sql, scope)
	e, err := parser.ParseExpr(sql)
	if err != nil || len(parser.NameRefs(&e)) == 0 {
		return sql
	}
	resolve := func(e parser.Expr, cat catalog.Catalog) (string, bool) {
		r, err := optimizer.ResolveExprOver(e, cat, "", scope.tables, scope.aliases)
		if err != nil {
			return "", false
		}
		return optimizer.ExprType(r).Name, true
	}
	cat, found := watchNames(ctx, withSchemaUsage(ctx, ctxPlanCatalogBase(ctx)))
	want, ok := resolve(e, cat)
	if !ok {
		return sql
	}
	e, _ = parser.ParseExpr(sql) // as it was
	text := storeNames(ctx, sql, &e, found)
	back, err := parser.ParseExpr(text)
	if err != nil {
		return sql
	}
	if got, ok := resolve(back, storedPlanCatalog(ctx)); !ok || got != want {
		return sql
	}
	return text
}

// bindTreeNames is bindExprNames for an expression kept as a parse tree, and as
// the text src unless that is empty.
func bindTreeNames(ctx *Context, e parser.Expr, src string, scope exprScope) (parser.Expr, string) {
	if e == nil {
		return e, src
	}
	sql := cmp.Or(src, defaultExprToSQL(e))
	if len(parser.NameRefs(&e)) == 0 && !strings.Contains(sql, "'") {
		return e, src
	}
	if back, err := parser.ParseExpr(sql); err != nil || !sameParse(reflect.ValueOf(&back), reflect.ValueOf(&e)) {
		return e, src
	}
	text := bindExprNames(ctx, sql, scope)
	if text == sql {
		return e, src
	}
	bound, err := parser.ParseExpr(text)
	if err != nil {
		return e, src
	}
	if src != "" {
		src = text
	}
	return bound, src
}

// StoredNumbers gives objects new OIDs in the names of stored expressions: a
// copy of a database has other functions and views than its template.
type StoredNumbers map[uint32]uint32

var storedNumber = regexp.MustCompile(`"\x01[0-9]+`)

// Text is sql with the new OIDs.
func (m StoredNumbers) Text(sql string) string {
	if !strings.Contains(sql, storedNameText) {
		return sql
	}
	return storedNumber.ReplaceAllStringFunc(sql, func(s string) string {
		if oid, ok := catalog.StoredOID(s[1:]); ok && m[oid] != 0 {
			return `"` + catalog.StoredName(m[oid])
		}
		return s
	})
}

func (m StoredNumbers) expr(e *parser.Expr, src *string) error {
	if *e == nil {
		return nil
	}
	was := cmp.Or(*src, defaultExprToSQL(*e))
	sql := m.Text(was)
	if sql == was {
		return nil
	}
	back, err := parser.ParseExpr(sql)
	if err != nil {
		return err
	}
	if *e = back; *src != "" {
		*src = sql
	}
	return nil
}

// Table changes the expressions of a table, whose slices nothing else uses.
func (m StoredNumbers) Table(t *catalog.Table) error {
	if t.View != nil {
		if def := m.Text(t.ViewDef); def != t.ViewDef {
			query := parseView(def)
			if query == nil {
				return &ExecError{Code: "XX000", Message: "cannot read the query of view " + t.Name}
			}
			t.ViewDef, t.View = def, query
		}
	}
	var none string
	var errs []error
	for i := range t.Columns {
		errs = append(errs, m.expr(&t.Columns[i].DefaultExpr, &none))
		t.Columns[i].GeneratedExpr = m.Text(t.Columns[i].GeneratedExpr)
	}
	for i := range t.CheckConstraints {
		t.CheckConstraints[i] = m.Text(t.CheckConstraints[i])
	}
	for i := range t.NamedChecks {
		t.NamedChecks[i].Expr = m.Text(t.NamedChecks[i].Expr)
	}
	for i := range t.PartitionKeyExprs {
		errs = append(errs, m.expr(&t.PartitionKeyExprs[i], &none))
	}
	for i := range t.Policies {
		p := &t.Policies[i]
		errs = append(errs, m.expr(&p.Using, &p.UsingSQL), m.expr(&p.WithCheck, &p.WithCheckSQL))
	}
	for i := range t.Triggers {
		errs = append(errs, m.expr(&t.Triggers[i].WhenExpr, &t.Triggers[i].WhenSQL))
	}
	return errors.Join(errs...)
}

// Index does the same for an index.
func (m StoredNumbers) Index(idx *catalog.Index) error {
	var none string
	var errs []error
	for i, e := range idx.ColExprs {
		if e != nil {
			own := *e
			errs = append(errs, m.expr(&own, &none))
			idx.ColExprs[i] = &own
		}
	}
	for i := range idx.ColExprStrings {
		idx.ColExprStrings[i] = m.Text(idx.ColExprStrings[i])
	}
	idx.PredicateString = m.Text(idx.PredicateString)
	return errors.Join(append(errs, m.expr(&idx.Predicate, &none))...)
}
