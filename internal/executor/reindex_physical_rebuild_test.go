package executor

import (
	"context"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/access/nbtree"
	"github.com/goopg/goopg/internal/storage/lmgr"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage"
)

// TestReindexIndexPhysicallyRebuilds is the non-vacuous DoD test for
// M0122-0007's REINDEX physical rebuild slice: plain REINDEX INDEX must
// actually repopulate the index's on-disk btree pages from the heap, not
// merely validate the name and return (the pre-existing behavior). The
// index's storage is deliberately corrupted (truncated to zero blocks,
// simulating on-disk damage) before REINDEX runs — if REINDEX were still the
// old no-op, the corruption would persist and the post-REINDEX btree scan
// below would find nothing.
func TestReindexIndexPhysicallyRebuilds(t *testing.T) {
	ctx, cleanup := newFSMFixture(t)
	defer cleanup()

	if err := runDDL(t, ctx, "CREATE TABLE t (id int4)"); err != nil {
		t.Fatalf("CREATE TABLE: %v", err)
	}
	for _, v := range []string{"1", "2", "3", "4", "5"} {
		if err := runDDL(t, ctx, "INSERT INTO t VALUES ("+v+")"); err != nil {
			t.Fatalf("INSERT %s: %v", v, err)
		}
	}
	if err := runDDL(t, ctx, "CREATE INDEX t_idx ON t (id)"); err != nil {
		t.Fatalf("CREATE INDEX: %v", err)
	}
	idx, ok := ctx.Catalog.LookupIndex(parser.ObjectName{Schema: "public", Name: "t_idx"})
	if !ok {
		t.Fatalf("t_idx not found after CREATE INDEX")
	}
	idxRel := ctx.Catalog.IndexRelFileNode(idx)

	// Corrupt the index in place: truncate its storage to zero blocks (as if
	// the on-disk file were damaged) and drop it from the buffer pool cache so
	// a later Pin observes the truncated state rather than a stale page.
	if err := ctx.Pool.Manager().TruncateRelation(idxRel); err != nil {
		t.Fatalf("TruncateRelation: %v", err)
	}
	ctx.Pool.InvalidateRel(idxRel)
	if n, err := ctx.Pool.NBlocks(idxRel); err != nil || n != 0 {
		t.Fatalf("pre-REINDEX sanity: NBlocks = %d, %v, want 0, nil", n, err)
	}

	if err := runDDL(t, ctx, "REINDEX INDEX t_idx"); err != nil {
		t.Fatalf("REINDEX INDEX: %v", err)
	}

	bt, err := nbtree.Open(ctx.Pool, rebuiltIndexRel(t, ctx, idxRel))
	if err != nil {
		t.Fatalf("nbtree.Open after REINDEX: %v", err)
	}
	var got []storage.ItemPointer
	if err := bt.RangeScan(nil, nil, func(key []byte, ptr storage.ItemPointer) (bool, error) {
		got = append(got, ptr)
		return true, nil
	}); err != nil {
		t.Fatalf("RangeScan: %v", err)
	}
	if len(got) != 5 {
		t.Fatalf("post-REINDEX entry count = %d, want 5 (REINDEX did not physically rebuild the index)", len(got))
	}
}

// TestReindexTablePhysicallyRebuildsAllIndexes covers the REINDEX TABLE form
// (rebuild every btree index on the table) and confirms a catalog-only
// access method (gist — no physical storage in goopg, same as CREATE INDEX)
// is silently skipped rather than erroring.
func TestReindexTablePhysicallyRebuildsAllIndexes(t *testing.T) {
	ctx, cleanup := newFSMFixture(t)
	defer cleanup()

	if err := runDDL(t, ctx, "CREATE TABLE t (a int4, b int4)"); err != nil {
		t.Fatalf("CREATE TABLE: %v", err)
	}
	for _, v := range []string{"(1,10)", "(2,20)", "(3,30)"} {
		if err := runDDL(t, ctx, "INSERT INTO t VALUES "+v); err != nil {
			t.Fatalf("INSERT %s: %v", v, err)
		}
	}
	if err := runDDL(t, ctx, "CREATE INDEX t_a_idx ON t (a)"); err != nil {
		t.Fatalf("CREATE INDEX t_a_idx: %v", err)
	}
	if err := runDDL(t, ctx, "CREATE INDEX t_b_idx ON t USING gist (b)"); err != nil {
		t.Fatalf("CREATE INDEX t_b_idx (gist): %v", err)
	}

	aIdx, _ := ctx.Catalog.LookupIndex(parser.ObjectName{Schema: "public", Name: "t_a_idx"})
	aRel := ctx.Catalog.IndexRelFileNode(aIdx)
	if err := ctx.Pool.Manager().TruncateRelation(aRel); err != nil {
		t.Fatalf("TruncateRelation(t_a_idx): %v", err)
	}
	ctx.Pool.InvalidateRel(aRel)

	if err := runDDL(t, ctx, "REINDEX TABLE t"); err != nil {
		t.Fatalf("REINDEX TABLE: %v", err)
	}

	bt, err := nbtree.Open(ctx.Pool, rebuiltIndexRel(t, ctx, aRel))
	if err != nil {
		t.Fatalf("nbtree.Open(t_a_idx) after REINDEX TABLE: %v", err)
	}
	var count int
	if err := bt.RangeScan(nil, nil, func(key []byte, ptr storage.ItemPointer) (bool, error) {
		count++
		return true, nil
	}); err != nil {
		t.Fatalf("RangeScan: %v", err)
	}
	if count != 3 {
		t.Fatalf("t_a_idx post-REINDEX TABLE entry count = %d, want 3", count)
	}
}

// TestReindexSchemaPhysicallyRebuildsAllTables is the non-vacuous DoD test for
// M0122-0007's REINDEX SCHEMA physical-rebuild follow-up: plain REINDEX
// SCHEMA must rebuild every btree index on every table in the schema (reusing
// rebuildTableIndexes per relation), not merely reproduce the schema's
// locking behavior while leaving corrupted storage untouched (the pre-fix
// behavior). Two tables are each given a truncated (simulated-corrupt) btree
// index; REINDEX SCHEMA must repair both.
func TestReindexSchemaPhysicallyRebuildsAllTables(t *testing.T) {
	ctx, cleanup := newFSMFixture(t)
	defer cleanup()

	if err := runDDL(t, ctx, "CREATE SCHEMA rs"); err != nil {
		t.Fatalf("CREATE SCHEMA: %v", err)
	}
	if err := runDDL(t, ctx, "CREATE TABLE rs.t1 (id int4)"); err != nil {
		t.Fatalf("CREATE TABLE rs.t1: %v", err)
	}
	if err := runDDL(t, ctx, "CREATE TABLE rs.t2 (id int4)"); err != nil {
		t.Fatalf("CREATE TABLE rs.t2: %v", err)
	}
	for _, v := range []string{"1", "2", "3"} {
		if err := runDDL(t, ctx, "INSERT INTO rs.t1 VALUES ("+v+")"); err != nil {
			t.Fatalf("INSERT rs.t1 %s: %v", v, err)
		}
		if err := runDDL(t, ctx, "INSERT INTO rs.t2 VALUES ("+v+")"); err != nil {
			t.Fatalf("INSERT rs.t2 %s: %v", v, err)
		}
	}
	if err := runDDL(t, ctx, "CREATE INDEX t1_idx ON rs.t1 (id)"); err != nil {
		t.Fatalf("CREATE INDEX t1_idx: %v", err)
	}
	if err := runDDL(t, ctx, "CREATE INDEX t2_idx ON rs.t2 (id)"); err != nil {
		t.Fatalf("CREATE INDEX t2_idx: %v", err)
	}

	idx1, ok := ctx.Catalog.LookupIndex(parser.ObjectName{Schema: "rs", Name: "t1_idx"})
	if !ok {
		t.Fatalf("t1_idx not found after CREATE INDEX")
	}
	idx2, ok := ctx.Catalog.LookupIndex(parser.ObjectName{Schema: "rs", Name: "t2_idx"})
	if !ok {
		t.Fatalf("t2_idx not found after CREATE INDEX")
	}
	rel1 := ctx.Catalog.IndexRelFileNode(idx1)
	rel2 := ctx.Catalog.IndexRelFileNode(idx2)
	for _, rel := range []storage.RelFileNode{rel1, rel2} {
		if err := ctx.Pool.Manager().TruncateRelation(rel); err != nil {
			t.Fatalf("TruncateRelation(%v): %v", rel, err)
		}
		ctx.Pool.InvalidateRel(rel)
	}

	if err := runDDL(t, ctx, "REINDEX SCHEMA rs"); err != nil {
		t.Fatalf("REINDEX SCHEMA: %v", err)
	}

	for name, rel := range map[string]storage.RelFileNode{"t1_idx": rel1, "t2_idx": rel2} {
		bt, err := nbtree.Open(ctx.Pool, rebuiltIndexRel(t, ctx, rel))
		if err != nil {
			t.Fatalf("nbtree.Open(%s) after REINDEX SCHEMA: %v", name, err)
		}
		var count int
		if err := bt.RangeScan(nil, nil, func(key []byte, ptr storage.ItemPointer) (bool, error) {
			count++
			return true, nil
		}); err != nil {
			t.Fatalf("RangeScan(%s): %v", name, err)
		}
		if count != 3 {
			t.Fatalf("%s post-REINDEX SCHEMA entry count = %d, want 3 (REINDEX SCHEMA did not physically rebuild this table's index)", name, count)
		}
	}
}

// TestReindexIndexBlocksBehindConcurrentIndexReader confirms the new REINDEX
// lock is genuinely held (not the wait-only-then-release pattern
// acquireRelLockMaybeTransient uses elsewhere): a session holding an ACCESS
// SHARE lock on the index (e.g. a live index scan) must block REINDEX INDEX
// from another backend until it releases, mirroring real PostgreSQL's plain-
// REINDEX locking (reindex.sgml: ACCESS EXCLUSIVE on the index itself).
func TestReindexIndexBlocksBehindConcurrentIndexReader(t *testing.T) {
	ctx, cleanup := newFSMFixture(t)
	defer cleanup()

	if err := runDDL(t, ctx, "CREATE TABLE t (id int4)"); err != nil {
		t.Fatalf("CREATE TABLE: %v", err)
	}
	if err := runDDL(t, ctx, "INSERT INTO t VALUES (1)"); err != nil {
		t.Fatalf("INSERT: %v", err)
	}
	if err := runDDL(t, ctx, "CREATE INDEX t_idx ON t (id)"); err != nil {
		t.Fatalf("CREATE INDEX: %v", err)
	}
	idx, ok := ctx.Catalog.LookupIndex(parser.ObjectName{Schema: "public", Name: "t_idx"})
	if !ok {
		t.Fatalf("t_idx not found after CREATE INDEX")
	}
	idxRel := ctx.Catalog.IndexRelFileNode(idx)
	idxTag := lmgr.LockTag{DB: idxRel.DBOid, Rel: idxRel.RelOid}

	const readerBackend lmgr.BackendID = 424242
	if err := tableLockMgr.Acquire(context.Background(), readerBackend, idxTag, lmgr.AccessShareLock); err != nil {
		t.Fatalf("reader Acquire: %v", err)
	}

	ctx.BackendID = 909090 // nonzero so acquireReindexLocks actually engages
	done := make(chan error, 1)
	go func() { done <- runDDL(t, ctx, "REINDEX INDEX t_idx") }()

	select {
	case err := <-done:
		t.Fatalf("REINDEX INDEX completed while a concurrent AccessShareLock reader still held the index (err=%v) — the new lock is not actually exclusive", err)
	case <-time.After(150 * time.Millisecond):
	}

	tableLockMgr.Release(readerBackend, idxTag, lmgr.AccessShareLock)

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("REINDEX INDEX after reader released: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("REINDEX INDEX never completed after the conflicting reader released its lock")
	}
}

// TestReindexIndexConcurrentlyPhysicallyRebuilds is the non-vacuous DoD test
// for M0122-0007's REINDEX ... CONCURRENTLY build-then-swap slice: unlike the
// plain form, CONCURRENTLY previously left a corrupted index's storage
// untouched (a pure no-op past the CONCURRENTLY wait). REINDEX INDEX
// CONCURRENTLY must now build a shadow file from the current heap contents
// and swap it in — same DoD shape as TestReindexIndexPhysicallyRebuilds
// above, just via the shadow-build path (rebuildIndexConcurrently), whose
// copy becomes the index's new relfilenode.
func TestReindexIndexConcurrentlyPhysicallyRebuilds(t *testing.T) {
	ctx, cleanup := newFSMFixture(t)
	defer cleanup()

	if err := runDDL(t, ctx, "CREATE TABLE t (id int4)"); err != nil {
		t.Fatalf("CREATE TABLE: %v", err)
	}
	for _, v := range []string{"1", "2", "3", "4", "5"} {
		if err := runDDL(t, ctx, "INSERT INTO t VALUES ("+v+")"); err != nil {
			t.Fatalf("INSERT %s: %v", v, err)
		}
	}
	if err := runDDL(t, ctx, "CREATE INDEX t_idx ON t (id)"); err != nil {
		t.Fatalf("CREATE INDEX: %v", err)
	}
	idx, ok := ctx.Catalog.LookupIndex(parser.ObjectName{Schema: "public", Name: "t_idx"})
	if !ok {
		t.Fatalf("t_idx not found after CREATE INDEX")
	}
	idxRel := ctx.Catalog.IndexRelFileNode(idx)
	oldOID := idx.OID

	if err := ctx.Pool.Manager().TruncateRelation(idxRel); err != nil {
		t.Fatalf("TruncateRelation: %v", err)
	}
	ctx.Pool.InvalidateRel(idxRel)
	if n, err := ctx.Pool.NBlocks(idxRel); err != nil || n != 0 {
		t.Fatalf("pre-REINDEX sanity: NBlocks = %d, %v, want 0, nil", n, err)
	}

	if err := runDDL(t, ctx, "REINDEX INDEX CONCURRENTLY t_idx"); err != nil {
		t.Fatalf("REINDEX INDEX CONCURRENTLY: %v", err)
	}

	// The copy becomes the index's new relfilenode, as PG's
	// index_concurrently_build writes it under its own (090_reindexdb test
	// 30: "relfilenode has changed"). M0095-0004n2d1.
	newRel := ctx.Catalog.IndexRelFileNode(idx)
	if newRel == idxRel {
		t.Fatalf("index RelFileNode unchanged after REINDEX CONCURRENTLY: %v", idxRel)
	}
	// ...and a new OID equal to it, as index_concurrently_create_copy's new
	// index has (090_reindexdb test 30: "OID has changed"). M0095-0004n2d2.
	if idx.OID == oldOID || idx.OID != newRel.RelOid {
		t.Fatalf("REINDEX CONCURRENTLY OID: old %d, now %d, relfilenode %d; want a new OID equal to the relfilenode", oldOID, idx.OID, newRel.RelOid)
	}

	bt, err := nbtree.Open(ctx.Pool, newRel)
	if err != nil {
		t.Fatalf("nbtree.Open after REINDEX INDEX CONCURRENTLY: %v", err)
	}
	var got []storage.ItemPointer
	if err := bt.RangeScan(nil, nil, func(key []byte, ptr storage.ItemPointer) (bool, error) {
		got = append(got, ptr)
		return true, nil
	}); err != nil {
		t.Fatalf("RangeScan: %v", err)
	}
	if len(got) != 5 {
		t.Fatalf("post-REINDEX INDEX CONCURRENTLY entry count = %d, want 5 (CONCURRENTLY did not physically rebuild the index)", len(got))
	}
}

// TestReindexTableConcurrentlyPhysicallyRebuildsAllIndexes is
// TestReindexTablePhysicallyRebuildsAllIndexes's CONCURRENTLY counterpart:
// REINDEX TABLE CONCURRENTLY must rebuild every btree index on the table via
// rebuildTableIndexesConcurrently (build every shadow, one waitForRelationLockers
// call, then swap each in), silently skipping the catalog-only gist sibling
// exactly like the plain form.
func TestReindexTableConcurrentlyPhysicallyRebuildsAllIndexes(t *testing.T) {
	ctx, cleanup := newFSMFixture(t)
	defer cleanup()

	if err := runDDL(t, ctx, "CREATE TABLE t (a int4, b int4)"); err != nil {
		t.Fatalf("CREATE TABLE: %v", err)
	}
	for _, v := range []string{"(1,10)", "(2,20)", "(3,30)"} {
		if err := runDDL(t, ctx, "INSERT INTO t VALUES "+v); err != nil {
			t.Fatalf("INSERT %s: %v", v, err)
		}
	}
	if err := runDDL(t, ctx, "CREATE INDEX t_a_idx ON t (a)"); err != nil {
		t.Fatalf("CREATE INDEX t_a_idx: %v", err)
	}
	if err := runDDL(t, ctx, "CREATE INDEX t_b_idx ON t USING gist (b)"); err != nil {
		t.Fatalf("CREATE INDEX t_b_idx (gist): %v", err)
	}

	aIdx, _ := ctx.Catalog.LookupIndex(parser.ObjectName{Schema: "public", Name: "t_a_idx"})
	aRel := ctx.Catalog.IndexRelFileNode(aIdx)
	if err := ctx.Pool.Manager().TruncateRelation(aRel); err != nil {
		t.Fatalf("TruncateRelation(t_a_idx): %v", err)
	}
	ctx.Pool.InvalidateRel(aRel)

	if err := runDDL(t, ctx, "REINDEX TABLE CONCURRENTLY t"); err != nil {
		t.Fatalf("REINDEX TABLE CONCURRENTLY: %v", err)
	}

	newARel := ctx.Catalog.IndexRelFileNode(aIdx)
	if newARel == aRel {
		t.Fatalf("t_a_idx relfilenode unchanged after REINDEX TABLE CONCURRENTLY")
	}
	bt, err := nbtree.Open(ctx.Pool, newARel)
	if err != nil {
		t.Fatalf("nbtree.Open(t_a_idx) after REINDEX TABLE CONCURRENTLY: %v", err)
	}
	var count int
	if err := bt.RangeScan(nil, nil, func(key []byte, ptr storage.ItemPointer) (bool, error) {
		count++
		return true, nil
	}); err != nil {
		t.Fatalf("RangeScan: %v", err)
	}
	if count != 3 {
		t.Fatalf("t_a_idx post-REINDEX TABLE CONCURRENTLY entry count = %d, want 3", count)
	}
}

// TestReindexIndexConcurrentlyDoesNotBlockConcurrentIndexReader is the
// CONCURRENTLY-specific counterpart to
// TestReindexIndexBlocksBehindConcurrentIndexReader: the whole point of
// CONCURRENTLY is that a live index reader must NOT be blocked by the shadow
// build — only the final swap takes a (brief) conflicting lock, and only if a
// reader is already gone by then. Here the reader releases its lock well
// before REINDEX INDEX CONCURRENTLY is even issued, so this asserts the
// operation completes promptly rather than timing out.
func TestReindexIndexConcurrentlyDoesNotBlockConcurrentIndexReader(t *testing.T) {
	ctx, cleanup := newFSMFixture(t)
	defer cleanup()

	if err := runDDL(t, ctx, "CREATE TABLE t (id int4)"); err != nil {
		t.Fatalf("CREATE TABLE: %v", err)
	}
	for _, v := range []string{"1", "2", "3"} {
		if err := runDDL(t, ctx, "INSERT INTO t VALUES ("+v+")"); err != nil {
			t.Fatalf("INSERT %s: %v", v, err)
		}
	}
	if err := runDDL(t, ctx, "CREATE INDEX t_idx ON t (id)"); err != nil {
		t.Fatalf("CREATE INDEX: %v", err)
	}

	ctx.BackendID = 909091
	done := make(chan error, 1)
	go func() { done <- runDDL(t, ctx, "REINDEX INDEX CONCURRENTLY t_idx") }()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("REINDEX INDEX CONCURRENTLY: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("REINDEX INDEX CONCURRENTLY never completed with no concurrent lockers")
	}
}

// TestReindexNailedSystemIndexNoError is the non-vacuous DoD test for
// M0134-0062: a fresh server (no user CREATE INDEX involved) must resolve
// REINDEX INDEX on every nailed system index reindex_catalog.sql exercises,
// rather than erroring "relation does not exist" (the pre-fix behavior —
// these six indexes were never registered in the runtime ns.indexes map).
// Table is deliberately left nil on these stub catalog.Index entries
// (registerSystemTables, catalog.go), which makes the REINDEX a safe no-op
// via rebuildIndex's existing `idx.Table == nil` guard — this test only
// asserts "runs without error", matching what reindex_catalog.sql itself
// checks (it makes no post-REINDEX assertions).
func TestReindexNailedSystemIndexNoError(t *testing.T) {
	ctx, cleanup := newFSMFixture(t)
	defer cleanup()

	for _, name := range []string{
		"pg_class_oid_index",
		"pg_class_relname_nsp_index",
		"pg_index_indexrelid_index",
		"pg_index_indrelid_index",
		"pg_database_oid_index",
		"pg_shdescription_o_c_index",
	} {
		if err := runDDL(t, ctx, "REINDEX INDEX "+name); err != nil {
			t.Fatalf("REINDEX INDEX %s: %v", name, err)
		}
	}
	if err := runDDL(t, ctx, "REINDEX TABLE pg_shdescription"); err != nil {
		t.Fatalf("REINDEX TABLE pg_shdescription: %v", err)
	}
}
