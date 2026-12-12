package executor

import (
	"errors"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
)

// subPrivFixture: subscription s owned by sub_owner, whose privileges
// sub_member inherits; sub_dummy is unrelated.
func subPrivFixture(t *testing.T) (*Context, *catalog.InMemory, map[string]uint32, func(role, sql string) error) {
	t.Helper()
	ctx, cat, cleanup := newDDLFixture(t)
	t.Cleanup(cleanup)
	im := cat.(*catalog.InMemory)
	oids := map[string]uint32{}
	for _, r := range []string{"sub_owner", "sub_member", "sub_dummy", "sub_creator"} {
		im.RegisterRole(r)
		oids[r], _ = im.RoleOID(r)
	}
	im.GrantRoleMembership(oids["sub_owner"], oids["sub_member"], catalog.BootstrapSuperuserOID, nil, nil, nil)
	ctx.CurrentDatabase = "postgres"
	ctx.PubSub = catalog.NewPubSub()
	if _, err := ctx.PubSub.CreateSubscriptionAsOwner("s", "host=h password=x", []string{"p"}, "s", false, oids["sub_owner"]); err != nil {
		t.Fatal(err)
	}
	return ctx, im, oids, func(role, sql string) error {
		ctx.NonSuperuserRole = role
		defer func() { ctx.NonSuperuserRole = "" }()
		return runDDL(t, ctx, sql)
	}
}

func wantSubError(t *testing.T, what string, err error, code, msg string) {
	t.Helper()
	var ee *ExecError
	if !errors.As(err, &ee) || ee.Code != code || ee.Message != msg {
		t.Errorf("%s: %v, want %s %q", what, err, code, msg)
	}
}

// TestSubscriptionNeedsOwnership: every ALTER SUBSCRIPTION form and DROP are
// refused to a role without the owner's privileges, before anything else is
// checked and with nothing changed, and allowed to a member of the owner.
// M0149-0116.
func TestSubscriptionNeedsOwnership(t *testing.T) {
	ctx, cat, _, as := subPrivFixture(t)
	const notOwner = "must be owner of subscription s"
	before, _ := ctx.PubSub.LookupSubscription("s")
	want := *before
	stmts := []string{
		"ALTER SUBSCRIPTION s ENABLE",
		"ALTER SUBSCRIPTION s DISABLE",
		"ALTER SUBSCRIPTION s SET (binary = true)",
		"ALTER SUBSCRIPTION s SET (nosuch = true)",
		"ALTER SUBSCRIPTION s SET (slot_name = NONE)",
		"ALTER SUBSCRIPTION s SET (password_required = false)",
		"ALTER SUBSCRIPTION s SKIP (lsn = '0/12345')",
		"ALTER SUBSCRIPTION s SET PUBLICATION q WITH (refresh = false)",
		"ALTER SUBSCRIPTION s ADD PUBLICATION q WITH (refresh = false)",
		"ALTER SUBSCRIPTION s DROP PUBLICATION p WITH (refresh = false)",
		"ALTER SUBSCRIPTION s REFRESH PUBLICATION",
		"ALTER SUBSCRIPTION s CONNECTION 'host=evil'",
		"ALTER SUBSCRIPTION s OWNER TO sub_dummy",
		"DROP SUBSCRIPTION s",
	}
	for _, q := range stmts {
		wantSubError(t, q, as("sub_dummy", q), "42501", notOwner)
	}
	ctx.Catalog = catalog.WithSearchPath(cat, nil)
	for _, q := range stmts {
		wantSubError(t, "wrapped catalog: "+q, as("sub_dummy", q), "42501", notOwner)
	}
	ctx.Catalog = cat
	after, ok := ctx.PubSub.LookupSubscription("s")
	if !ok || after.Owner != want.Owner || after.Enabled || after.Binary || after.SkipLSN != 0 ||
		after.PasswordNotRequired || after.Conninfo != want.Conninfo || len(after.Publications) != 1 || after.SlotName != "s" {
		t.Fatalf("a refused command changed the subscription: %+v (found %v)", after, ok)
	}
	// A dropped role does not become the bootstrap superuser.
	wantSubError(t, "dropped role", as("ghost", "DROP SUBSCRIPTION s"), "42704", `role "ghost" was concurrently dropped`)

	for _, q := range []string{
		"ALTER SUBSCRIPTION s SET (binary = true)",
		"ALTER SUBSCRIPTION s ADD PUBLICATION q WITH (refresh = false)",
		"ALTER SUBSCRIPTION s ENABLE",
		"ALTER SUBSCRIPTION s DISABLE",
		"ALTER SUBSCRIPTION s SET (slot_name = NONE)",
		"DROP SUBSCRIPTION s",
	} {
		if err := as("sub_member", q); err != nil {
			t.Errorf("sub_member: %s: %v", q, err)
		}
	}
}

// TestAlterSubscriptionOwnerPermission: OWNER TO also needs SET ROLE to the
// new owner and CREATE on the database. M0149-0116.
func TestAlterSubscriptionOwnerPermission(t *testing.T) {
	ctx, im, oids, as := subPrivFixture(t)
	wakes := 0
	ctx.OnSubscriptionChange = func() { wakes++ }
	wantSubError(t, "give away", as("sub_owner", "ALTER SUBSCRIPTION s OWNER TO sub_dummy"),
		"42501", `must be able to SET ROLE "sub_dummy"`)
	wantSubError(t, "no CREATE", as("sub_member", "ALTER SUBSCRIPTION s OWNER TO CURRENT_USER"),
		"42501", "permission denied for database postgres")
	wantSubError(t, "missing", as("", "ALTER SUBSCRIPTION nosuch OWNER TO sub_dummy"),
		"42704", `subscription "nosuch" does not exist`)
	// The present owner is a no-op that nothing is checked for.
	if err := as("sub_dummy", "ALTER SUBSCRIPTION s OWNER TO sub_owner"); err != nil || wakes != 0 {
		t.Errorf("OWNER TO the present owner: %v, %d wakes", err, wakes)
	}
	dbOid, _ := im.ResolveDatabaseOid("postgres")
	im.GrantTablePrivilege(dbOid, "sub_member", "CREATE")
	if err := as("sub_member", "ALTER SUBSCRIPTION s OWNER TO CURRENT_USER"); err != nil {
		t.Fatal(err)
	}
	if sub, _ := ctx.PubSub.LookupSubscription("s"); sub.Owner != oids["sub_member"] || wakes != 1 {
		t.Errorf("owner = %d, wakes = %d, want %d and 1", sub.Owner, wakes, oids["sub_member"])
	}
}

// TestCreateSubscriptionPermission follows regress subscription.sql's
// pg_create_subscription block, and the superuser-only password_required =
// false. M0149-0116.
func TestCreateSubscriptionPermission(t *testing.T) {
	ctx, im, oids, as := subPrivFixture(t)
	const noPassword = "CREATE SUBSCRIPTION c CONNECTION 'dbname=d' PUBLICATION p WITH (connect = false)"
	const exempt = "CREATE SUBSCRIPTION c CONNECTION 'dbname=d' PUBLICATION p WITH (connect = false, password_required = false)"
	const superOnly = "password_required=false is superuser-only"
	wantSubError(t, "no role", as("sub_creator", noPassword), "42501", "permission denied to create subscription")
	im.GrantRoleMembership(rolePgCreateSubscription, oids["sub_creator"], catalog.BootstrapSuperuserOID, nil, nil, nil)
	wantSubError(t, "no CREATE", as("sub_creator", noPassword), "42501", "permission denied for database postgres")
	dbOid, _ := im.ResolveDatabaseOid("postgres")
	im.GrantTablePrivilege(dbOid, "sub_creator", "CREATE")
	wantSubError(t, "no password", as("sub_creator", noPassword), "2F003", "password is required")
	wantSubError(t, "exempt", as("sub_creator", exempt), "42501", superOnly)
	if err := as("sub_creator", "CREATE SUBSCRIPTION c CONNECTION 'dbname=d password=x' PUBLICATION p WITH (connect = false)"); err != nil {
		t.Fatal(err)
	}
	wantSubError(t, "conninfo without password", as("sub_creator", "ALTER SUBSCRIPTION c CONNECTION 'dbname=d'"), "2F003", "password is required")
	wantSubError(t, "SET exempt", as("sub_creator", "ALTER SUBSCRIPTION c SET (binary = true, password_required = false)"), "42501", superOnly)
	if sub, _ := ctx.PubSub.LookupSubscription("c"); sub.Binary {
		t.Error("a refused SET stored another of its options")
	}
	// Once a superuser exempts it, only a superuser may modify it; its owner
	// may still drop it.
	if err := as("", "ALTER SUBSCRIPTION c SET (password_required = false)"); err != nil {
		t.Fatal(err)
	}
	sub, _ := ctx.PubSub.LookupSubscription("c")
	if !sub.PasswordNotRequired || buildPGSubscriptionRow(sub)[10].BoolValue() {
		t.Errorf("subpasswordrequired not stored: %+v", sub)
	}
	wantSubError(t, "modify exempt", as("sub_creator", "ALTER SUBSCRIPTION c SET (binary = true)"), "42501", superOnly)
	for _, q := range []string{"ALTER SUBSCRIPTION c CONNECTION 'dbname=d'", "ALTER SUBSCRIPTION c SET (slot_name = NONE)"} {
		if err := as("", q); err != nil {
			t.Errorf("superuser: %s: %v", q, err)
		}
	}
	if err := as("sub_creator", "DROP SUBSCRIPTION c"); err != nil {
		t.Errorf("owner drops its exempt subscription: %v", err)
	}
}

func TestCheckConninfoPassword(t *testing.T) {
	for conninfo, ok := range map[string]bool{
		"host=h password=x": true, "host=h password=''": false, "host=h": false, "host='password=x'": false,
		"postgresql://u:pw@h/d": true, "postgres://h/d?password=pw": true, "postgresql://u@h/d": false,
	} {
		if err := checkConninfoPassword(conninfo); (err == nil) != ok {
			t.Errorf("%q: %v, want ok=%v", conninfo, err, ok)
		}
	}
}
