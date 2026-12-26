package executor

import (
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage/lmgr"
	"github.com/goopg/goopg/internal/parser"
)

// TestAttachPartitionLocksDefaultPartition verifies that ALTER TABLE … ATTACH
// PARTITION (of a non-default partition), issued inside an explicit transaction,
// takes a transaction-scoped AccessExclusiveLock on the parent's existing
// DEFAULT partition — mirroring PostgreSQL ATExecAttachPartition, which locks
// the default partition first because the new partition narrows the default's
// implicit constraint:
//
//	defaultPartOid = get_default_oid_from_partdesc(...);
//	if (OidIsValid(defaultPartOid))
//	    LockRelationOid(defaultPartOid, AccessExclusiveLock);
//
// This is piece (b) of the partition-concurrent-attach isolation spec
// (M0118-0008): a concurrent INSERT that routes to the default (RowExclusiveLock)
// must block behind the still-open attach until it commits. Prior to this change
// the attach took no lock on the default, so the concurrent insert never waited.
func TestAttachPartitionLocksDefaultPartition(t *testing.T) {
	ctx, cat, cleanup := newDDLFixture(t)
	defer cleanup()

	// Explicit-transaction backend so acquireDDLLockTxn takes a real lock held
	// to end-of-transaction (it is a no-op when TxnLockBackendID==0, autocommit).
	const backend lmgr.BackendID = 91003
	ctx.TxnLockBackendID = backend
	defer tableLockMgr.ReleaseAll(backend)

	for _, s := range []string{
		"CREATE TABLE tpa (i int, j text) PARTITION BY RANGE (i)",
		"CREATE TABLE tpa_def PARTITION OF tpa DEFAULT",
		"CREATE TABLE tpa_1 PARTITION OF tpa FOR VALUES FROM (0) TO (100)",
		"CREATE TABLE tpa_2 (LIKE tpa)",
	} {
		if err := runDDL(t, ctx, s); err != nil {
			t.Fatalf("setup %q: %v", s, err)
		}
	}

	oidOf := func(name string) uint32 {
		tbl, ok := cat.LookupTable(parser.ObjectName{Name: name})
		if !ok {
			t.Fatalf("table %q not found", name)
		}
		return tbl.OID
	}
	defOID := oidOf("tpa_def")
	nondefOID := oidOf("tpa_1")

	// Attach a new non-default partition (no default-conflict rows, so the
	// attach itself succeeds).
	if err := runDDL(t, ctx, "ALTER TABLE tpa ATTACH PARTITION tpa_2 FOR VALUES FROM (100) TO (200)"); err != nil {
		t.Fatalf("ATTACH PARTITION: %v", err)
	}

	held := make(map[uint32]bool)
	for _, h := range tableLockMgr.AllLocks() {
		if h.Backend == backend && h.Granted && h.Mode == lmgr.AccessExclusiveLock &&
			h.Tag.Block == 0 && h.Tag.Offset == 0 {
			held[h.Tag.Rel] = true
		}
	}

	if !held[defOID] {
		t.Errorf("expected AccessExclusiveLock on the DEFAULT partition tpa_def (oid %d); held=%v", defOID, held)
	}
	// The attach must not AccessExclusive-lock an unrelated, already-attached
	// non-default sibling partition.
	if held[nondefOID] {
		t.Errorf("ATTACH wrongly AccessExclusive-locked non-default sibling tpa_1 (oid %d)", nondefOID)
	}
}

// TestAttachPartitionNoDefaultNoLock is the control: attaching to a parent that
// has no DEFAULT partition takes no AccessExclusiveLock on any sibling (there is
// nothing whose constraint narrows).
func TestAttachPartitionNoDefaultNoLock(t *testing.T) {
	ctx, cat, cleanup := newDDLFixture(t)
	defer cleanup()

	const backend lmgr.BackendID = 91004
	ctx.TxnLockBackendID = backend
	defer tableLockMgr.ReleaseAll(backend)

	for _, s := range []string{
		"CREATE TABLE tpb (i int, j text) PARTITION BY RANGE (i)",
		"CREATE TABLE tpb_1 PARTITION OF tpb FOR VALUES FROM (0) TO (100)",
		"CREATE TABLE tpb_2 (LIKE tpb)",
	} {
		if err := runDDL(t, ctx, s); err != nil {
			t.Fatalf("setup %q: %v", s, err)
		}
	}
	sibOID := func() uint32 {
		tbl, ok := cat.LookupTable(parser.ObjectName{Name: "tpb_1"})
		if !ok {
			t.Fatal("tpb_1 not found")
		}
		return tbl.OID
	}()

	if err := runDDL(t, ctx, "ALTER TABLE tpb ATTACH PARTITION tpb_2 FOR VALUES FROM (100) TO (200)"); err != nil {
		t.Fatalf("ATTACH PARTITION: %v", err)
	}

	for _, h := range tableLockMgr.AllLocks() {
		if h.Backend == backend && h.Granted && h.Mode == lmgr.AccessExclusiveLock &&
			h.Tag.Rel == sibOID && h.Tag.Block == 0 && h.Tag.Offset == 0 {
			t.Errorf("ATTACH with no default partition wrongly AccessExclusive-locked sibling tpb_1 (oid %d)", sibOID)
		}
	}
}

// hasPartChild reports whether parentOID's registered partition-child set
// contains childOID.
func hasPartChild(im *catalog.InMemory, parentOID, childOID uint32) bool {
	for _, c := range im.PartitionChildren(parentOID) {
		if c.OID == childOID {
			return true
		}
	}
	return false
}

// ATTACH PARTITION without a session registers the partition.
func TestAttachPartitionImmediateInAutocommit(t *testing.T) {
	ctx, cat, cleanup := newDDLFixture(t)
	defer cleanup()
	im := cat.(*catalog.InMemory)

	for _, s := range []string{
		"CREATE TABLE tpd (i int, j text) PARTITION BY RANGE (i)",
		"CREATE TABLE tpd_def PARTITION OF tpd DEFAULT",
		"CREATE TABLE tpd_2 (LIKE tpd)",
	} {
		if err := runDDL(t, ctx, s); err != nil {
			t.Fatalf("setup %q: %v", s, err)
		}
	}
	parentOID := func() uint32 {
		tbl, _ := cat.LookupTable(parser.ObjectName{Name: "tpd"})
		return tbl.OID
	}()
	childOID := func() uint32 {
		tbl, _ := cat.LookupTable(parser.ObjectName{Name: "tpd_2"})
		return tbl.OID
	}()

	if err := runDDL(t, ctx, "ALTER TABLE tpd ATTACH PARTITION tpd_2 FOR VALUES FROM (100) TO (200)"); err != nil {
		t.Fatalf("ATTACH PARTITION: %v", err)
	}
	if !hasPartChild(im, parentOID, childOID) {
		t.Fatalf("autocommit ATTACH did not register tpd_2 immediately")
	}
}
