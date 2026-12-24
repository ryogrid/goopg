package executor

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// The dependencies that PostgreSQL records for the functions and relations in
// a stored expression (recordDependencyOnExpr). goopg finds them in the
// expressions, by the OIDs of their names; see catalog.StoredName.

// expressionNames reports whether an expression, given as a parse tree or as
// text, names the object oid.
func expressionNames(oid uint32, expr any) bool {
	if sql, ok := expr.(string); ok {
		if strings.HasPrefix(sql, "{") || strings.HasPrefix(sql, "(") && (strings.Contains(sql, ":funcid ") || strings.Contains(sql, ":opno ")) { // written by a PostgreSQL server
			return strings.Contains(sql, fmt.Sprintf(":funcid %d ", oid)) || strings.Contains(sql, fmt.Sprintf(":opno %d ", oid))
		}
		if !strings.Contains(sql, storedNameText) {
			return false
		}
		e, err := parser.ParseExpr(sql)
		if err != nil {
			return false
		}
		expr = &e
	}
	return slices.ContainsFunc(parser.NameRefs(expr), func(r parser.NameRef) bool {
		schema := r.Schema
		if r.Kind == parser.RegclassRef {
			schema, _, _ = splitRegQualifiedName(r.Name)
		}
		got, ok := catalog.StoredOID(schema)
		return ok && got == oid
	})
}

// storedUses are the objects with an expression that names the function or
// relation oid, besides views.
func (d *foreignDDL) storedUses(o *ddlOp, oid uint32) (out []*dropObject) {
	return d.expressionUses(o, oid, func(expr any) bool { return expressionNames(oid, expr) })
}

// expressionUses are the objects, without the table except, with an expression
// for which uses is true; it gets the parse tree or the text.
func (d *foreignDDL) expressionUses(o *ddlOp, except uint32, uses func(any) bool) (out []*dropObject) {
	for _, tbl := range d.im.UserTableHandles(d.dbOid) {
		if tbl.OID != except {
			out = append(out, d.tableUses(o, tbl, uses)...)
		}
	}
	for _, dom := range d.im.AllDomains() {
		if found, ok := d.im.LookupDomain(d.im.DomainQualifiedName(dom), d.ctx.CurrentDatabaseOid); !ok || found != dom {
			continue
		}
		if uses(&dom.Default) {
			out = append(out, d.dropDomain(o, dom))
		}
		for _, c := range dom.Checks {
			if uses(c.Expr) {
				out = append(out, &dropObject{class: pgConstraintRelOID, oid: c.OID, desc: "constraint " + c.Name,
					drop: func() error { return d.dropDomainCheck(dom, c.Name, c.OID) }})
			}
		}
	}
	return out
}

// SearchPathDependents names the views, functions and stored expressions of a
// database in which a relation or function has no schema: they were made by a
// version that did not store what the name means (see catalog.StoredName), so
// that the search_path of the reader decides.
func SearchPathDependents(cat *catalog.InMemory, dbOid uint32) []string {
	ctx := &Context{Catalog: cat, CurrentDatabaseOid: dbOid}
	d := &foreignDDL{ctx: ctx, im: cat, dbOid: catalog.NamespaceDBOid(dbOid)}
	relations, functions := map[string]bool{}, map[string]bool{}
	users := cat.UserRelations(d.dbOid)
	for _, t := range users {
		relations[t.Name] = true
	}
	var routines []*catalog.Routine
	if rs := cat.Routines(); rs != nil {
		for _, r := range rs.List() {
			if r.DBOid == d.dbOid {
				routines, functions[r.Name] = append(routines, r), true
			}
		}
	}
	unresolved := func(expr any) bool {
		if sql, ok := expr.(string); ok {
			e, err := parser.ParseExpr(sql)
			if sql == "" || err != nil {
				return false
			}
			expr = &e
		}
		return slices.ContainsFunc(parser.NameRefs(expr), func(r parser.NameRef) bool {
			switch schema, name := r.Schema, r.Name; r.Kind {
			case parser.RegclassRef:
				schema, name, _ = splitRegQualifiedName(r.Name)
				return schema == "" && relations[name]
			case parser.RelationRef:
				return schema == "" && relations[name]
			case parser.FunctionRef, parser.TableFunctionRef:
				return schema == "" && functions[name]
			}
			return false
		})
	}
	var out []string
	slices.SortFunc(users, func(a, b *catalog.Table) int { return cmp.Compare(a.OID, b.OID) })
	for _, v := range users {
		if v.View != nil && unresolved(v.View) {
			out = append(out, relationDependencyDesc(shownTable(ctx, v)))
		}
	}
	for _, r := range routines {
		if slices.ContainsFunc(r.ArgDefaults, func(e string) bool { return unresolved(e) }) {
			out = append(out, "function "+d.visibleRoutine(r))
		}
	}
	for _, use := range d.expressionUses(&ddlOp{ctx: ctx}, 0, unresolved) {
		out = append(out, use.desc)
	}
	return out
}

func (d *foreignDDL) tableUses(o *ddlOp, tbl *catalog.Table, uses func(any) bool) (out []*dropObject) {
	defer func() {
		for _, use := range out {
			use.table = tbl
		}
	}()
	of := func(what string) string { return what + relationDependencyDesc(shownTable(d.ctx, tbl)) }
	for i, c := range tbl.Columns {
		switch {
		case c.Dropped:
		case c.GeneratedExpr != "" && uses(c.GeneratedExpr):
			out = append(out, &dropObject{class: depClassClass, oid: tbl.OID, sub: i + 1, table: tbl, desc: of("column " + c.Name + " of "),
				drop: func() error {
					return o.dropColumn(tbl, parser.AlterTableAction{Kind: parser.AlterTableDropColumn, ColumnName: c.Name, Behavior: parser.DropCascade}, false, true)
				}})
		case uses(&c.DefaultExpr) || uses(c.StoredExpr):
			out = append(out, &dropObject{class: pgAttrdefRelOID, oid: tbl.OID, sub: -i - 1, table: tbl, desc: of("default value for column " + c.Name + " of "),
				drop: func() error { return dropColumnDefault(d.ctx, tbl, c.Name) }})
		}
	}
	for _, c := range tbl.NamedChecks {
		if uses(c.Expr) || uses(c.StoredExpr) {
			out = append(out, &dropObject{class: pgConstraintRelOID, oid: c.OID, table: tbl, desc: of("constraint " + c.Name + " on "),
				drop: func() error { return dropTableCheck(d.ctx, tbl, c.OID) }})
		}
	}
	for _, idx := range d.im.IndexesOnTable(tbl, d.dbOid) {
		used := uses(&idx.Predicate) || uses(idx.PredicateString) || uses(idx.StoredExprs) || uses(idx.StoredPredicate)
		for _, e := range idx.ColExprs {
			used = used || e != nil && uses(e)
		}
		switch {
		case !used:
		case idx.IsExclusion:
			out = append(out, &dropObject{class: pgConstraintRelOID, oid: idx.OID, table: tbl, desc: of("constraint " + idx.Name + " on "),
				drop: func() error {
					if err := o.dropTableIndex(idx); err != nil {
						return err
					}
					return o.syncConstraintCatalogRow(tbl)
				}})
		default:
			out = append(out, &dropObject{class: depClassClass, oid: idx.OID, table: tbl,
				desc: "index " + dropCascadeObjectName(parser.ObjectName{Schema: tbl.Schema, Name: idx.Name}, d.ctx),
				drop: func() error { return o.dropTableIndex(idx) }})
		}
	}
	for i := range tbl.Triggers {
		t := tbl.Triggers[i]
		if uses(&t.WhenExpr) || uses(t.StoredWhen) {
			out = append(out, d.dropTriggerObject(tbl, t))
		}
	}
	for _, p := range tbl.Policies {
		if uses(&p.Using) || uses(&p.WithCheck) {
			out = append(out, d.dropPolicyObject(tbl, p))
		}
	}
	if slices.ContainsFunc(tbl.PartitionKeyExprs, func(e parser.Expr) bool { return uses(&e) }) {
		out = append(out, d.dropTableObject(o, tbl))
	}
	for _, st := range d.im.StatisticsObjectsForTable(tbl.OID) {
		if uses(st.StoredExprs) || slices.ContainsFunc(st.Exprs, func(e string) bool { return uses(e) }) {
			out = append(out, &dropObject{class: pgStatisticExtRelOID, oid: st.OID, table: tbl,
				desc: "statistics object " + dropCascadeObjectName(parser.ObjectName{Schema: st.Schema, Name: st.Name}, d.ctx),
				drop: func() error { return dropStatisticsObject(d.ctx, d.im, st) }})
		}
	}
	return out
}

// shownTable is tbl with the name that a message has.
func shownTable(ctx *Context, tbl *catalog.Table) *catalog.Table {
	named := *tbl
	named.Name = dropCascadeObjectName(parser.ObjectName{Schema: tbl.Schema, Name: tbl.Name}, ctx)
	return &named
}

func (d *foreignDDL) dropPolicyObject(tbl *catalog.Table, p catalog.PolicyInfo) *dropObject {
	return &dropObject{class: pgPolicyRelOID, oid: p.OID, table: tbl,
		desc: "policy " + p.Name + " on " + relationDependencyDesc(shownTable(d.ctx, tbl)),
		drop: func() error { return dropPolicy(d.ctx, tbl, p.OID) }}
}

// policyUsesColumn: without the column, the policy cannot be resolved.
func policyUsesColumn(ctx *Context, tbl *catalog.Table, p catalog.PolicyInfo, at int) bool {
	hidden := *tbl
	hidden.Columns = slices.Clone(tbl.Columns)
	if at >= 0 {
		hidden.Columns[at].Name = catalog.LaterColumn(at+1, 0)
	}
	for _, e := range []parser.Expr{p.Using, p.WithCheck} {
		if e == nil {
			continue
		}
		_, err := optimizer.ResolveExprOver(e, storedPlanCatalog(ctx), "", []*catalog.Table{&hidden}, []string{""})
		var pe *optimizer.PlanError
		if errors.As(err, &pe) && pe.Code == "42703" {
			return true
		}
	}
	return false
}

// policySubqueryUsesColumn: the same for a policy of the table on, with a
// subquery over tbl.
func policySubqueryUsesColumn(ctx *Context, on *catalog.Table, p catalog.PolicyInfo, tbl *catalog.Table, at int) bool {
	if !changePolicyAliases(&p, tbl.OID, columnChange{kind: 'h', at: at, columns: tbl.Columns}) {
		return false
	}
	return policyUsesColumn(ctx, on, p, -1)
}

func dropColumnDefault(ctx *Context, tbl *catalog.Table, column string) error {
	i := columnNumber(tbl, column)
	if i < 0 {
		return nil // went with something else
	}
	cols := tbl.Columns
	recordCatalogUndo(ctx, func() { tbl.Columns = cols })
	tbl.Columns = slices.Clone(cols)
	tbl.Columns[i].DefaultExpr, tbl.Columns[i].StoredExpr = nil, ""
	return rewriteTableCatalogRows(ctx, tbl)
}

func dropTableCheck(ctx *Context, tbl *catalog.Table, oid uint32) error {
	i := slices.IndexFunc(tbl.NamedChecks, func(c catalog.NamedCheckConstraint) bool { return c.OID == oid })
	if i < 0 {
		return nil
	}
	checks, named := tbl.CheckConstraints, tbl.NamedChecks
	recordCatalogUndo(ctx, func() { tbl.CheckConstraints, tbl.NamedChecks = checks, named })
	tbl.NamedChecks = slices.Delete(slices.Clone(named), i, i+1)
	if i < len(checks) {
		tbl.CheckConstraints = slices.Delete(slices.Clone(checks), i, i+1)
	}
	return rewriteTableCatalogRows(ctx, tbl)
}

func dropPolicy(ctx *Context, tbl *catalog.Table, oid uint32) error {
	was := tbl.Policies
	recordCatalogUndo(ctx, func() { tbl.Policies = was })
	tbl.Policies = slices.DeleteFunc(slices.Clone(was), func(p catalog.PolicyInfo) bool { return p.OID == oid })
	return stampPolicyRow(ctx, oid)
}

func (d *foreignDDL) dropDomainCheck(dom *catalog.Domain, name string, oid uint32) error {
	if err := d.im.DropDomainConstraint(d.im.DomainQualifiedName(dom), name, true, d.ctx.CurrentDatabaseOid); err != nil {
		return err
	}
	if !catalogHeapSyncAvailable(d.ctx) {
		return nil
	}
	if err := d.ctx.MaterializeWriterXID(); err != nil {
		return err
	}
	deleteConstraintRowByOID(d.ctx, oid, d.ctx.Tx.XID)
	mirrorConstraintCatalogFiles(d.ctx)
	return nil
}

// dropDomain is a domain with what DROP DOMAIN finds that depends on it.
func (d *foreignDDL) dropDomain(o *ddlOp, dom *catalog.Domain) *dropObject {
	named := func(name string) string {
		return dropCascadeObjectName(parser.ObjectName{Schema: d.im.SchemaNameForOID(dom.NamespaceOID), Name: name}, d.ctx)
	}
	root := &dropObject{class: depClassType, oid: dom.OID, desc: "type " + named(dom.Name),
		drop: func() error { o.dropDomainObject(d.im, dom); return nil }}
	objects := map[*typeDepNode]*dropObject{}
	below := map[*dropObject][]*dropObject{}
	for _, c := range dom.Checks {
		below[root] = append(below[root], &dropObject{class: pgConstraintRelOID, oid: c.OID, desc: "constraint " + c.Name, auto: true})
	}
	targets := typeDependentObjects(d.ctx, dom.Name, dom.OID, dom.ArrayOID)
	for _, t := range targets {
		n := t.node
		obj := &dropObject{class: n.classID, oid: n.oid, sub: n.subID, desc: n.desc, auto: n.internal,
			drop: func() error { return o.dropTypeDependent(d.im, n) }}
		obj.deps = func() []*dropObject { return below[obj] }
		objects[n] = obj
	}
	for _, t := range targets {
		on := objects[t.dependee]
		if on == nil {
			on = root
		}
		below[on] = append(below[on], objects[t.node])
	}
	root.deps = func() []*dropObject { return below[root] }
	return root
}

// dropStoredUses is performDeletions for the expressions that name rel, which
// the caller drops.
func (o *ddlOp) dropStoredUses(rel *catalog.Table, kind string, behavior parser.DropBehavior) error {
	d, err := o.foreignDDL()
	if err != nil {
		return nil // the catalog has no stored expressions
	}
	root := &dropObject{class: depClassClass, oid: rel.OID,
		desc: kind + " " + dropCascadeObjectName(parser.ObjectName{Schema: rel.Schema, Name: rel.Name}, o.ctx),
		deps: func() []*dropObject { return d.storedUses(o, rel.OID) }}
	return o.performDeletions([]*dropObject{root}, behavior)
}
