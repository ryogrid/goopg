package executor

import (
	"fmt"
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
//   - the tables the roles own are dropped together, as one DROP TABLE with
//     the statement's behaviour, so dependencies among them do not matter
//     (performMultipleDeletions);
//   - the roles are removed from the policies of the tables that remain, and
//     a policy left with no role is dropped (RemoveRoleFromObjectPolicy).
//
// Objects of other kinds, privilege revocation and shared objects are not
// covered yet (ledgered). M0095-0004m1.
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
	var owned []string
	droppedOIDs := map[uint32]bool{}
	for _, t := range im.AllTables(dbOid) {
		if t.View != nil || t.IsMatView || t.IsSequence || t.Owner == "" || !roleNames[strings.ToLower(t.Owner)] {
			continue
		}
		if strings.HasPrefix(t.Schema, "pg_temp") || strings.HasPrefix(t.Schema, "pg_toast") {
			continue
		}
		owned = append(owned, pgQuoteIdent(t.Schema)+"."+pgQuoteIdent(t.Name))
		droppedOIDs[t.OID] = true
	}
	if len(owned) > 0 {
		sql := "DROP TABLE " + strings.Join(owned, ", ")
		if s.Behavior == parser.DropCascade {
			sql += " CASCADE"
		}
		stmts, err := parser.Parse(sql)
		if err != nil || len(stmts) != 1 {
			return fmt.Errorf("DROP OWNED: build %q: %v", sql, err)
		}
		dt, ok := stmts[0].(*parser.DropTableStmt)
		if !ok {
			return fmt.Errorf("DROP OWNED: %q parsed as %T", sql, stmts[0])
		}
		if err := o.execDropTable(dt); err != nil {
			return err
		}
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
