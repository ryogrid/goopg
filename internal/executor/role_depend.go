package executor

import (
	"cmp"
	"fmt"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
)

// roleDependencies is the DETAIL that checkSharedDependencies gives DROP ROLE:
// a line for each object that the role owns or has privileges on, and for each
// other database the number of objects there.
func roleDependencies(ctx *Context, im *catalog.InMemory, role string) ([]string, error) {
	oid, ok := im.RoleOID(role)
	if !ok {
		return nil, nil
	}
	dbOid := catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)
	var local []catalog.SharedDependency
	var remote []uint32 // databases
	count := map[uint32]int{}
	deps, err := sharedDependencies(ctx, im)
	if err != nil {
		return nil, err
	}
	for _, d := range deps {
		switch {
		case d.Role != oid:
		case d.DB == 0 || d.DB == dbOid:
			local = append(local, d)
		default:
			if count[d.DB]++; count[d.DB] == 1 {
				remote = append(remote, d.DB)
			}
		}
	}
	slices.SortStableFunc(local, func(a, b catalog.SharedDependency) int { return cmp.Compare(a.Obj, b.Obj) })
	var lines []string
	for _, d := range local {
		desc := d.Desc
		if desc == "" {
			if desc, ok = describeObject(ctx, d.Class, d.Obj, d.Sub); !ok {
				desc = fmt.Sprintf("object %d of catalog %d", d.Obj, d.Class)
			}
		}
		lines = append(lines, map[byte]string{'o': "owner of ", 'a': "privileges for ", 'r': "target of "}[d.Type]+desc)
	}
	for _, db := range remote {
		plural := "s"
		if count[db] == 1 {
			plural = ""
		}
		lines = append(lines, fmt.Sprintf("%d object%s in database %s", count[db], plural, databaseNameOf(im, db)))
	}
	// MAX_REPORTED_DEPS
	if rest := len(lines) - 100; rest > 0 {
		plural := "s"
		if rest == 1 {
			plural = ""
		}
		lines = append(lines[:100], fmt.Sprintf("and %d other object%s (see server log for list)", rest, plural))
	}
	return lines, nil
}

// sharedDependencies is SharedDependencies with the large objects of this
// database, which only their catalog knows.
func sharedDependencies(ctx *Context, im *catalog.InMemory) ([]catalog.SharedDependency, error) {
	dbOid := catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)
	deps := im.SharedDependencies(dbOid)
	if _, err := loMetaTable(ctx); err != nil || ctx.Pool == nil {
		return deps, nil
	}
	rows, err := internalCatalogQuery(ctx, "SELECT oid, lomowner, lomacl::text FROM pg_catalog.pg_largeobject_metadata")
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		loid, owner := uint32(r[0].Int), uint32(r[1].Int)
		d := catalog.SharedDependency{DB: dbOid, Class: catalog.LargeObjectRelationId, Obj: loid, Desc: fmt.Sprintf("large object %d", loid)}
		if owner != catalog.BootstrapSuperuserOID {
			d.Role, d.Type = owner, 'o'
			deps = append(deps, d)
		}
		if r[2].IsNull() {
			continue
		}
		items, err := aclParseItems(im, r[2].StringValue())
		if err != nil {
			return nil, err
		}
		seen := map[uint32]bool{owner: true, 0: true, catalog.BootstrapSuperuserOID: true}
		for _, it := range items {
			for _, role := range []uint32{it.Grantee, it.Grantor} {
				if !seen[role] {
					seen[role] = true
					d.Role, d.Type = role, 'a'
					deps = append(deps, d)
				}
			}
		}
	}
	return deps, nil
}

func databaseNameOf(im *catalog.InMemory, dbOid uint32) string {
	for _, name := range im.ListDatabases() {
		if catalog.NamespaceDBOid(im.DatabaseOid(name)) == dbOid {
			return name
		}
	}
	return "postgres"
}
