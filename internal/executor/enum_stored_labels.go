package executor

import (
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
	"github.com/goopg/goopg/internal/utils/adt/array"
	"github.com/goopg/goopg/internal/utils/adt/ranges"
)

// PostgreSQL has the values of an enum type in stored expressions as constants with
// the OID of the label; goopg has the text of the expression with the label in it.
// So ALTER TYPE ... RENAME VALUE changes the texts.

// enumLabelChange changes one label of an enum type in values that are made of it.
type enumLabelChange struct {
	ctx      *Context
	types    *parsefunc.Catalog
	enum     uint32
	old, new string
	quoted   string // what a text with the label has in it, "" if that is not known
}

func (c *enumLabelChange) value(typ uint32, text string) (string, bool) {
	typ = c.types.GetBaseType(typ)
	if typ == c.enum {
		return c.new, text == c.old
	}
	t := c.types.Type(typ)
	if t == nil || typ < catalog.FirstUserOID {
		return "", false
	}
	if elem := c.types.GetElementType(typ); elem != 0 {
		v, perr := array.Parse(text, ',')
		if perr != nil {
			return "", false
		}
		changed := false
		for i, e := range v.Elems {
			if value, ok := c.value(elem, e.Text); ok && !e.Null {
				v.Elems[i].Text, changed = value, true
			}
		}
		return v.Text(','), changed
	}
	im, ok := underlyingInMemory(c.ctx.Catalog)
	if !ok {
		return "", false
	}
	switch t.TypType {
	case 'c':
		cols, _ := catalog.OwnCompositeColumns(ctxPlanCatalogBase(c.ctx), catalog.Type{Name: c.types.GoopgTypeName(typ)})
		fields, nulls, err := parseRecordText(text)
		if err != nil || len(cols) != len(fields) {
			return "", false
		}
		changed := false
		for i, f := range fields {
			if nulls[i] {
				continue
			}
			if value, ok := c.value(c.types.TypeOID(cols[i].Type), f); ok {
				f, changed = value, true
			}
			fields[i] = recordFieldQuote(f)
		}
		return "(" + strings.Join(fields, ",") + ")", changed
	case 'r':
		if rt, ok := im.LookupRangeTypeByOID(typ); ok {
			return c.rangeValue(rt, text)
		}
	case 'm':
		for _, rt := range im.ListRangeTypes() {
			if rt.MultirangeOID != typ {
				continue
			}
			ranges, err := splitMultirange(text, 0)
			changed := false
			for i, r := range ranges {
				if value, ok := c.rangeValue(rt, r); ok {
					ranges[i], changed = value, true
				}
			}
			return "{" + strings.Join(ranges, ",") + "}", changed && err == nil
		}
	}
	return "", false
}

func (c *enumLabelChange) rangeValue(rt *catalog.RangeType, text string) (string, bool) {
	flags, lower, upper, err := rangeParse(text, 0)
	if err != nil {
		return "", false
	}
	changed := false
	bound := func(has bool, text *string) {
		if value, ok := c.value(rt.SubtypeOID, *text); has && ok {
			*text, changed = value, true
		}
	}
	bound(rangeHasLbound(flags), &lower)
	bound(rangeHasUbound(flags), &upper)
	return string(ranges.AppendText(nil, flags, lower, upper)), changed
}

func (c *enumLabelChange) literals(sql string) *literalRewriter {
	r := newLiteralRewriter(c.ctx, sql)
	r.change = c.value
	return r
}

func (c *enumLabelChange) mayHave(sql string) bool {
	return strings.Contains(sql, "'") && strings.Contains(sql, c.quoted)
}

// text changes the text of an expression.
func (c *enumLabelChange) text(sql *string, scope exprScope) bool {
	if !c.mayHave(*sql) {
		return false
	}
	was := *sql
	*sql = c.literals(was).expr(scope)
	return *sql != was
}

// expr changes an expression that is kept as a tree, and as a text if src has it.
func (c *enumLabelChange) expr(e *parser.Expr, src *string, scope exprScope) bool {
	if e == nil || *e == nil {
		return false
	}
	if lit, ok := (*e).(*parser.StringConst); ok && scope.column != nil {
		value, ok := c.value(c.types.TypeOID(scope.column.Type), lit.Value)
		if ok {
			*e = parser.NewStringConst(lit.Pos(), value)
		}
		return ok
	}
	sql := defaultExprToSQL(*e)
	if src != nil && *src != "" {
		sql = *src
	}
	if !c.text(&sql, scope) {
		return false
	}
	back, err := parser.ParseExpr(sql)
	if err != nil {
		return false
	}
	*e = back
	if src != nil && *src != "" {
		*src = sql
	}
	return true
}

// storedLabels finds the expressions of the database that have the label old of et.
// It must run while they can still be read; the functions it returns store them with
// the label new.
func (o *ddlOp) storedLabels(im *catalog.InMemory, et *catalog.EnumType, old, new string) (follow []func() error) {
	c := &enumLabelChange{ctx: o.ctx, types: functionCatalog(o.ctx), enum: et.OID, old: old, new: new}
	if !strings.ContainsAny(old, `"\`) {
		c.quoted = strings.ReplaceAll(old, "'", "''")
	}
	db := catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid)
	for _, t := range im.UserRelations(db) {
		follow = append(follow, o.tableLabels(im, c, t)...)
		for _, idx := range im.IndexesToRead(t, db) {
			if change := o.indexLabels(im, c, t, idx); change != nil {
				follow = append(follow, change)
			}
		}
		for _, st := range im.StatisticsObjectsForTable(t.OID, db) {
			exprs, changed := slices.Clone(st.Exprs), false
			for i := range exprs {
				changed = c.text(&exprs[i], exprScope{tables: []*catalog.Table{t}, aliases: []string{""}}) || changed
			}
			if changed {
				follow = append(follow, func() error {
					catalog.Track(im, st)
					im.Assign(func() { st.Exprs = exprs })
					return o.resyncStatisticExtHeap(st)
				})
			}
		}
	}
	for _, d := range im.AllDomains() {
		name := im.DomainQualifiedName(d)
		if have, ok := im.LookupDomain(name, db); !ok || have != d {
			continue
		}
		def := d.Default
		if c.expr(&def, nil, exprScope{column: &catalog.Column{Type: d.Base}}) {
			follow = append(follow, func() error {
				catalog.Track(im, d)
				im.Assign(func() { d.Default = def })
				o.resyncDomainHeapAfterAlter(im, name, db)
				return nil
			})
		}
		value := tableScope("CHECK", "", domainValueColumn(o.ctx, d.Base))
		for i, ck := range d.Checks {
			if !c.text(&ck.Expr, value) {
				continue
			}
			follow = append(follow, func() error {
				catalog.Track(im, d)
				changed := slices.Clone(d.Checks)
				changed[i].Expr = ck.Expr
				im.Assign(func() { d.Checks = changed })
				o.resyncDomainConstraintRow(im, name, ck.Name, db)
				return nil
			})
		}
	}
	rs := routineRegistry(o.ctx)
	if rs == nil {
		return follow
	}
	for _, fn := range rs.List() {
		if fn.DBOid != db {
			continue
		}
		defaults, body, changed := slices.Clone(fn.ArgDefaults), fn.Body, false
		for i := range defaults {
			changed = c.text(&defaults[i], exprScope{}) || changed
		}
		if (fn.BeginAtomic || fn.IsReturnForm) && c.mayHave(body) {
			body = c.literals(body).body(fn)
		}
		if changed || body != fn.Body {
			follow = append(follow, func() error {
				wasDefaults, wasBody := fn.ArgDefaults, fn.Body
				recordCatalogUndo(o.ctx, func() { rs.SetTexts(fn, wasDefaults, wasBody) })
				rs.SetTexts(fn, defaults, body)
				return syncRoutineToCatalogHeap(o.ctx, fn)
			})
		}
	}
	return follow
}

func (o *ddlOp) indexLabels(im *catalog.InMemory, c *enumLabelChange, t *catalog.Table, idx *catalog.Index) func() error {
	scope := exprScope{tables: []*catalog.Table{t}, aliases: []string{""}}
	exprs, texts, changed := slices.Clone(idx.ColExprs), slices.Clone(idx.ColExprStrings), false
	for i, e := range exprs {
		if e == nil {
			continue
		}
		own := *e
		if c.expr(&own, nil, scope) {
			exprs[i], changed = &own, true
			if i < len(texts) {
				texts[i] = defaultExprToSQL(own)
			}
		}
	}
	pred, predText := idx.Predicate, idx.PredicateString
	if c.expr(&pred, nil, scope) {
		predText, changed = defaultExprToSQL(pred), true
	}
	if !changed {
		return nil
	}
	return func() error {
		catalog.Track(im, idx)
		idx.ColExprs, idx.ColExprStrings, idx.Predicate, idx.PredicateString = exprs, texts, pred, predText
		return rewriteIndexCatalogRows(o.ctx, idx)
	}
}

func (o *ddlOp) tableLabels(im *catalog.InMemory, c *enumLabelChange, t *catalog.Table) (follow []func() error) {
	add := func(change func() error) {
		follow = append(follow, func() error {
			catalog.Track(im, t)
			return change()
		})
	}
	scope := exprScope{tables: []*catalog.Table{t}, aliases: []string{""}}
	if c.mayHave(t.ViewDef) {
		if def, query, ok := c.literals(t.ViewDef).view(o.planCatalog()); ok {
			add(func() error {
				if t.ViewDef = def; t.View != nil { // a materialized view has only the text
					t.View = query
				}
				return rewriteTableCatalogRows(o.ctx, t)
			})
		}
	}
	columns, checks, named, keys := slices.Clone(t.Columns), slices.Clone(t.CheckConstraints), slices.Clone(t.NamedChecks), slices.Clone(t.PartitionKeyExprs)
	changed := false
	for i := range columns {
		column := columns[i]
		changed = c.expr(&columns[i].DefaultExpr, nil, exprScope{column: &column}) || changed
		changed = c.text(&columns[i].GeneratedExpr, scope) || changed
	}
	for i := range checks {
		changed = c.text(&checks[i], scope) || changed
	}
	for i := range named {
		changed = c.text(&named[i].Expr, scope) || changed
	}
	for i := range keys {
		changed = c.expr(&keys[i], nil, scope) || changed
	}
	if changed {
		add(func() error {
			t.Columns, t.CheckConstraints, t.NamedChecks, t.PartitionKeyExprs = columns, checks, named, keys
			return rewriteTableCatalogRows(o.ctx, t)
		})
	}
	for i, p := range t.Policies {
		using := c.expr(&p.Using, &p.UsingSQL, scope)
		if !c.expr(&p.WithCheck, &p.WithCheckSQL, scope) && !using {
			continue
		}
		add(func() error {
			t.Policies = slices.Clone(t.Policies)
			t.Policies[i] = p
			if err := stampPolicyRow(o.ctx, p.OID); err != nil {
				return err
			}
			return writePolicyRow(o.ctx, t, &t.Policies[i])
		})
	}
	triggers, changed := slices.Clone(t.Triggers), false
	rows := exprScope{tables: []*catalog.Table{t, t}, aliases: []string{"new", "old"}}
	for i := range triggers {
		changed = c.expr(&triggers[i].WhenExpr, &triggers[i].WhenSQL, rows) || changed
	}
	if changed {
		add(func() error {
			t.Triggers = triggers
			return replaceTriggerRows(o.ctx, t)
		})
	}
	for i, rule := range t.Rules {
		if !c.rule(t, &rule) {
			continue
		}
		add(func() error {
			rules := slices.Clone(t.Rules)
			rules[i] = rule
			return o.replaceRules(t, rules, rule.OID)
		})
	}
	return follow
}

func (c *enumLabelChange) rule(t *catalog.Table, rule *catalog.RuleInfo) bool {
	if rule.Tree {
		return false
	}
	changed := false
	if c.mayHave(rule.Qual) {
		r := c.literals(rule.Qual)
		if e, err := parser.ParseExpr(r.sql); err == nil {
			p := tableExprPrinter(c.ctx, t, false)
			p.literal, p.column = r.noteOID, func(ref *parser.ColumnRef) (uint32, int32, string, bool) { return tableColumn(c.ctx, t, ref) }
			_, _ = p.analyze(e)
		}
		if sql, ok := r.result(); ok {
			rule.Qual, changed = sql, true
		}
	}
	if !c.mayHave(rule.Action) {
		return changed
	}
	r := c.literals(rule.Action)
	actions, _ := parser.RuleActions(r.sql)
	for _, stmt := range actions {
		if !isAnalyzed(stmt) {
			continue
		}
		if bound, whole, err := bindRuleRows(ctxPlanCatalog(c.ctx), t, rule.Event, stmt, false); err == nil && !whole {
			r.statement(bound, ctxPlanCatalog(c.ctx))
		}
	}
	sql, ok := r.result()
	if ok {
		rule.Action = sql
	}
	return changed || ok
}

