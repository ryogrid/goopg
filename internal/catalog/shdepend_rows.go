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
// event triggers, the owners of languages, large objects and the grants of role membership.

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
	shdepClassPgLanguage     = 2612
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
// object.
func (c *InMemory) SharedDependencies() []SharedDependency {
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
	items := func(list []ACLItem) (members []uint32) {
		for _, it := range list {
			members = append(members, it.Grantee, it.Grantor)
		}
		return members
	}
	held := func(d SharedDependency) []uint32 {
		return items(c.objectACLs[ACLKey{d.DB, d.Obj, int16(d.Sub)}])
	}
	owned := func(d SharedDependency, owner uint32) {
		owner = cmp.Or(owner, BootstrapSuperuserOID)
		d.Role, d.Type = owner, 'o'
		add(d)
		acl(d, owner, held(d))
	}

	columns := map[ACLKey][]int16{}
	for k := range c.objectACLs {
		if k.Col != 0 {
			columns[ACLKey{DB: k.DB, OID: k.OID}] = append(columns[ACLKey{DB: k.DB, OID: k.OID}], k.Col)
		}
	}
	relations := map[uint32]bool{}
	for db, n := range c.namespaces {
		if n == nil {
			continue
		}
		for _, t := range n.tables {
			if t == nil {
				continue
			}
			relations[t.OID] = true
			owner := t.OwnerOID()
			d := SharedDependency{DB: db, Class: shdepClassPgClass, Obj: t.OID}
			owned(d, owner)
			for _, k := range columns[ACLKey{DB: db, OID: t.OID}] {
				d.Sub = int32(k)
				acl(d, owner, held(d))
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
			acl(d, d.Role, held(d))
		}
	}
	inDB := func(class, db, oid, owner uint32) {
		owned(SharedDependency{DB: NamespaceDBOid(db), Class: class, Obj: oid}, owner)
	}
	for _, r := range routines {
		inDB(shdepClassPgProc, r.DBOid, r.OID, r.Owner)
	}
	for _, a := range aggregates {
		inDB(shdepClassPgProc, a.DBOid, a.OID, a.Owner)
	}
	for k := range c.objectACLs { // of the functions and languages that every database has
		if k.Col != 0 || k.DB == 0 {
			continue
		}
		if name, _, isLang := c.languageByOIDLocked(k.DB, k.OID); isLang {
			// Only the GRANTs of a language: its owner is not recorded
			// (M0150-0012a).
			d := SharedDependency{DB: k.DB, Class: shdepClassPgLanguage, Obj: k.OID, Desc: "language " + name}
			acl(d, c.languageOwnerLocked(k.DB, k.OID), held(d))
			continue
		}
		if _, isSchema := initdbACLs()[k.OID]; k.OID < FirstUserOID && !relations[k.OID] && (!isSchema || BuiltinProcHasInitACL(k.OID)) {
			inDB(shdepClassPgProc, k.DB, k.OID, 0)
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
	for _, d := range c.userTSDicts {
		inDB(shdepClassPgTSDict, d.DBOid, d.OID, d.Owner)
	}
	for _, t := range c.userTSConfigs {
		inDB(shdepClassPgTSConfig, t.DBOid, t.OID, t.Owner)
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
	// The GRANTs on the built-in tablespaces (M0150-0012b).
	for _, ts := range []struct {
		oid  uint32
		name string
	}{{DefaultTablespaceOID, "pg_default"}, {GlobalTablespaceOID, "pg_global"}} {
		d := SharedDependency{Class: shdepClassPgTablespace, Obj: ts.oid, Desc: "tablespace " + ts.name}
		acl(d, BootstrapSuperuserOID, held(d))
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
	for _, d := range c.SharedDependencies() {
		out = append(out, []string{foreignOIDText(d.DB), foreignOIDText(d.Class), foreignOIDText(d.Obj), strconv.Itoa(int(d.Sub)),
			strconv.Itoa(shdepClassPgAuthID), foreignOIDText(d.Role), string(d.Type)})
	}
	return out
}

func (c *InMemory) languageOwnerLocked(db, oid uint32) uint32 {
	for _, l := range c.userLanguages {
		if l.DBOid == db && l.OID == oid {
			return l.Owner
		}
	}
	return BootstrapSuperuserOID
}
