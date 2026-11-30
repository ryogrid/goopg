// Package testport — D-004 subscription TAP test ports (M0094-0004).
//
// Run all:
//
//	go test -v -run TestPort_Subscription ./internal/testport/
//
// Run one:
//
//	go test -v -run TestPort_Subscription026Stats ./internal/testport/
package testport

import (
	"bytes"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/access/transam/xlog"
)

// TestPort_Subscription026Stats ports postgres/src/test/subscription/t/026_stats.pl
// Upstream: verifies pg_stat_subscription and pg_stat_replication are populated
// during active replication — subenabled=t, received_lsn non-zero,
// last_msg_receipt_time non-null.
//
// Adaptation: pg_stat_subscription is backed by wal.Subscribers (in-process
// registry). This port registers a wal.Subscriber, drives messages through
// ApplyWorker.SetStatHandle, and verifies that after a commit:
// - received_lsn is non-zero (AdvanceReceivedLSN fired on C message)
// - last_msg_receipt_time is non-zero (MarkMessage fired on each frame)
// - Subscribers.Snapshot() returns the expected entry
// This confirms the observability path that pg_stat_subscription renders.
func TestPort_Subscription026Stats(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping subscription stats test in short mode")
	}
	// upstream: postgres/src/test/subscription/t/026_stats.pl

	tabCols := []catalog.Column{
		{Name: "id", Type: catalog.Type{Name: "int4"}, Ordinal: 0},
	}
	pubCat, pubRel, snap := subMakePub(t, "stat_t", tabCols)
	sub := newSubDB(t)
	if _, err := sub.cat.CreateTable(parser.ObjectName{Name: "stat_t"}, tabCols); err != nil {
		t.Fatal(err)
	}
	_ = pubCat
	w := executor.NewApplyWorker(sub.cat, sub.pool, sub.txnMgr)

	// Register a subscriber in the stats registry (mirrors LogicalReceiver.Run()
	// calling subs.Register on startup). pg_stat_subscription renders this as a row.
	subs := xlog.NewSubscribers()
	handle := subs.Register(xlog.SubscriberState{
		SubID:   42,
		SubName: "sub_stats_test",
	})
	defer subs.Unregister(handle)
	w.SetStatHandle(handle)

	// Drive an INSERT + commit through the apply worker with a non-zero EndLSN.
	const commitLSN = uint64(0xABCD)
	var buf bytes.Buffer
	po := xlog.NewPgOutput(snap, &buf)
	if err := po.Begin(storage.TransactionID(1), commitLSN); err != nil {
		t.Fatal(err)
	}
	if err := po.Change(xlog.Change{
		Kind:     xlog.ChangeInsert,
		Rel:      pubRel,
		NewTuple: subTuple1(t, 100),
	}); err != nil {
		t.Fatal(err)
	}
	if err := po.Commit(storage.TransactionID(1), commitLSN); err != nil {
		t.Fatal(err)
	}

	// Feed each message with EndLSN set so MarkMessage / AdvanceReceivedLSN fire.
	payload := buf.Bytes()
	for len(payload) > 0 {
		m, err := xlog.DecodeMessage(payload)
		if err != nil {
			t.Fatalf("DecodeMessage: %v", err)
		}
		m.EndLSN = commitLSN // simulate publisher's end-of-WAL report
		if _, err := w.ApplyMessage(m); err != nil {
			t.Fatalf("ApplyMessage(kind=%q): %v", m.Kind, err)
		}
		payload = payload[logicalRepMsgLen(m, payload):]
	}

	// Verify stats: received_lsn non-zero, last_msg_receipt_time non-null.
	states := subs.Snapshot()
	if len(states) != 1 {
		t.Fatalf("Snapshot: got %d entries, want 1", len(states))
	}
	st := states[0]
	if st.SubName != "sub_stats_test" {
		t.Errorf("SubName=%q want sub_stats_test", st.SubName)
	}
	// Mirrors upstream's check that received_lsn > 0 in pg_stat_subscription.
	if st.ReceivedLSN == 0 {
		t.Error("ReceivedLSN=0: pg_stat_subscription.received_lsn should be non-zero after commit")
	}
	// Mirrors upstream's check that last_msg_receipt_time is non-null.
	if st.LastMsgReceiptTime.IsZero() {
		t.Error("LastMsgReceiptTime is zero: pg_stat_subscription.last_msg_receipt_time should be non-null")
	}
	t.Logf("received_lsn=0x%X last_msg_receipt_time=%v",
		st.ReceivedLSN, st.LastMsgReceiptTime.Format(time.RFC3339))
}

// --- helpers shared within the subscription port tests ---

// subDB is a minimal in-process subscriber database.
type subDB struct {
	cat    catalog.Catalog
	pool   *storage.Pool
	txnMgr *transam.Manager
}

func newSubDB(t *testing.T) *subDB {
	t.Helper()
	dir := t.TempDir()
	mgr := storage.NewManager(storage.ManagerConfig{DataDir: dir})
	t.Cleanup(func() { _ = mgr.Close() })
	pool, err := storage.NewPool(mgr, storage.PoolConfig{Slots: 32})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	return &subDB{
		cat:    catalog.NewInMemory(),
		pool:   pool,
		txnMgr: transam.NewManager(),
	}
}

// subMakePub creates a publisher catalog + relation + catalog snapshot.
func subMakePub(t *testing.T, tableName string, cols []catalog.Column) (catalog.Catalog, storage.RelFileNode, *xlog.CatalogSnapshot) {
	t.Helper()
	cat := catalog.NewInMemory()
	tbl, err := cat.CreateTable(parser.ObjectName{Name: tableName}, cols)
	if err != nil {
		t.Fatal(err)
	}
	return cat, cat.RelFileNode(tbl), xlog.BuildCatalogSnapshot(cat, nil)
}

// subTuple1 encodes a single int4 column as a v0 heap tuple.
func subTuple1(t *testing.T, v int) []byte {
	t.Helper()
	body := logicalRepEncodeBody([]any{v}, []string{"int4"})
	ht := storage.NewHeapTuple(1, 0, body)
	ht.Header.SetNatts(1)
	tup, err := ht.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	return tup
}
