package executor

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage"
)

// writeSyntheticPgDatabaseFile writes a minimal one-row pg_database heap page
// to <dataDir>/global/1262, mirroring internal/initdb's
// bootstrapPostgresDatabase closely enough for updateDatabase to locate
// and rewrite the row.
func writeSyntheticPgDatabaseFile(t *testing.T, dataDir string, oid uint32, name string, datfrozenxid int64) {
	t.Helper()
	cols := catalog.PgDatabaseColumnsPG18()
	row := Row{
		NewIntDatum(int64(oid)),   // oid
		NewStringDatum(name),      // datname
		NewIntDatum(10),           // datdba
		NewIntDatum(6),            // encoding
		NewStringDatum("c"),       // datlocprovider
		NewBoolDatum(false),       // datistemplate
		NewBoolDatum(true),        // datallowconn
		NewBoolDatum(false),       // dathasloginevt
		NewIntDatum(-1),           // datconnlimit
		NewIntDatum(datfrozenxid), // datfrozenxid
		NewIntDatum(1),            // datminmxid
		NewIntDatum(1663),         // dattablespace
		NewStringDatum("C"),       // datcollate
		NewStringDatum("C"),       // datctype
		NullDatum,                 // datlocale
		NullDatum,                 // daticurules
		NullDatum,                 // datcollversion
		NullDatum,                 // datacl
	}
	if len(row) != len(cols) {
		t.Fatalf("row/cols length mismatch: %d vs %d", len(row), len(cols))
	}

	payload, err := EncodeRowPG(cols, row)
	if err != nil {
		t.Fatalf("EncodeRowPG: %v", err)
	}
	bitmap := NullBitmapPG(row)
	var tup storage.HeapTuple
	if bitmap != nil {
		tup = storage.NewHeapTupleWithNulls(storage.TransactionID(1), storage.InvalidTransactionID, bitmap, payload)
	} else {
		tup = storage.NewHeapTuple(storage.TransactionID(1), storage.InvalidTransactionID, payload)
	}
	tup.Header.SetNatts(len(cols))
	tup.Header.Infomask |= storage.HeapHasVarWidth

	page := make(storage.Page, storage.BlockSize)
	if err := storage.InitPage(page); err != nil {
		t.Fatalf("InitPage: %v", err)
	}
	if _, err := storage.PageAddHeapTuple(page, tup); err != nil {
		t.Fatalf("PageAddHeapTuple: %v", err)
	}

	globalDir := filepath.Join(dataDir, "global")
	if err := os.MkdirAll(globalDir, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(globalDir, "1262"), page, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
}

// readPgDatabaseDatFrozenXID reads back pg_database's single row through the
// buffer pool (so it observes a MarkDirty'd-but-not-yet-flushed page, exactly
// as a later reader in the same running server would) and returns its
// datfrozenxid column.
func readPgDatabaseDatFrozenXID(t *testing.T, pool *storage.Pool) int64 {
	t.Helper()
	rel := catalog.SharedCatalogRelFileNode(catalog.PgDatabaseRelationOID)
	slot, err := pool.Pin(storage.BufferTag{Rel: rel, Block: 0})
	if err != nil {
		t.Fatalf("Pin: %v", err)
	}
	slot.RLock()
	page := make(storage.Page, storage.BlockSize)
	copy(page, slot.Page())
	slot.RUnlock()
	pool.Unpin(slot)

	tup, err := storage.PageGetHeapTuple(page, 1)
	if err != nil {
		t.Fatalf("PageGetHeapTuple: %v", err)
	}
	cols := catalog.PgDatabaseColumnsPG18()
	row := make(Row, len(cols))
	natts := int(tup.Header.Infomask2 & 0x07FF)
	if err := DecodeRowIntoMctxPGTuple(row, cols, tup.Data, tup.Bitmap, natts, nil); err != nil {
		t.Fatalf("DecodeRowIntoMctxPGTuple: %v", err)
	}
	return row[catalog.PgDatabaseDatFrozenXIDOrdinal].Int
}

func newDatFrozenXIDFixture(t *testing.T) (*Context, string, func()) {
	t.Helper()
	dir := t.TempDir()
	mgr := storage.NewManager(storage.ManagerConfig{DataDir: dir})
	pool, err := storage.NewPool(mgr, storage.PoolConfig{Slots: 64})
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	cat := catalog.NewInMemory()
	cat.SetDBOID(5)
	mgrMVCC := transam.NewManager()
	tx, err := mgrMVCC.Begin(transam.IsolationReadCommitted)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := mgrMVCC.SnapshotFor(tx)
	if err != nil {
		t.Fatal(err)
	}
	ctx := NewContext()
	ctx.Pool = pool
	ctx.Catalog = cat
	ctx.TxnMgr = mgrMVCC
	ctx.Tx = tx
	ctx.Snap = snap
	cleanup := func() {
		_ = mgrMVCC.Rollback(tx)
		_ = pool.Close()
		_ = mgr.Close()
	}
	return ctx, dir, cleanup
}

// TestDatabaseFrozenIDs: datfrozenxid and datminmxid become the oldest of the
// tables that pg_class has, in place, and never go back.
func TestDatabaseFrozenIDs(t *testing.T) {
	ctx, dir, cleanup := newDatFrozenXIDFixture(t)
	defer cleanup()
	writeSyntheticPgDatabaseFile(t, dir, 5, "postgres", 3)
	commitTx(t, ctx)
	ctx.TxnMgr.SetNextXID(1000)
	beginTx(t, ctx)

	classRel := classHeap(5)
	if err := os.MkdirAll(filepath.Join(dir, "base", "5"), 0o700); err != nil {
		t.Fatal(err)
	}
	add := func(name string, xid storage.TransactionID, temp bool) *catalog.Table {
		tbl, err := ctx.Catalog.CreateTable(parser.ObjectName{Name: name}, []catalog.Column{{Name: "id", Type: catalog.Type{Name: "int4"}}})
		if err != nil {
			t.Fatal(err)
		}
		tbl.RelFrozenXID, tbl.RelMinMXID, tbl.Temp = xid, 1, temp
		if _, err := writeHeapRowCanonical(ctx, classRel, pgClassColumnsPG18(), buildUserPGClassRow(ctx.Catalog, tbl)); err != nil {
			t.Fatal(err)
		}
		return tbl
	}
	young, old := add("young", 700, false), add("old", 500, false)
	store := frozenStore{pool: ctx.Pool, mgr: ctx.TxnMgr}
	check := func(what string, want int64) {
		t.Helper()
		if err := store.updateDatabase(5, func(oid uint32) bool { return oid == young.OID || oid == old.OID }); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if got := readPgDatabaseDatFrozenXID(t, ctx.Pool); got != want {
			t.Fatalf("%s: datfrozenxid = %d, want %d", what, got, want)
		}
	}
	check("two tables", 500)
	add("orphan", 400, true)
	check("temporary table of a session that is gone", 500)
	if now, err := store.updateRelation(5, old.OID, FrozenIDs{XID: 800, Multi: 1}); err != nil || now.XID != 800 {
		t.Fatalf("updateRelation: %+v, %v", now, err)
	}
	check("the old table is vacuumed", 700)
	if now, err := store.updateRelation(5, old.OID, FrozenIDs{XID: 600, Multi: 1}); err != nil || now.XID != 600 {
		t.Fatalf("updateRelation: %+v, %v", now, err)
	}
	if ids, ok, err := store.relation(5, old.OID); !ok || err != nil || ids.XID != 800 {
		t.Fatalf("relfrozenxid went back: %+v, %v, %v", ids, ok, err)
	}
}
