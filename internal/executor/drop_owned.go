package executor

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// execDropOwned runs `DROP OWNED BY role [, …] [CASCADE | RESTRICT]`, a bounded
// port of pg_shdepend.c shdepDropOwned for the current database:
//
//   - every role must exist, and the bootstrap superuser is refused, because
//     the objects it owns are required by the database system;
//   - the objects the roles own are dropped together with the statement's
//     behaviour, so dependencies among them do not matter
//     (performMultipleDeletions);
//   - the roles' privileges on the remaining objects and on shared ones are
//     revoked (RemoveRoleFromObjectACL);
//   - the roles are removed from the policies of the tables that remain, and
//     a policy left with no role is dropped (RemoveRoleFromObjectPolicy).
//
// Kinds of object that SharedDependencies does not have are left alone.
// M0095-0004m1, P14-38.
func (o *ddlOp) execDropOwned(s *parser.DropOwnedStmt) error {
	im, ok := o.ctx.Catalog.(*catalog.InMemory)
	if !ok {
		return &ExecError{Code: "0A000", Pos: s.Pos(), Message: "DROP OWNED is not supported by this catalog"}
	}
	roleNames := map[string]bool{}
	roleOIDs := map[uint32]bool{}
	for _, r := range s.Roles {
		oid, ok := o.ctx.Catalog.RoleOID(r)
		if !ok {
			return &ExecError{Code: "42704", Pos: s.Pos(), Message: fmt.Sprintf("role %q does not exist", r)}
		}
		if int64(oid) == bootstrapSuperuserOID {
			return &ExecError{Code: "2BP01", Pos: s.Pos(),
				Message: fmt.Sprintf("cannot drop objects owned by %s because they are required by the database system", r)}
		}
		roleNames[r] = true
		roleOIDs[oid] = true
	}

	dbOid := catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid)
	d, err := o.foreignDDL()
	if err != nil {
		return err
	}
	var roots []*dropObject
	droppedOIDs := map[uint32]bool{}
	var defaults []uint32
	deps, err := sharedDependencies(o.ctx, im)
	if err != nil {
		return err
	}
	for _, dep := range deps {
		if dep.Type != 'o' || dep.DB != dbOid || !roleOIDs[dep.Role] {
			continue
		}
		switch dep.Class {
		case pgDefaultACLRelOID:
			defaults = append(defaults, dep.Obj)
			continue
		case catalog.LargeObjectRelationId:
			roots = append(roots, &dropObject{class: dep.Class, oid: dep.Obj, desc: dep.Desc, drop: func() error {
				_, err := evalLoUnlink([]Datum{NewIntDatum(int64(dep.Obj))}, o.ctx)
				return err
			}})
			continue
		case pgExtensionRelOID:
			if e, ok := im.ExtensionByOID(dep.Obj, o.ctx.CurrentDatabase); ok {
				roots = append(roots, d.dropExtensionObject(o, e, s.Behavior))
			}
			continue
		case pgUserMappingRelOID:
			for _, um := range im.ListUserMappings(dbOid) {
				if um.OID == dep.Obj {
					roots = append(roots, d.dropMappingObject(um))
				}
			}
			continue
		}
		m := d.memberByAddress(catalog.ObjectAddress{Class: dep.Class, OID: dep.Obj})
		if m == nil {
			return unsupported("DROP OWNED is not supported for object %d of catalog %d", dep.Obj, dep.Class)
		}
		if m.table != nil && strings.HasPrefix(m.table.Schema, "pg_temp") {
			continue
		}
		root := d.memberDropObject(o, m, s.Behavior)
		root.auto = false
		roots = append(roots, root)
		droppedOIDs[dep.Obj] = true
	}
	slices.SortFunc(roots, compareDropObjects)
	if err := d.revokeAll(o, slices.Collect(maps.Keys(roleOIDs))); err != nil {
		return err
	}
	for _, row := range im.DefaultACLs(dbOid) {
		if slices.Contains(defaults, row.OID) {
			if err := storeDefaultACL(o.ctx, im, row, true); err != nil {
				return err
			}
		}
	}
	if err := o.performDeletions(roots, s.Behavior); err != nil {
		return err
	}

	// Remove the roles from the policies of the remaining tables.
	for _, t := range im.AllTables(dbOid) {
		if droppedOIDs[t.OID] || len(t.Policies) == 0 {
			continue
		}
		live, ok := o.lookupTableWithSearch(parser.ObjectName{Schema: t.Schema, Name: t.Name})
		if !ok {
			continue
		}
		for i := 0; i < len(live.Policies); i++ {
			pol := live.Policies[i]
			if !slices.ContainsFunc(pol.Roles, func(r uint32) bool { return roleOIDs[r] }) {
				continue
			}
			kept := slices.DeleteFunc(slices.Clone(pol.Roles), func(r uint32) bool { return roleOIDs[r] })
			if err := stampPolicyRow(o.ctx, pol.OID); err != nil {
				return err
			}
			if len(kept) == 0 {
				live.Policies = slices.Delete(slices.Clone(live.Policies), i, i+1)
				i--
				continue
			}
			pol.Roles = kept
			policies := slices.Clone(live.Policies)
			policies[i] = pol
			live.Policies = policies
			if !catalogHeapSyncAvailable(o.ctx) {
				continue
			}
			if err := o.ctx.MaterializeWriterXID(); err != nil {
				return err
			}
			if err := writePolicyRow(o.ctx, live, &live.Policies[i]); err != nil {
				return fmt.Errorf("pg_policy %q: %w", pol.Name, err)
			}
		}
	}
	return nil
}
