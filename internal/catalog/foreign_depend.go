package catalog

import (
	"fmt"
	"sort"
	"strings"
)

// Dependencies of foreign-data wrappers, servers, user mappings and foreign
// tables: the rows CreateForeignDataWrapper, CreateForeignServer,
// CreateUserMapping and CreateForeignTable (foreigncmds.c) record in pg_depend
// and pg_shdepend, rendered from the registries.

const (
	depClassPgProc          = 1255
	depClassPgForeignServer = 1417
	depClassPgUserMapping   = 1418
	depClassPgFdw           = 2328
)

// foreignDependRowsLocked builds the pg_depend rows of one database. Caller
// holds c.mu.
func (c *InMemory) foreignDependRowsLocked(dbOid uint32) [][]string {
	type dep struct{ class, obj, refClass, refObj uint32 }
	var deps []dep
	add := func(class, obj, refClass, refObj uint32) {
		// Nothing depends on a pinned object, and an entry whose other end is
		// gone has nothing to depend on.
		if refObj >= firstUnpinnedObjectID {
			deps = append(deps, dep{class, obj, refClass, refObj})
		}
	}
	server := func(name string) uint32 {
		if s := c.foreignServers[foreignServerKey(dbOid, name)]; s != nil {
			return s.OID
		}
		return 0
	}
	for _, f := range c.fdws {
		if f.DBOid == dbOid {
			add(depClassPgFdw, f.OID, depClassPgProc, f.HandlerOID)
			add(depClassPgFdw, f.OID, depClassPgProc, f.ValidatorOID)
		}
	}
	for _, s := range c.foreignServers {
		if s.DBOid != dbOid {
			continue
		}
		if f := c.fdws[fdwKey(dbOid, s.FdwName)]; f != nil {
			add(depClassPgForeignServer, s.OID, depClassPgFdw, f.OID)
		}
	}
	for _, m := range c.userMappings {
		if m.DBOid == dbOid {
			add(depClassPgUserMapping, m.OID, depClassPgForeignServer, server(m.SrvName))
		}
	}
	for _, t := range c.ns(dbOid).tables {
		if t.ForeignServerName != "" {
			add(shdepClassPgClass, t.OID, depClassPgForeignServer, server(t.ForeignServerName))
		}
	}
	sort.Slice(deps, func(i, j int) bool {
		if deps[i].obj != deps[j].obj {
			return deps[i].obj < deps[j].obj
		}
		return deps[i].refObj < deps[j].refObj
	})
	rows := make([][]string, len(deps))
	for i, d := range deps {
		rows[i] = []string{foreignOIDText(d.class), foreignOIDText(d.obj), "0",
			foreignOIDText(d.refClass), foreignOIDText(d.refObj), "0", "n"}
	}
	return rows
}

// foreignShDep is one pg_shdepend row of a wrapper, server, user mapping or
// extension.
type foreignShDep struct {
	db, class, obj, role uint32
	depType              string // "o" or "a"
	desc                 string
}

// foreignShDepsLocked builds them for every database. Caller holds c.mu.
func (c *InMemory) foreignShDepsLocked() []foreignShDep {
	var out []foreignShDep
	add := func(db, class, obj, owner uint32, desc string) {
		if owner >= firstUnpinnedObjectID {
			out = append(out, foreignShDep{db, class, obj, owner, "o", desc})
		}
		// updateAclDependencies: every role of the ACL but the owner.
		roles := map[uint32]bool{owner: true}
		grantors := c.tableACLGrantor[obj]
		for grantee := range c.tableACLs[obj] {
			for _, name := range []string{grantee, grantors[grantee]} {
				if role, ok := c.roleOIDLocked(name); ok && role >= firstUnpinnedObjectID && !roles[role] {
					roles[role] = true
					out = append(out, foreignShDep{db, class, obj, role, "a", desc})
				}
			}
		}
	}
	for _, f := range c.fdws {
		add(f.DBOid, depClassPgFdw, f.OID, foreignOwner(f.Owner), "foreign-data wrapper "+f.Name)
	}
	for _, s := range c.foreignServers {
		add(s.DBOid, depClassPgForeignServer, s.OID, foreignOwner(s.Owner), "server "+s.Name)
	}
	for _, e := range c.extensions {
		add(NamespaceDBOid(c.databaseOid[e.Database]), classPgExtension, e.OID, foreignOwner(e.Owner), "extension "+e.Name)
	}
	for _, m := range c.userMappings {
		if m.UserOID >= firstUnpinnedObjectID {
			user, _ := c.roleNameForOIDLocked(m.UserOID)
			out = append(out, foreignShDep{m.DBOid, depClassPgUserMapping, m.OID, m.UserOID, "o",
				fmt.Sprintf("user mapping for %s on server %s", user, m.SrvName)})
		}
	}
	return out
}

// RoleDropDependencyDescriptions is the DETAIL checkSharedDependencies
// (pg_shdepend.c) gives DROP ROLE, a line for each object that role owns or
// has privileges on, in the order of shared_dependency_comparator. Covered are
// tables, databases, foreign-data wrappers, servers, user mappings and the
// built-in functions whose ACL goopg keeps; the
// other kinds are not tracked by role (M0134-0118). Foreign objects of
// databases other than dbOid are only counted, as PostgreSQL cannot name them.
func (c *InMemory) RoleDropDependencyDescriptions(roleName string, dbOid ...uint32) []string {
	role := strings.ToLower(strings.TrimSpace(roleName))
	if role == "" || role == aclOwnerRole {
		return nil
	}
	type dep struct {
		oid  uint32
		desc string
	}
	var acls, deps []dep
	remote := map[uint32]int{}
	c.mu.RLock()
	for oid, byRole := range c.tableACLs {
		// A privilege's value is its grant option; its presence is the grant.
		if len(byRole[role]) > 0 {
			acls = append(acls, dep{oid: oid})
		}
	}
	dbNameByOid := make(map[uint32]string, len(c.databaseOid))
	for name, oid := range c.databaseOid {
		dbNameByOid[oid] = name
	}
	if roleOID, ok := c.roleOIDLocked(role); ok {
		for _, d := range c.foreignShDepsLocked() {
			switch {
			case d.role != roleOID:
			case d.db != resolveDBOid(dbOid):
				remote[d.db]++
			case d.depType == "a":
				deps = append(deps, dep{d.obj, "privileges for " + d.desc})
			default:
				deps = append(deps, dep{d.obj, "owner of " + d.desc})
			}
		}
	}
	c.mu.RUnlock()
	for _, a := range acls {
		if t, _, ok := c.LookupTableByOIDAllDBs(a.oid); ok {
			deps = append(deps, dep{a.oid, "privileges for " + relationKindWord(t) + t.Name})
		} else if name, ok := dbNameByOid[a.oid]; ok {
			deps = append(deps, dep{a.oid, "privileges for database " + name})
		} else if BuiltinProcHasInitACL(a.oid) {
			sig, _ := RegprocedureName(a.oid, nil)
			deps = append(deps, dep{a.oid, "privileges for function " + sig})
		}
	}
	for _, t := range c.AllTables() {
		if strings.EqualFold(t.Owner, roleName) {
			deps = append(deps, dep{t.OID, "owner of " + relationKindWord(t) + t.Name})
		}
	}
	// "a" sorts before "o", and so does "privileges" when put last.
	sort.Slice(deps, func(i, j int) bool {
		if deps[i].oid != deps[j].oid {
			return deps[i].oid < deps[j].oid
		}
		return deps[i].desc > deps[j].desc
	})
	var descs []string
	for _, d := range deps {
		descs = append(descs, d.desc)
	}
	dbs := make([]uint32, 0, len(remote))
	for db := range remote {
		dbs = append(dbs, db)
	}
	sort.Slice(dbs, func(i, j int) bool { return dbs[i] < dbs[j] })
	for _, db := range dbs {
		name, plural := dbNameByOid[db], "s"
		if name == "" && db == DefaultDBOid {
			name = "postgres"
		}
		if remote[db] == 1 {
			plural = ""
		}
		descs = append(descs, fmt.Sprintf("%d object%s in database %s", remote[db], plural, name))
	}
	return descs
}

func relationKindWord(t *Table) string {
	if t.ForeignServerName != "" {
		return "foreign table "
	}
	return "table "
}
