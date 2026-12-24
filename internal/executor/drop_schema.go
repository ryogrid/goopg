package executor

import (
	"fmt"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// DROP SCHEMA: RemoveObjects (dropcmds.c) with the dependencies of a schema.

// dropSchemas is DROP SCHEMA without CASCADE: it drops only empty schemas.
func (o *ddlOp) dropSchemas(s *parser.DropCompatStmt) error {
	d, err := o.foreignDDL()
	if err != nil {
		return err
	}
	var roots []*dropObject
	for _, n := range s.Names {
		name := n.Name
		if n.Schema != "" {
			name = n.Schema + "." + n.Name
		}
		if !d.im.SchemaExists(name, d.dbOid) {
			if !s.IfExists {
				return &ExecError{Code: "3F000", Pos: s.Pos(), Message: fmt.Sprintf("schema %q does not exist", name)}
			}
			o.ctx.AddNotice(fmt.Sprintf("schema %q does not exist, skipping", name))
			continue
		}
		oid := d.im.SchemaOID(name, d.dbOid)
		if !slices.ContainsFunc(roots, func(r *dropObject) bool { return r.oid == oid }) {
			roots = append(roots, d.dropSchemaObject(o, name, oid, s.Behavior))
		}
	}
	return o.performDeletions(roots, s.Behavior)
}

// dropSchemaObject is a schema with everything in it.
func (d *foreignDDL) dropSchemaObject(o *ddlOp, name string, oid uint32, behavior parser.DropBehavior) *dropObject {
	return &dropObject{class: describeClassNamespace, oid: oid, desc: "schema " + name,
		deps: func() (out []*dropObject) {
			for _, e := range d.im.ListExtensions(d.ctx.CurrentDatabase) {
				if e.NamespaceOID == oid {
					out = append(out, d.dropExtensionObject(o, e, behavior))
				}
			}
			for _, m := range d.schemaMembers(name, oid) {
				obj := d.memberDropObject(o, m, behavior)
				// DefineOpClass: a class goes with its family.
				obj.auto = m.addr.Class == pgOpclassRelOID && slices.ContainsFunc(d.im.ListUserOperatorClasses(), func(c *catalog.UserOperatorClass) bool {
					return c.OID == obj.oid && c.FamilyOID >= catalog.FirstUserOID
				})
				out = append(out, obj)
			}
			for _, st := range d.im.AllStatistics() {
				if cmpOrPublic(st.Schema) == name {
					out = append(out, d.dropStatisticsObject(st))
				}
			}
			return out
		},
		drop: func() error { return d.removeSchema(name, oid) }}
}

// removeSchema removes the schema itself.
func (d *foreignDDL) removeSchema(name string, oid uint32) error {
	if d.ctx.Pool != nil {
		// Before the schema is unregistered: that forgets where its row is.
		if err := deleteSchemaCatalogHeapRow(d.ctx, d.im, name); err != nil {
			return fmt.Errorf("drop-schema catalog heap: %w", err)
		}
	}
	for _, acl := range d.im.DefaultACLs(d.ctx.CurrentDatabaseOid) {
		if acl.SchemaOID == oid {
			if err := storeDefaultACL(d.ctx, d.im, acl, true); err != nil {
				return err
			}
		}
	}
	d.ctx.Catalog.UnregisterSchema(name, d.dbOid)
	return nil
}

// schemaMembers are the objects of a schema but its extensions and statistics
// objects.
func (d *foreignDDL) schemaMembers(name string, oid uint32) (out []*memberObject) {
	add := func(m *memberObject) {
		if m != nil && m.schema == name {
			out = append(out, m)
		}
	}
	here := func(dbOid uint32) bool { return catalog.NamespaceDBOid(dbOid) == d.dbOid }
	for _, t := range d.im.UserRelations(d.dbOid) {
		if !t.Temp {
			add(d.tableMember(t))
		}
	}
	if rs := routineRegistry(d.ctx); rs != nil {
		for _, r := range rs.List() {
			if r.DBOid == d.dbOid && rs.LookupByOID(r.OID) != nil {
				add(d.routineMember(r))
			}
		}
	}
	for _, a := range d.im.ListUserAggregates() {
		// They have no database: those of public in other ones count too.
		if a.NamespaceOIDOrDefault() == oid {
			add(d.aggregateMember(a))
		}
	}
	for _, t := range d.im.AllDomains() {
		if t.TempOwner == "" && here(t.DBOid) {
			add(d.typeMember("domain", t.Name, t.NamespaceOID, t.Owner, t.OID, t.ArrayOID))
		}
	}
	for _, t := range d.im.AllEnums() {
		if t.TempOwner == "" && here(t.DBOid) {
			add(d.typeMember("type", t.Name, t.NamespaceOID, t.Owner, t.OID, t.ArrayOID))
		}
	}
	for _, t := range d.im.AllCompositeTypes() {
		if t.TempOwner == "" && here(t.DBOid) {
			add(d.typeMember("type", t.Name, t.NamespaceOID, t.Owner, t.OID, t.ArrayOID))
		}
	}
	for _, t := range d.im.ListRangeTypes() {
		if t.TempOwner == "" && here(t.DBOid) {
			add(d.typeMember("type", t.Name, t.NamespaceOID, t.Owner, t.OID, t.ArrayOID, t.MultirangeOID, t.MultirangeArrayOID))
		}
	}
	for _, op := range d.im.ListUserOperators(d.dbOid) {
		add(d.operatorMember(op.OID))
	}
	for _, kind := range memberKindOfClass {
		for _, m := range d.matchingMembers(kind, func(string, uint32, uint32) bool { return true }) {
			add(m)
		}
	}
	for _, c := range d.im.ListUserCollationsForDBOid(d.dbOid) {
		add(d.textSearchMember("collation", pgCollationRelOID, c.OID, c.Name, c.NamespaceOID, c.Owner))
	}
	for _, c := range d.im.ListUserConversionsForDBOid(d.dbOid) {
		add(d.textSearchMember("conversion", pgConversionRelOID, c.OID, c.Name, c.NamespaceOID, c.Owner))
	}
	return out
}

func (d *foreignDDL) dropStatisticsObject(st *catalog.StatisticsObject) *dropObject {
	return &dropObject{class: pgStatisticExtRelOID, oid: st.OID,
		desc: "statistics object " + dropCascadeObjectName(parser.ObjectName{Schema: st.Schema, Name: st.Name}, d.ctx),
		drop: func() error { return dropStatisticsObject(d.ctx, d.im, st) }}
}
