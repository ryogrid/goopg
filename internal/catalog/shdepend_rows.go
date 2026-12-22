package catalog

import (
	"sort"
	"strconv"
)

// pg_shdepend rows derived from the live catalog (M0095-0004m3).
//
// PostgreSQL stores pg_shdepend as a real shared heap that every owner change
// (recordDependencyOnOwner / changeDependencyOnOwner), policy creation
// (CreatePolicy → recordSharedDependencyOn SHARED_DEPENDENCY_POLICY) and
// CREATE DATABASE (copyTemplateDependencies) maintains (catalog/pg_shdepend.c).
// goopg keeps owners and policy roles on the catalog objects themselves
// (Table.Owner, PolicyInfo.Roles, tableNamespace.schemaOwners), and a database
// created from a template already inherits those fields with its copied
// catalog. Rendering the view from that state therefore yields what PG's
// heap holds for these classes, including the template copy, with nothing
// separate to keep in sync — the same choice goopg makes for pg_class.
//
// Covered: 'o' rows for relations (classid pg_class 1259) and schemas
// (pg_namespace 2615) whose owner is not pinned, and 'r' rows for every
// non-PUBLIC, non-pinned role of a policy (pg_policy 3256), and the 'o' and 'a'
// rows of foreign-data wrappers, servers and user mappings. The rows carry
// dbid = the database's oid. Other dependent classes (types, functions, ACL
// 'a' entries, shared objects with dbid 0) are not rendered yet — see the
// deferral ledger row for M0095-0004m3.

const (
	shdepClassPgClass     = 1259 // RelationRelationId
	shdepClassPgNamespace = 2615 // NamespaceRelationId
	shdepClassPgPolicy    = 3256 // PolicyRelationId
	shdepClassPgAuthID    = 1260 // AuthIdRelationId
	// firstUnpinnedObjectID is FirstUnpinnedObjectId (access/transam.h):
	// shdepAddDependency records nothing for a referenced role below it (the
	// bootstrap superuser and the predefined pg_* roles are pinned).
	firstUnpinnedObjectID = 12000
)

// PGShdependRows builds the pg_shdepend row-set (dbid, classid, objid,
// objsubid, refclassid, refobjid, deptype) across every database whose
// catalog is loaded, ordered by database, then dependent object.
func (c *InMemory) PGShdependRows() [][]string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	dbs := make([]uint32, 0, len(c.namespaces))
	for db := range c.namespaces {
		dbs = append(dbs, db)
	}
	sort.Slice(dbs, func(i, j int) bool { return dbs[i] < dbs[j] })

	type dep struct {
		classID, objID uint32
		refObjID       uint32
		depType        string
	}
	foreign := c.foreignShDepsLocked()
	var out [][]string
	for _, db := range dbs {
		n := c.namespaces[db]
		if n == nil {
			continue
		}
		var deps []dep
		addRole := func(classID, objID, role uint32, depType string) {
			if role < firstUnpinnedObjectID {
				return
			}
			deps = append(deps, dep{classID, objID, role, depType})
		}
		for _, tbl := range n.tables {
			if tbl == nil || tbl.Virtual || tbl.OID == 0 {
				continue
			}
			if tbl.Owner != "" {
				if role, ok := c.roleOIDLocked(tbl.Owner); ok {
					addRole(shdepClassPgClass, tbl.OID, role, "o")
				}
			}
			for _, pol := range tbl.Policies {
				if pol.OID == 0 {
					continue
				}
				for _, role := range pol.Roles {
					addRole(shdepClassPgPolicy, pol.OID, role, "r")
				}
			}
		}
		for name, owner := range n.schemaOwners {
			oid, ok := n.schemas[name]
			if !ok {
				oid, ok = c.schemas[name] // a bootstrap schema (public) given a new owner
			}
			if ok {
				addRole(shdepClassPgNamespace, oid, owner, "o")
			}
		}
		for _, d := range foreign {
			if d.db == db {
				addRole(d.class, d.obj, d.role, d.depType)
			}
		}
		sort.Slice(deps, func(i, j int) bool {
			a, b := deps[i], deps[j]
			if a.classID != b.classID {
				return a.classID < b.classID
			}
			if a.objID != b.objID {
				return a.objID < b.objID
			}
			return a.refObjID < b.refObjID
		})
		dbid := strconv.FormatUint(uint64(db), 10)
		for _, d := range deps {
			out = append(out, []string{
				dbid,
				strconv.FormatUint(uint64(d.classID), 10),
				strconv.FormatUint(uint64(d.objID), 10),
				"0",
				strconv.Itoa(shdepClassPgAuthID),
				strconv.FormatUint(uint64(d.refObjID), 10),
				d.depType,
			})
		}
	}
	return out
}
