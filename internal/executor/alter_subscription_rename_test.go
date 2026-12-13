package executor

import (
	"errors"
	"testing"

	"github.com/goopg/goopg/internal/access/transam/xlog"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// TestAlterSubscriptionRename pins ALTER SUBSCRIPTION ... RENAME TO: the row
// keeps its OID, the launcher is woken, and a missing subscription or a
// taken name is PG's error with nothing changed. M0149-0080e.
func TestAlterSubscriptionRename(t *testing.T) {
	ctx, _, cleanup := newDDLFixture(t)
	t.Cleanup(cleanup)
	ctx.PubSub = catalog.NewPubSub()
	for _, n := range []string{"s", "other"} {
		if err := runDDL(t, ctx, "CREATE SUBSCRIPTION "+n+" CONNECTION 'host=h' PUBLICATION p WITH (connect = false)"); err != nil {
			t.Fatal(err)
		}
	}
	oid, wakes := ctx.PubSub.SubscriptionOID("s"), 0
	ctx.OnSubscriptionChange = func() { wakes++ }
	for _, c := range []struct{ sql, code, msg string }{
		{"ALTER SUBSCRIPTION s RENAME TO other", "42710", `subscription "other" already exists`},
		{"ALTER SUBSCRIPTION nosuch RENAME TO x", "42704", `subscription "nosuch" does not exist`},
	} {
		var ee *ExecError
		if err := runDDL(t, ctx, c.sql); !errors.As(err, &ee) || ee.Code != c.code || ee.Message != c.msg {
			t.Errorf("%s: %v, want %s %q", c.sql, err, c.code, c.msg)
		}
	}
	if wakes != 0 {
		t.Errorf("a failed rename woke the launcher %d times", wakes)
	}
	if err := runDDL(t, ctx, "ALTER SUBSCRIPTION s RENAME TO s2"); err != nil {
		t.Fatal(err)
	}
	sub, ok := ctx.PubSub.LookupSubscription("s2")
	if !ok || sub.OID != oid || sub.SlotName != "s" || wakes != 1 {
		t.Fatalf("after the rename: %+v (found %v), wakes %d; want OID %d, slot s, 1 wake", sub, ok, wakes, oid)
	}
	if got := buildPGSubscriptionRow(sub)[3].StringValue(); got != "s2" {
		t.Errorf("pg_subscription.subname = %q, want s2", got)
	}
}

// TestApplyWorkerKeepsApplyingAfterRename: a change that reaches a worker
// after its subscription was renamed, and before the launcher restarts it,
// still applies and runs with the subscription's owner. A worker that looked
// itself up by name found no pg_subscription_rel row, which skips the change
// while its commit is still confirmed, and no owner, which fell back to the
// bootstrap superuser. M0149-0080e.
func TestApplyWorkerKeepsApplyingAfterRename(t *testing.T) {
	_, pubCat, pubCleanup := newStorageFixture(t)
	defer pubCleanup()
	pubTbl, _ := pubCat.LookupTable(parser.ObjectName{Name: "items"})
	snap := xlog.BuildCatalogSnapshot(pubCat.(*catalog.InMemory), nil)

	subCtx, subCat, subCleanup := newStorageFixture(t)
	defer subCleanup()
	subTbl, _ := subCat.LookupTable(parser.ObjectName{Name: "items"})
	relOID := subCat.RelFileNode(subTbl).RelOid

	ps := catalog.NewPubSub()
	const owner = 4242
	sub, err := ps.CreateSubscriptionAsOwner("old", "x", []string{"p"}, "", true, owner)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ps.AddSubscriptionRel(sub.OID, relOID); err != nil {
		t.Fatal(err)
	}
	for _, st := range []string{catalog.SubRelStateDataCopy, catalog.SubRelStateSyncDone, catalog.SubRelStateReady} {
		if _, err := ps.AdvanceSubscriptionRel(sub.OID, relOID, st, 1); err != nil {
			t.Fatal(err)
		}
	}
	w := NewApplyWorker(subCat, subCtx.Pool, subCtx.TxnMgr)
	w.SetSubscriptionContext(ps, sub.OID)
	defer w.SafeRollback()
	if _, err := ps.RenameSubscription("old", "new"); err != nil {
		t.Fatal(err)
	}
	if got := w.applySubscriptionOwner(); got != owner {
		t.Errorf("owner after the rename = %d, want %d", got, owner)
	}
	if !w.shouldApplyChangesForRel(&applyRel{local: subTbl}) {
		t.Fatal("a change after the rename would be skipped")
	}
	// The row itself, applied as the bootstrap superuser: the fixture has no
	// role 4242 to switch to.
	if err := ps.SetSubscriptionOwner("new", catalog.BootstrapSuperuserOID); err != nil {
		t.Fatal(err)
	}
	driveStream(t, w, pgoutputBIRC(t, snap, pubCat.RelFileNode(pubTbl), 7, "after rename", 0xFEED))

	tx, _ := subCtx.TxnMgr.Begin(0)
	defer subCtx.TxnMgr.Rollback(tx)
	scanCtx := NewContext()
	scanCtx.Pool, scanCtx.Catalog, scanCtx.TxnMgr, scanCtx.Tx = subCtx.Pool, subCat, subCtx.TxnMgr, tx
	scanCtx.Snap, _ = subCtx.TxnMgr.SnapshotFor(tx)
	scan := newSeqScanOp(&optimizer.SeqScan{Table: subTbl})
	if err := scan.Open(scanCtx); err != nil {
		t.Fatal(err)
	}
	defer scan.Close()
	rows, err := drainScan(scan)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Errorf("%d rows on the subscriber, want the one sent after the rename", len(rows))
	}
}

// TestAlterSubscriptionRenamePermission pins AlterSubscription's ownership
// check for CONNECTION and AlterObjectRename_internal's for RENAME TO: to
// rename, a non-superuser needs the owner's privileges, its own or inherited,
// and CREATE on the database. They run before the new name is checked, and
// also when the session's catalog is wrapped. M0149-0080e.
func TestAlterSubscriptionRenamePermission(t *testing.T) {
	ctx, cat, cleanup := newDDLFixture(t)
	t.Cleanup(cleanup)
	im := cat.(*catalog.InMemory)
	oids := map[string]uint32{}
	for _, r := range []string{"sub_owner", "sub_member", "sub_dummy"} {
		im.RegisterRole(r)
		oid, ok := im.RoleOID(r)
		if !ok || oid == 0 {
			t.Fatalf("role %s has no OID", r)
		}
		oids[r] = oid
	}
	im.GrantRoleMembership(oids["sub_owner"], oids["sub_member"], catalog.BootstrapSuperuserOID, nil, nil, nil)
	ctx.CurrentDatabase = "postgres"
	ctx.PubSub = catalog.NewPubSub()
	for _, n := range []string{"s", "other"} {
		if _, err := ctx.PubSub.CreateSubscriptionAsOwner(n, "host=h", []string{"p"}, "", false, oids["sub_owner"]); err != nil {
			t.Fatal(err)
		}
	}
	refused := func(role, sql, msg string) {
		t.Helper()
		ctx.NonSuperuserRole = role
		defer func() { ctx.NonSuperuserRole = "" }()
		var ee *ExecError
		if err := runDDL(t, ctx, sql); !errors.As(err, &ee) || ee.Code != "42501" || ee.Message != msg {
			t.Errorf("%s: %s: %v, want 42501 %q", role, sql, err, msg)
		}
	}
	allowed := func(role, sql string) {
		t.Helper()
		ctx.NonSuperuserRole = role
		defer func() { ctx.NonSuperuserRole = "" }()
		if err := runDDL(t, ctx, sql); err != nil {
			t.Errorf("%s: %s: %v", role, sql, err)
		}
	}
	const notOwner, noCreate = "must be owner of subscription s", "permission denied for database postgres"
	refused("sub_dummy", "ALTER SUBSCRIPTION s RENAME TO s2", notOwner)
	refused("sub_dummy", "ALTER SUBSCRIPTION s RENAME TO other", notOwner)
	refused("sub_owner", "ALTER SUBSCRIPTION s RENAME TO s2", noCreate)
	refused("sub_member", "ALTER SUBSCRIPTION s RENAME TO s2", noCreate)

	ctx.Catalog = catalog.WithSearchPath(cat, nil)
	refused("sub_dummy", "ALTER SUBSCRIPTION s RENAME TO s2", notOwner)
	refused("sub_dummy", "ALTER SUBSCRIPTION s CONNECTION 'host=evil'", notOwner)
	ctx.Catalog = cat

	// CONNECTION needs ownership only, and checks it before the string.
	refused("sub_dummy", "ALTER SUBSCRIPTION s CONNECTION 'not a conninfo'", notOwner)
	if sub, _ := ctx.PubSub.LookupSubscription("s"); sub.Conninfo != "host=h" {
		t.Errorf("a refused CONNECTION changed the conninfo to %q", sub.Conninfo)
	}
	allowed("sub_owner", "ALTER SUBSCRIPTION s CONNECTION 'host=h2 password=x'")
	allowed("sub_member", "ALTER SUBSCRIPTION s CONNECTION 'host=h3 password=x'")

	dbOid, _ := im.ResolveDatabaseOid("postgres")
	im.GrantTablePrivilege(dbOid, "sub_owner", "CREATE")
	allowed("sub_owner", "ALTER SUBSCRIPTION s RENAME TO s2")
	allowed("sub_member", "ALTER SUBSCRIPTION s2 RENAME TO s")
	refused("sub_dummy", "ALTER SUBSCRIPTION s RENAME TO s2", notOwner)
	allowed("", "ALTER SUBSCRIPTION s RENAME TO s3")
}
