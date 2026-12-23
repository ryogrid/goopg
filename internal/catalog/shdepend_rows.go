package catalog

import (
	"cmp"
	"slices"
	"strconv"
)

// The rows of pg_shdepend, derived from the live catalog.
//
// PostgreSQL keeps them in a shared heap (catalog/pg_shdepend.c). goopg keeps
// owners, privileges and the roles of policies with the objects, and derives
// the rows for pg_shdepend, DROP ROLE and DROP OWNED. M0095-0004m3, P14-38.
//
// Not covered: collations, conversions, statistics objects, publications,
// event triggers, languages, large objects and the grants of role membership.

const (
	shdepClassPgClass        = 1259 // RelationRelationId
	shdepClassPgNamespace    = 2615 // NamespaceRelationId
	shdepClassPgPolicy       = 3256 // PolicyRelationId
	shdepClassPgAuthID       = 1260 // AuthIdRelationId
	shdepClassPgDatabase     = 1262 // DatabaseRelationId
	shdepClassPgDefaultACL   = 826
	shdepClassPgParameterACL = 6243
	shdepClassPgTablespace   = 1213
	shdepClassPgProc         = 1255
	shdepClassPgType         = 1247
	shdepClassPgOperator     = 2617
	shdepClassPgOpclass      = 2616
	shdepClassPgOpfamily     = 2753
	shdepClassPgTSDict       = 3600
	shdepClassPgTSConfig     = 3602
	// firstUnpinnedObjectID is FirstUnpinnedObjectId (access/transam.h):
	// shdepAddDependency records nothing for a referenced role below it (the
	// bootstrap superuser and the predefined pg_* roles are pinned).
	firstUnpinnedObjectID = 12000
)

// SharedDependency is a row of pg_shdepend about a role.
type SharedDependency struct {
	DB         uint32 // 0 for a shared object
	Class, Obj uint32
	Sub        int32
	Role       uint32
	Type       byte   // 'o', 'a' or 'r'
	Desc       string // getObjectDescription of an object that has the same name everywhere
}

// SharedDependencies returns the rows of all databases by database, class and
// object. Aggregates, which goopg does not tell apart by database, count as
// objects of dbOid, and so do the privileges on schema public.
func (c *InMemory) SharedDependencies(dbOid uint32) []SharedDependency {
	routines := c.Routines().List()
	aggregates := c.ListUserAggregates()
	c.mu.RLock()
	defer c.mu.RUnlock()
	var out []SharedDependency
	add := func(d SharedDependency) {
		if d.Role >= firstUnpinnedObjectID {
			out = append(out, d)
		}
	}
	// updateAclDependencies: every role of the ACL but the owner.
	acl := func(d SharedDependency, owner uint32, members []uint32) {
		slices.Sort(members)
		d.Type = 'a'
		for _, d.Role = range slices.Compact(members) {
			if d.Role != owner {
				add(d)
			}
		}
	}
	named := func(privs map[string]map[string]bool, grantors map[string]string) (members []uint32) {
		for grantee, granted := range privs {
			if len(granted) == 0 {
				continue
			}
			for _, name := range []string{grantee, grantors[grantee]} {
				if oid, ok := c.roleOIDLocked(name); ok {
					members = append(members, oid)
				}
			}
		}
		return members
	}
	object := func(oid uint32) (members []uint32) {
		exact, ok := c.aclItems[oid]
		if !ok {
			return named(c.tableACLs[oid], c.tableACLGrantor[oid])
		}
		for _, it := range exact {
			for _, name := range []string{it.grantee, it.grantor} {
				if role, found := c.roleOIDLocked(name); found && name != "" {
					members = append(members, role)
				}
			}
		}
		return members
	}
	owned := func(d SharedDependency, owner uint32) {
		owner = cmp.Or(owner, BootstrapSuperuserOID)
		d.Role, d.Type = owner, 'o'
		add(d)
		acl(d, owner, object(d.Obj))
	}
	items := func(list []ACLItem) (members []uint32) {
		for _, it := range list {
			members = append(members, it.Grantee, it.Grantor)
		}
		return members
	}

	columns := map[uint32][]attrACLKey{}
	for k := range c.attrACLs {
		columns[k.relOID] = append(columns[k.relOID], k)
	}
	for db, n := range c.namespaces {
		if n == nil {
			continue
		}
		for _, t := range n.tables {
			if t == nil || t.OID < FirstUserOID {
				continue
			}
			owner, _ := c.roleOIDLocked(t.Owner)
			d := SharedDependency{DB: db, Class: shdepClassPgClass, Obj: t.OID}
			owned(d, owner)
			for _, k := range columns[t.OID] {
				d.Sub = int32(k.attNum)
				acl(d, owner, named(c.attrACLs[k], c.attrACLGrantor[k]))
			}
			for _, pol := range t.Policies {
				for _, role := range pol.Roles {
					add(SharedDependency{DB: db, Class: shdepClassPgPolicy, Obj: pol.OID, Role: role, Type: 'r'})
				}
			}
		}
		for name, oid := range n.schemas {
			owned(SharedDependency{DB: db, Class: shdepClassPgNamespace, Obj: oid, Desc: "schema " + name}, n.schemaOwners[name])
		}
		for name, oid := range c.schemas {
			d := SharedDependency{DB: db, Class: shdepClassPgNamespace, Obj: oid, Desc: "schema " + name, Role: n.schemaOwners[name], Type: 'o'}
			if n.hiddenBootstrap[name] {
				continue
			}
			add(d)
			if db == dbOid { // the databases share one ACL of it
				acl(d, d.Role, object(oid))
			}
		}
	}
	inDB := func(class, db, oid, owner uint32) {
		owned(SharedDependency{DB: NamespaceDBOid(db), Class: class, Obj: oid}, owner)
	}
	for _, r := range routines {
		inDB(shdepClassPgProc, r.DBOid, r.OID, r.Owner)
	}
	for _, a := range aggregates {
		inDB(shdepClassPgProc, dbOid, a.OID, a.Owner)
	}
	for oid := range c.tableACLs {
		if BuiltinProcHasInitACL(oid) {
			inDB(shdepClassPgProc, DefaultDBOid, oid, 0)
		}
	}
	for _, t := range c.enumTypes {
		inDB(shdepClassPgType, t.DBOid, t.OID, t.Owner)
	}
	for _, t := range c.domains {
		inDB(shdepClassPgType, t.DBOid, t.OID, t.Owner)
	}
	for _, t := range c.compositeTypes {
		inDB(shdepClassPgType, t.DBOid, t.OID, t.Owner)
	}
	for _, t := range c.rangeTypes {
		inDB(shdepClassPgType, t.DBOid, t.OID, t.Owner)
	}
	for _, d := range c.defaultACLs {
		dep := SharedDependency{DB: NamespaceDBOid(d.DBOid), Class: shdepClassPgDefaultACL, Obj: d.OID, Role: d.RoleOID, Type: 'o', Desc: c.defaultACLDescLocked(d)}
		add(dep)
		acl(dep, d.RoleOID, items(d.Items))
	}
	for _, p := range c.parameterACLs {
		acl(SharedDependency{Class: shdepClassPgParameterACL, Obj: p.OID, Desc: "parameter " + p.Name}, BootstrapSuperuserOID, items(p.Items))
	}
	for name, oid := range c.databaseOIDsLocked() {
		owned(SharedDependency{Class: shdepClassPgDatabase, Obj: oid, Desc: "database " + name}, c.databaseOwner[name])
	}
	for name, ts := range c.tablespaces {
		owner, _ := c.roleOIDLocked(ts.owner)
		owned(SharedDependency{Class: shdepClassPgTablespace, Obj: ts.oid, Desc: "tablespace " + name}, owner)
	}
	for _, d := range c.foreignShDepsLocked() {
		add(SharedDependency{DB: d.db, Class: d.class, Obj: d.obj, Role: d.role, Type: d.depType[0], Desc: d.desc})
	}
	slices.SortFunc(out, func(a, b SharedDependency) int {
		return cmp.Or(cmp.Compare(a.DB, b.DB), cmp.Compare(a.Class, b.Class), cmp.Compare(a.Obj, b.Obj),
			cmp.Compare(a.Sub, b.Sub), cmp.Compare(a.Role, b.Role), cmp.Compare(a.Type, b.Type))
	})
	return out
}

// defaultACLDescLocked is getObjectDescription for a pg_default_acl row.
func (c *InMemory) defaultACLDescLocked(d DefaultACL) string {
	objects := map[byte]string{DefaultACLObjTypeRelation: "relations", DefaultACLObjTypeSequence: "sequences", DefaultACLObjTypeFunction: "functions",
		DefaultACLObjTypeType: "types", DefaultACLObjTypeNamespace: "schemas", DefaultACLObjTypeLargeObject: "large objects"}[d.ObjType]
	role := aclOwnerRole
	if d.RoleOID != BootstrapSuperuserOID {
		role, _ = c.roleNameForOIDLocked(d.RoleOID)
	}
	desc := "default privileges on new " + objects + " belonging to role " + role
	if d.SchemaOID != 0 {
		desc += " in schema " + c.schemaNameForOIDLocked(d.SchemaOID)
	}
	return desc
}

// PGShdependRows is pg_shdepend: dbid, classid, objid, objsubid, refclassid,
// refobjid, deptype.
func (c *InMemory) PGShdependRows() [][]string {
	var out [][]string
	for _, d := range c.SharedDependencies(DefaultDBOid) {
		out = append(out, []string{foreignOIDText(d.DB), foreignOIDText(d.Class), foreignOIDText(d.Obj), strconv.Itoa(int(d.Sub)),
			strconv.Itoa(shdepClassPgAuthID), foreignOIDText(d.Role), string(d.Type)})
	}
	return out
}
