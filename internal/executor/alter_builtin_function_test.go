package executor

import (
	"testing"

	"github.com/goopg/goopg/internal/catalog"
)

// TestAlterBuiltinFunctionOwner pins M0110-0001b: ALTER FUNCTION … OWNER TO
// on a built-in function changes its pg_proc.proowner in the current
// database (AlterObjectOwner_internal), where goopg used to look only in the
// user routine registry and fail 42883 — 002_pg_dump runs
// `ALTER FUNCTION pg_stat_reset OWNER TO regress_dump_test_role`. Without an
// argument list an overloaded name is 42725, as LookupFuncName raises.
func TestAlterBuiltinFunctionOwner(t *testing.T) {
	ctx, cleanup := newFSMFixture(t)
	defer cleanup()
	im := ctx.Catalog.(*catalog.InMemory)
	im.RegisterRole("regress_dump_test_role")
	roleOID, _ := im.RoleOID("regress_dump_test_role")
	if err := runDDL(t, ctx, "ALTER FUNCTION pg_stat_reset OWNER TO regress_dump_test_role"); err != nil {
		t.Fatalf("ALTER FUNCTION pg_stat_reset OWNER TO: %v", err)
	}
	db := catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)
	if got := im.BuiltinProcOwners(db)[2274]; got != roleOID {
		t.Fatalf("pg_stat_reset owner = %d, want %d", got, roleOID)
	}
	if got := im.BuiltinProcOwners(16500)[2274]; got != 0 {
		t.Fatalf("another database's pg_stat_reset was re-owned: %d", got)
	}
	err := runDDL(t, ctx, "ALTER FUNCTION abs OWNER TO regress_dump_test_role")
	if ee, ok := err.(*ExecError); !ok || ee.Code != "42725" {
		t.Fatalf("ambiguous built-in: got %v, want 42725", err)
	}
	if err := runDDL(t, ctx, "ALTER FUNCTION abs(integer) OWNER TO regress_dump_test_role"); err != nil {
		t.Fatalf("ALTER FUNCTION abs(integer) OWNER TO: %v", err)
	}
	err = runDDL(t, ctx, "ALTER FUNCTION no_such_builtin OWNER TO regress_dump_test_role")
	if ee, ok := err.(*ExecError); !ok || ee.Code != "42883" {
		t.Fatalf("unknown function: got %v, want 42883", err)
	}
}
