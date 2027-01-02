package executor

import (
	"reflect"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage/lmgr"
)

// DROP SCHEMA: RemoveObjects (dropcmds.c) with every object of the schema as a
// dependent of it (pg_depend's references to pg_namespace).

func (o *ddlOp) execDropSchema(s *parser.DropCompatStmt) error {
	d, err := o.foreignDDL()
	if err != nil {
		return err
	}
	roots, err := d.schemaRoots(o, s)
	if err != nil || len(roots) == 0 {
		return err
	}
	return o.performDeletions(roots, s.Behavior)
}

func (d *foreignDDL) schemaRoots(o *ddlOp, s *parser.DropCompatStmt) ([]*dropObject, error) {
	var roots []*dropObject
	for _, n := range s.Names {
		name := n.String()
		if !d.im.SchemaExists(name, d.dbOid) {
			if s.IfExists {
				d.ctx.AddNotice("schema \"" + name + "\" does not exist, skipping")
				continue
			}
			return nil, &ExecError{Code: "3F000", Pos: s.Pos(), Message: "schema \"" + name + "\" does not exist"}
		}
		if !slices.ContainsFunc(roots, func(r *dropObject) bool { return r.desc == "schema "+pgQuoteIdent(name) }) {
			roots = append(roots, d.dropSchemaObject(o, name, s.Behavior))
		}
	}
	return roots, nil
}

func (d *foreignDDL) dropSchemaObject(o *ddlOp, name string, behavior parser.DropBehavior) *dropObject {
	oid := d.im.SchemaOID(name, d.dbOid)
	return &dropObject{class: describeClassNamespace, oid: oid, desc: "schema " + pgQuoteIdent(name),
		deps: func() []*dropObject { return d.schemaMembers(o, name, oid, behavior) },
		drop: func() error {
			if d.ctx.Pool != nil {
				if err := deleteSchemaCatalogHeapRow(d.ctx, d.im, name); err != nil {
					return err
				}
			}
			for _, acl := range d.im.DefaultACLs(d.ctx.CurrentDatabaseOid) {
				if acl.SchemaOID == oid {
					if err := storeDefaultACL(d.ctx, d.im, acl, true); err != nil {
						return err
					}
				}
			}
			follow := publicationMembers(d.ctx)
			d.im.UnregisterSchema(name, d.dbOid)
			if err := follow(); err != nil {
				return err
			}
			d.forget(describeClassNamespace, oid)
			return nil
		}}
}

// schemaMembers are the objects of the schema, except those that only go with
// another object: an index, an owned sequence, a table's row type.
func (d *foreignDDL) schemaMembers(o *ddlOp, schema string, oid uint32, behavior parser.DropBehavior) (out []*dropObject) {
	in := func(ns uint32) bool { return ns == oid || ns == 0 && schema == "public" }
	for _, e := range d.im.ListExtensions(d.ctx.CurrentDatabase) {
		if e.NamespaceOID == oid {
			out = append(out, d.dropExtensionObject(o, e, behavior))
		}
	}
	for _, t := range d.im.UserRelations(d.dbOid) {
		if cmpSchema(t.Schema) != schema || t.Temp {
			continue
		}
		if t.IsSequence {
			if st := LookupSequence(sequenceName(t), d.dbOid); st != nil && st.ownedBySome() {
				continue
			}
			out = append(out, d.dropSequenceObject(o, t))
			continue
		}
		out = append(out, d.dropTableObject(o, t))
	}
	if rs := routineRegistry(d.ctx); rs != nil {
		for _, r := range rs.List() {
			if r.DBOid == d.dbOid && cmpSchema(r.Schema) == schema {
				out = append(out, d.dropFunctionObject(o, r))
			}
		}
	}
	for _, a := range d.aggregates() {
		if in(a.NamespaceOID) {
			out = append(out, d.dropAggregateObject(o, a))
		}
	}
	for _, t := range d.userTypes() {
		if in(t.namespace) {
			out = append(out, d.dropTypeObject(o, t))
		}
	}
	for _, c := range d.im.ListUserCollationsForDBOid(d.dbOid) {
		if in(c.NamespaceOID) {
			out = append(out, d.registered(pgCollationRelOID, c.OID, "collation", schema, c.Name,
				func() bool { return d.im.DropCollation(c.Name, schema, d.dbOid) },
				func() { deleteCollationCatalogRow(d.ctx, c.OID) }))
		}
	}
	for _, c := range d.im.ListUserConversionsForDBOid(d.dbOid) {
		if in(c.NamespaceOID) {
			out = append(out, d.registered(pgConversionRelOID, c.OID, "conversion", schema, c.Name,
				func() bool { return d.im.DropConversion(c.Name, schema, d.dbOid) },
				func() { deleteConversionCatalogRow(d.ctx, c.OID) }))
		}
	}
	for _, c := range d.im.ListUserTSConfigs(d.dbOid) {
		if in(c.NamespaceOID) {
			const kind = "text search configuration"
			out = append(out, d.dropTextSearchObject(kind, d.textSearchMember(kind, pgTSConfigRelOID, c.OID, c.Name, c.NamespaceOID, c.Owner)))
		}
	}
	for _, c := range d.im.ListUserTSDictsForDBOid(d.dbOid) {
		if in(c.NamespaceOID) {
			const kind = "text search dictionary"
			out = append(out, d.dropTextSearchObject(kind, d.textSearchMember(kind, pgTSDictRelOID, c.OID, c.Name, c.NamespaceOID, c.Owner)))
		}
	}
	for _, p := range d.im.ListUserTSParsers(d.dbOid) {
		if in(p.NamespaceOID) {
			const kind = "text search parser"
			out = append(out, d.dropTSParserOrTemplate(kind, d.textSearchMember(kind, pgTSParserRelOID, p.OID, p.Name, p.NamespaceOID, 0)))
		}
	}
	for _, t := range d.im.ListUserTSTemplates(d.dbOid) {
		if in(t.NamespaceOID) {
			const kind = "text search template"
			out = append(out, d.dropTSParserOrTemplate(kind, d.textSearchMember(kind, pgTSTemplateRelOID, t.OID, t.Name, t.NamespaceOID, 0)))
		}
	}
	for _, op := range d.im.ListUserOperators(d.dbOid) {
		if in(op.NamespaceOID) {
			out = append(out, d.dropOperatorObject(o, op))
		}
	}
	for _, st := range d.im.AllStatistics(d.dbOid) {
		if cmpSchema(st.Schema) == schema {
			out = append(out, d.dropStatisticsObject(st))
		}
	}
	for _, f := range d.im.ListUserOperatorFamilies() {
		if in(f.NamespaceOID) && f.DBOid == d.dbOid {
			out = append(out, d.dropOpFamilyObject(schema, f))
		}
	}
	for _, c := range d.im.ListUserOperatorClasses() {
		if in(c.NamespaceOID) && c.DBOid == d.dbOid {
			out = append(out, d.dropOpClassObject(schema, c))
		}
	}
	return out
}

func cmpSchema(schema string) string {
	if schema == "" {
		return "public"
	}
	return schema
}

// qualified is the name as an object description shows it.
func (d *foreignDDL) qualified(schema, name string) string {
	return dropCascadeObjectName(catalog.ExplicitName(schema, name), d.ctx)
}

// registered is an object that has nothing but an entry in the catalog's
// registry and its rows.
func (d *foreignDDL) registered(class, oid uint32, kind, schema, name string, unregister func() bool, deleteRows func()) *dropObject {
	return &dropObject{class: class, oid: oid, desc: kind + " " + d.qualified(schema, name),
		drop: func() error {
			if !unregister() {
				return concurrentUpdate()
			}
			deleteRows()
			d.im.DropCompatObject(kind, name)
			d.im.DropCompatObject(kind, schema+"."+name)
			d.forget(class, oid)
			return nil
		}}
}

func (d *foreignDDL) dropStatisticsObject(st *catalog.StatisticsObject) *dropObject {
	tbl, _ := d.im.LookupTableByOID(st.TableOID, d.dbOid)
	var cols []int
	for i := 0; tbl != nil && i < len(tbl.Columns); i++ {
		if slices.Contains(st.Columns, tbl.Columns[i].Name) {
			cols = append(cols, i+1)
		}
	}
	return &dropObject{class: pgStatisticExtRelOID, oid: st.OID, table: tbl, cols: cols,
		desc: "statistics object " + d.qualified(st.Schema, st.Name),
		drop: func() error { return dropStatisticsObject(d.ctx, d.im, st) }}
}

func (d *foreignDDL) dropOperatorObject(o *ddlOp, op *catalog.UserOperator) *dropObject {
	operand := func(t string) string {
		if t == "" || strings.EqualFold(t, "none") {
			return "none"
		}
		name, isArray := depTypeRef(t)
		return dependencyTypeName(name, isArray)
	}
	return &dropObject{class: pgOperatorRelOID, oid: op.OID, desc: "operator " + regoperatorOut(op.OID, d.ctx),
		deps: func() (out []*dropObject) {
			for _, v := range d.im.UserRelations(d.dbOid) {
				if v.View != nil && viewCalls(v, op.OID) {
					out = append(out, d.dropTableObject(o, v))
				}
			}
			for _, r := range d.im.Routines().List() {
				if r.DBOid == d.dbOid && slices.ContainsFunc(r.ArgDefaults, func(e string) bool { return expressionNames(op.OID, e) }) {
					out = append(out, d.dropFunctionObject(o, r))
				}
			}
			for _, a := range d.aggregates() {
				if a.SortOp == op.OID {
					out = append(out, d.dropAggregateObject(o, a))
				}
			}
			return append(out, d.storedUses(o, op.OID)...)
		},
		drop: func() error {
			if !d.im.DropUserOperator(op.OID) {
				return concurrentUpdate()
			}
			d.im.DropCompatObject("operator", op.Name+"("+operand(op.LeftType)+","+operand(op.RightType)+")")
			deleteOperatorCatalogRow(d.ctx, op.OID)
			d.forget(pgOperatorRelOID, op.OID)
			return nil
		}}
}

func (d *foreignDDL) dropOpFamilyObject(schema string, f *catalog.UserOperatorFamily) *dropObject {
	fam := d.registered(pgOpfamilyRelOID, f.OID, "operator family", schema, f.Name,
		func() bool { return d.im.DropUserOperatorFamily(schema, f.Name, f.Method, d.dbOid) },
		func() { deleteOpclassOrFamily(d.ctx, pgOpfamilyRelOID, f.OID) })
	fam.desc += d.accessMethod(f.Method)
	fam.deps = func() (out []*dropObject) {
		for _, c := range d.im.ListUserOperatorClasses() {
			if c.FamilyOID == f.OID {
				out = append(out, d.dropOpClassObject(cmpSchema(d.im.SchemaNameForOID(c.NamespaceOID)), c))
			}
		}
		return out
	}
	return fam
}

// dropOpClassObject goes unreported: the class depends on its family
// automatically.
func (d *foreignDDL) dropOpClassObject(schema string, c *catalog.UserOperatorClass) *dropObject {
	class := d.registered(pgOpclassRelOID, c.OID, "operator class", schema, c.Name,
		func() bool { return d.im.DropUserOperatorClass(schema, c.Name, c.Method, d.dbOid) },
		func() {
			d.im.RemoveOpClass(c.Name)
			deleteOpclassOrFamily(d.ctx, pgOpclassRelOID, c.OID)
		})
	class.desc += d.accessMethod(c.Method)
	class.auto = true
	return class
}

func (d *foreignDDL) accessMethod(oid uint32) string {
	for _, am := range d.im.ListAccessMethods() {
		if am.OID == oid {
			return " for access method " + am.Name
		}
	}
	name, _ := catalog.AccessMethodNameByOID(oid)
	return " for access method " + name
}

// aggregates are those of the current database.
func (d *foreignDDL) aggregates() []*catalog.UserAggregate { return d.im.ListUserAggregates(d.dbOid) }

func (d *foreignDDL) dropAggregateObject(o *ddlOp, a *catalog.UserAggregate) *dropObject {
	desc := d.aggregateSignature(a)
	args := desc[strings.LastIndexByte(desc, '('):]
	return &dropObject{class: depClassProc, oid: a.OID,
		desc: "function " + d.qualified(cmpSchema(d.im.SchemaNameForOID(a.NamespaceOID)), a.Name) + args,
		deps: func() (out []*dropObject) {
			for _, f := range functionsDependingOnRoutineOID(d.im, a.OID) {
				out = append(out, d.dropFunctionObject(o, f))
			}
			for _, v := range d.im.UserRelations(d.dbOid) {
				if v.View != nil && viewCalls(v, a.OID) {
					out = append(out, d.dropTableObject(o, v))
				}
			}
			return out
		},
		drop: func() error {
			if !d.im.DropUserAggregate(a.OID) {
				return concurrentUpdate()
			}
			deleteAggregateCatalogRows(d.ctx, a.OID)
			d.forget(depClassProc, a.OID)
			return nil
		}}
}

// userType is a type of its own, unlike a table's row type.
type userType struct {
	oid, arrayOID, namespace uint32
	name                     string
	domain                   *catalog.Domain
	base                     *catalog.BaseType
	multirange               *userType // of a range type
	multirangeOf             uint32
}

func rangeUserType(r *catalog.RangeType) userType {
	return userType{oid: r.OID, arrayOID: r.ArrayOID, namespace: r.NamespaceOID, name: r.Name,
		multirange: &userType{oid: r.MultirangeOID, arrayOID: r.MultirangeArrayOID, namespace: r.MultirangeNamespaceOID, name: r.MultirangeName}}
}

func (d *foreignDDL) userTypes() (out []userType) {
	for _, e := range d.im.AllEnums() {
		if e.TempOwner == "" && e.DBOid == d.dbOid {
			out = append(out, userType{oid: e.OID, arrayOID: e.ArrayOID, namespace: e.NamespaceOID, name: e.Name})
		}
	}
	for _, c := range d.im.AllCompositeTypes() {
		if d.im.ByBareTypeName().LookupCompositeType(c.Name, d.dbOid) == c {
			out = append(out, userType{oid: c.OID, arrayOID: c.ArrayOID, namespace: c.NamespaceOID, name: c.Name, base: c.Base})
		}
	}
	for _, r := range d.im.ListRangeTypes() {
		if have, ok := d.im.ByBareTypeName().LookupRangeType(r.Name, d.dbOid); ok && have == r {
			out = append(out, rangeUserType(r))
		}
	}
	for _, m := range d.im.AllDomains() {
		if have, ok := d.im.LookupDomain(d.im.DomainQualifiedName(m), d.dbOid); ok && have == m {
			out = append(out, userType{oid: m.OID, arrayOID: m.ArrayOID, namespace: m.EffectiveTypeNamespace(), name: m.Name, domain: m})
		}
	}
	return out
}

func (d *foreignDDL) dropTypeObject(o *ddlOp, t userType) *dropObject {
	desc := "type " + formatTypeWithTypmod(d.ctx, t.oid, -1)
	return &dropObject{class: depClassType, oid: t.oid, desc: desc,
		deps: func() []*dropObject {
			out := d.typeDependents(o, t, desc)
			if t.domain != nil {
				for _, c := range t.domain.Checks {
					out = append(out, &dropObject{class: pgConstraintRelOID, oid: c.OID, desc: "constraint " + c.Name, auto: true})
				}
			}
			return out
		},
		drop: func() error {
			if t.domain != nil {
				o.dropDomainObject(d.im, t.domain)
			} else if !o.dropTypeByName(d.im, t.name, true) {
				return concurrentUpdate()
			}
			d.forget(depClassType, t.oid)
			return nil
		}}
}

// typeDependents turns what typeDependentObjects finds directly below the type
// or its array type into objects.
func (d *foreignDDL) typeDependents(o *ddlOp, t userType, desc string) (out []*dropObject) {
	array := &dropObject{class: depClassType, oid: t.arrayOID, desc: desc + "[]", auto: true}
	var ofArray []*dropObject
	for _, target := range typeDependentObjects(d.ctx, spelledUserType(d.im, t.namespace, t.name), t.oid, t.arrayOID) {
		if target.dependee.oid != t.oid && target.dependee.oid != t.arrayOID {
			continue
		}
		obj := d.typeDependent(o, target.node)
		switch {
		case obj == nil:
		case target.dependee.oid == t.oid:
			out = append(out, obj)
		default:
			ofArray = append(ofArray, obj)
		}
	}
	out = append(out, d.expressionsOfType(o, t)...)
	if len(ofArray) > 0 {
		array.deps = func() []*dropObject { return ofArray }
		out = append(out, array)
	}
	for _, r := range d.im.ListRangeTypes() {
		if r.SubtypeOID == t.oid && r.DBOid == d.dbOid {
			out = append(out, d.dropTypeObject(o, rangeUserType(r)))
		}
	}
	if m := t.multirange; m != nil {
		name := "type " + formatTypeWithTypmod(d.ctx, m.oid, -1)
		out = append(out, &dropObject{class: depClassType, oid: m.oid, desc: name, auto: true,
			deps: func() []*dropObject { return d.typeDependents(o, *m, name) }})
	}
	return out
}

func (d *foreignDDL) typeDependent(o *ddlOp, n *typeDepNode) *dropObject {
	switch n.kind {
	case "function":
		return d.dropFunctionObject(o, n.routine)
	case "aggregate":
		return d.dropAggregateObject(o, n.agg)
	case "table":
		return d.dropTableObject(o, n.table)
	case "domain":
		return d.dropTypeObject(o, domainType(n.domain))
	case "cast":
		return d.dropCastObject(n.cast)
	case "column":
		return d.dropColumnObject(o, n.table, n.subID-1)
	case "attribute":
		return &dropObject{class: depClassClass, oid: n.oid, sub: n.subID, ofType: n.comp.OID,
			desc: "column " + n.column + " of composite type " + d.qualified(cmpSchema(d.im.SchemaNameForOID(n.comp.NamespaceOID)), n.comp.Name),
			drop: func() error {
				if d.im.ByBareTypeName().LookupCompositeType(n.comp.Name, d.dbOid) != n.comp {
					return nil // went with its type
				}
				return o.dropCompositeAttribute(d.im, n.comp, n.column)
			}}
	}
	return nil
}

func domainType(d *catalog.Domain) userType {
	return userType{oid: d.OID, arrayOID: d.ArrayOID, namespace: d.EffectiveTypeNamespace(), name: d.Name, domain: d}
}

// expressionsOfType are the objects with a stored expression that names the
// type, such as 'a'::mood.
func (d *foreignDDL) expressionsOfType(o *ddlOp, t userType) (out []*dropObject) {
	if t.name == "" {
		return nil
	}
	schema := cmpSchema(d.im.SchemaNameForOID(t.namespace))
	r := typeRenamer{old: t.name, byName: true}
	names := func(name string, row uint32) bool {
		if row != 0 {
			return row == t.oid
		}
		written, _, qualified := strings.Cut(name, ".")
		return r.is(name) && (!qualified || strings.Trim(written, `"`) == schema)
	}
	uses := func(expr any) bool {
		sql, ok := expr.(string)
		if !ok {
			return anyTypeName(reflect.ValueOf(expr), names)
		}
		if !r.mayName(strings.ToLower(sql)) {
			return false
		}
		e, err := parser.ParseExpr(sql)
		return err == nil && anyTypeName(reflect.ValueOf(&e), names)
	}
	for _, v := range d.im.UserRelations(d.dbOid) {
		if v.View != nil && uses(v.View) {
			out = append(out, d.dropTableObject(o, v))
		}
	}
	for _, f := range d.im.Routines().List() {
		if f.DBOid == d.dbOid && slices.ContainsFunc(f.ArgDefaults, func(e string) bool { return uses(e) }) {
			out = append(out, d.dropFunctionObject(o, f))
		}
	}
	return append(out, d.expressionUses(o, 0, uses)...)
}

// dropColumnObject is column at of tbl with what uses it. A table partitioned
// by the column goes as a whole.
func (d *foreignDDL) dropColumnObject(o *ddlOp, tbl *catalog.Table, at int) *dropObject {
	name := tbl.Columns[at].Name
	if o.partitionKeyUsesColumn(tbl, name) {
		return d.dropTableObject(o, tbl)
	}
	if tbl.View != nil || tbl.IsMatView {
		// The rule of the view needs the type too, or something that does.
		view := d.dropTableObject(o, tbl)
		return &dropObject{class: depClassClass, oid: tbl.OID, sub: at + 1, table: tbl, desc: view.desc, drop: view.drop, deps: view.deps}
	}
	return &dropObject{class: depClassClass, oid: tbl.OID, sub: at + 1, table: tbl,
		desc: "column " + name + " of " + relationDependencyDesc(shownTable(d.ctx, tbl)),
		deps: func() []*dropObject { return d.columnUsers(o, tbl, at) },
		drop: func() error {
			return o.dropColumn(tbl, parser.AlterTableAction{Kind: parser.AlterTableDropColumn, ColumnName: name, Behavior: parser.DropCascade}, false, true)
		}}
}

// dropSequenceObject is a sequence with the defaults and functions that use it.
func (d *foreignDDL) dropSequenceObject(o *ddlOp, seq *catalog.Table) *dropObject {
	return &dropObject{class: depClassClass, oid: seq.OID, desc: "sequence " + d.qualified(seq.Schema, seq.Name), table: seq,
		deps: func() (out []*dropObject) {
			for _, def := range append(sequenceDefaults(d.ctx, seq), serialDefaults(d.ctx, seq)...) {
				out = append(out, d.dropDefaultObject(o, def.table, def.column))
			}
			out = append(out, d.storedUses(o, seq.OID)...)
			for _, r := range functionsDependingOnSequence(d.im, d.dbOid, seq.Name, seq.Schema) {
				if r.DBOid == d.dbOid {
					out = append(out, d.dropFunctionObject(o, r))
				}
			}
			return out
		},
		drop: func() error {
			name := sequenceName(seq)
			saveSequences(d.ctx, false, d.dbOid, name)
			DropSequence(name, d.dbOid)
			o.dropOwnedSequenceRelation(name)
			d.forget(depClassClass, seq.OID)
			return nil
		}}
}

func (d *foreignDDL) dropDefaultObject(o *ddlOp, tbl *catalog.Table, column string) *dropObject {
	at := tableColumnIndex(tbl, column)
	return &dropObject{class: pgAttrdefRelOID, oid: tbl.OID, sub: at + 1, table: tbl,
		desc: "default value for column " + pgQuoteIdent(column) + " of " + d.relationDesc(tbl),
		drop: func() error {
			if tableColumnIndex(tbl, column) < 0 {
				return nil // the column went before it
			}
			return o.setColumnDefault(tbl, column, nil, false)
		}}
}

func (d *foreignDDL) relationDesc(tbl *catalog.Table) string {
	named := *tbl
	named.Name = d.qualified(tbl.Schema, tbl.Name)
	return relationDependencyDesc(&named)
}

// referencingKeys are the foreign keys of other tables that refer to tbl.
func (d *foreignDDL) referencingKeys(o *ddlOp, tbl *catalog.Table) (out []*dropObject) {
	for t := tbl; t != nil; {
		for _, ref := range d.im.FindFKsReferencingTable(t) {
			if ref.Child.OID != tbl.OID {
				out = append(out, d.dropForeignKeyObject(o, ref))
			}
		}
		// A key that refers to a partitioned table refers to its partitions.
		parent := t.PartitionParentOID
		if t = nil; parent != 0 {
			t, _ = d.im.LookupTableByOID(parent, d.dbOid)
		}
	}
	return out
}

func (d *foreignDDL) dropForeignKeyObject(o *ddlOp, ref catalog.FKRef) *dropObject {
	child, fk := ref.Child, ref.FK
	return &dropObject{class: pgConstraintRelOID, oid: fk.OID, table: child,
		desc: "constraint " + pgQuoteIdent(fk.Name) + " on " + d.relationDesc(child),
		auto: child.PartitionParentOID != 0,
		drop: func() error {
			if !slices.ContainsFunc(child.ForeignKeys, func(f catalog.ForeignKey) bool { return f.OID == fk.OID }) {
				return nil // it went with its column
			}
			if err := d.ctx.acquireDDLLockTxn(d.ctx.Catalog.RelFileNode(child), lmgr.AccessExclusiveLock); err != nil {
				return err
			}
			return o.execAlterTableDropConstraint(child, parser.AlterTableAction{Kind: parser.AlterTableDropConstraint, ConstraintName: fk.Name}, true)
		}}
}
