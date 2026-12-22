package executor

import (
	"slices"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// TestDropOwned pins the bounded shdepDropOwned port: DROP OWNED BY drops the
// role's tables (with their policies), removes the role from the policies of
// other tables (dropping a policy left with no role), and refuses an unknown
// role and the bootstrap superuser. scripts/t/020_createdb.pl runs it.
// M0095-0004m1.
func TestDropOwned(t *testing.T) {
	ctx, _, cleanup := newDDLFixture(t)
	defer cleanup()
	im := ctx.Catalog.(*catalog.InMemory)
	im.RegisterRole("role_foobar")
	im.RegisterRole("r2")
	for _, q := range []string{
		"CREATE TABLE tab_foobar (id int)",
		"ALTER TABLE tab_foobar OWNER TO role_foobar",
		"CREATE POLICY pol_foobar ON tab_foobar FOR ALL TO role_foobar",
		"CREATE TABLE keep (id int)",
		"CREATE POLICY p_both ON keep TO role_foobar, r2",
		"CREATE POLICY p_only ON keep TO role_foobar",
	} {
		if err := runDDL(t, ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := runDDL(t, ctx, "DROP OWNED BY role_foobar"); err != nil {
		t.Fatalf("DROP OWNED: %v", err)
	}
	if _, ok := ctx.Catalog.LookupTable(parser.ObjectName{Schema: "public", Name: "tab_foobar"}); ok {
		t.Error("tab_foobar still exists")
	}
	keep, ok := ctx.Catalog.LookupTable(parser.ObjectName{Schema: "public", Name: "keep"})
	if !ok {
		t.Fatal("keep was dropped")
	}
	r2, _ := ctx.Catalog.RoleOID("r2")
	var names []string
	for _, p := range keep.Policies {
		names = append(names, p.Name)
		if p.Name == "p_both" && !slices.Equal(p.Roles, []uint32{r2}) {
			t.Errorf("p_both roles = %v, want [%d]", p.Roles, r2)
		}
	}
	if !slices.Equal(names, []string{"p_both"}) {
		t.Errorf("policies on keep = %v, want [p_both]", names)
	}
	if got := execErrCode(runDDL(t, ctx, "DROP OWNED BY nosuch")); got != "42704" {
		t.Errorf("unknown role: %q, want 42704", got)
	}
	if got := execErrCode(runDDL(t, ctx, "DROP OWNED BY postgres")); got != "2BP01" {
		t.Errorf("bootstrap superuser: %q, want 2BP01", got)
	}
}
