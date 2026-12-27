package executor

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/access/transam/xlog"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// TestApplyWorkerSkipTransaction pins M0149-0071b against PG 18.3's
// maybe_start_skipping_changes / stop_skipping_changes /
// clear_subscription_skip_lsn and apply_error_callback (worker.c),
// errdetail_apply_conflict (conflict.c):
//   - a conflicting change's ERROR carries the CONTEXT naming the
//     subscription's origin, the message type, the target relation, the
//     remote transaction and its finish LSN; with track_commit_timestamp the
//     DETAIL names who last modified the local row (locally, an origin by
//     name, or an origin that no longer exists) and when;
//   - with subskiplsn equal to a transaction's finish LSN its changes are not
//     applied, "logical replication starts / completed skipping transaction
//     at LSN X/Y" is logged and subskiplsn is cleared (and persisted);
//   - a subskiplsn that names another transaction is cleared at the next
//     commit with the WARNING "skip-LSN of subscription ... cleared".
func TestApplyWorkerSkipTransaction(t *testing.T) {
	subCtx, subCat, subCleanup := newStorageFixture(t)
	defer subCleanup()
	subTbl, _ := subCat.LookupTable(parser.ObjectName{Name: "items"})
	if _, err := subCat.(*catalog.InMemory).CreateIndex(parser.ObjectName{Name: "items_pkey"}, subTbl, []string{"id"}, true, "btree", true); err != nil {
		t.Fatal(err)
	}
	rel := subCat.RelFileNode(subTbl)
	subCtx.TxnMgr.SetTrackCommitTimestamp(true)

	relMsg := &xlog.DecodedMessage{Kind: 'R', Relation: &xlog.DecodedRelation{
		OID: rel.RelOid, Schema: "public", Name: "items",
		Columns: []xlog.DecodedAttr{{Name: "id", TypeOID: 23, Flags: 1}, {Name: "label", TypeOID: 25}},
	}}
	col := func(v string) xlog.DecodedColumn { return xlog.DecodedColumn{Status: 't', Bytes: []byte(v)} }
	ins := func(id string) *xlog.DecodedMessage {
		return &xlog.DecodedMessage{Kind: 'I', RelOID: rel.RelOid, NewTuple: []xlog.DecodedColumn{col(id), col("x")}}
	}
	count := func() int {
		tx, _ := subCtx.TxnMgr.Begin(0)
		defer subCtx.TxnMgr.Rollback(tx)
		snap, _ := subCtx.TxnMgr.SnapshotFor(tx)
		sc := NewContext()
		sc.Pool, sc.Catalog, sc.TxnMgr, sc.Tx, sc.Snap = subCtx.Pool, subCat, subCtx.TxnMgr, tx, snap
		scan := newSeqScanOp(&optimizer.SeqScan{Table: subTbl})
		if err := scan.Open(sc); err != nil {
			t.Fatal(err)
		}
		defer scan.Close()
		rows, err := drainScan(scan)
		if err != nil {
			t.Fatal(err)
		}
		return len(rows)
	}

	// A local transaction (no origin) writes id 1.
	local := NewApplyWorker(subCat, subCtx.Pool, subCtx.TxnMgr)
	defer local.SafeRollback()
	for _, m := range []*xlog.DecodedMessage{{Kind: 'B', XID: 50, CommitLSN: 0x50}, relMsg, ins("1"), {Kind: 'C', CommitLSN: 0x50, EndLSN: 0x50}} {
		if _, err := local.ApplyMessage(m); err != nil {
			t.Fatalf("local %c: %v", m.Kind, err)
		}
	}

	ps := catalog.NewPubSub()
	sub, err := ps.CreateSubscription("sub1", "x", []string{"p"}, "", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ps.AddSubscriptionRel(ps.SubscriptionOID("sub1"), rel.RelOid); err != nil {
		t.Fatal(err)
	}
	for _, st := range []string{catalog.SubRelStateDataCopy, catalog.SubRelStateSyncDone, catalog.SubRelStateReady} {
		if _, err := ps.AdvanceSubscriptionRel(ps.SubscriptionOID("sub1"), rel.RelOid, st, 1); err != nil {
			t.Fatal(err)
		}
	}
	var logBuf bytes.Buffer
	var persisted []uint64
	w := NewApplyWorker(subCat, subCtx.Pool, subCtx.TxnMgr)
	w.SetSubscriptionContext(ps, ps.SubscriptionOID("sub1"))
	w.SetLogger(slog.New(slog.NewTextHandler(&logBuf, nil)))
	w.SetPersistSubscription(func(s catalog.Subscription) { persisted = append(persisted, s.SkipLSN) })
	defer w.SafeRollback()

	// Remote transaction 700 (finish LSN 0/1A0) inserts id 1 again: the
	// conflict names the local row's origin and the transaction.
	if _, err := w.ApplyMessage(&xlog.DecodedMessage{Kind: 'B', XID: 700, CommitLSN: 0x1A0}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.ApplyMessage(relMsg); err != nil {
		t.Fatal(err)
	}
	_, err = w.ApplyMessage(ins("1"))
	var ee *ExecError
	if !errors.As(err, &ee) {
		t.Fatalf("conflicting insert: err = %v, want a conflict", err)
	}
	wantCtx := fmt.Sprintf(`processing remote data for replication origin "pg_%d" during message type "INSERT" for replication target relation "public.items" in transaction 700, finished at 0/1A0`, sub.OID)
	if ee.Context != wantCtx {
		t.Errorf("CONTEXT = %q\nwant %q", ee.Context, wantCtx)
	}
	if !strings.Contains(ee.Detail, `Key already exists in unique index "items_pkey", modified locally in transaction `) || !strings.Contains(ee.Detail, " at ") {
		t.Errorf("DETAIL = %q, want the locally-modified commit-timestamp form", ee.Detail)
	}
	if !strings.Contains(logBuf.String(), "CONTEXT:  processing remote data") {
		t.Errorf("server log lacks the CONTEXT line:\n%s", logBuf.String())
	}
	w.SafeRollback()

	// ALTER SUBSCRIPTION ... SKIP (lsn = '0/1A0'): the transaction is
	// received again and skipped; the next one applies.
	if err := ps.SetSubscriptionSkipLSN("sub1", 0x1A0); err != nil {
		t.Fatal(err)
	}
	for _, m := range []*xlog.DecodedMessage{
		{Kind: 'B', XID: 700, CommitLSN: 0x1A0}, relMsg, ins("1"), ins("2"), {Kind: 'C', CommitLSN: 0x1A0, EndLSN: 0x1B0},
		{Kind: 'B', XID: 701, CommitLSN: 0x2A0}, ins("3"), {Kind: 'C', CommitLSN: 0x2A0, EndLSN: 0x2B0},
	} {
		if _, err := w.ApplyMessage(m); err != nil {
			t.Fatalf("%c after SKIP: %v", m.Kind, err)
		}
	}
	if n := count(); n != 2 {
		t.Errorf("rows = %d, want 2 (local 1 + remote 3; transaction 700 skipped)", n)
	}
	logs := logBuf.String()
	for _, want := range []string{"logical replication starts skipping transaction at LSN 0/1A0", "logical replication completed skipping transaction at LSN 0/1A0"} {
		if !strings.Contains(logs, want) {
			t.Errorf("missing log %q:\n%s", want, logs)
		}
	}
	if cur, _ := ps.LookupSubscription("sub1"); cur.SkipLSN != 0 {
		t.Errorf("subskiplsn = %X after the skip, want 0", cur.SkipLSN)
	}
	if len(persisted) != 1 || persisted[0] != 0 {
		t.Errorf("persisted subskiplsn = %v, want one cleared row", persisted)
	}

	// A subskiplsn naming another transaction is cleared at the next commit
	// with a WARNING; that transaction still applies.
	if err := ps.SetSubscriptionSkipLSN("sub1", 0x999); err != nil {
		t.Fatal(err)
	}
	for _, m := range []*xlog.DecodedMessage{{Kind: 'B', XID: 702, CommitLSN: 0x3A0}, ins("4"), {Kind: 'C', CommitLSN: 0x3A0, EndLSN: 0x3B0}} {
		if _, err := w.ApplyMessage(m); err != nil {
			t.Fatalf("%c: %v", m.Kind, err)
		}
	}
	if n := count(); n != 3 {
		t.Errorf("rows = %d, want 3", n)
	}
	if !strings.Contains(logBuf.String(), `skip-LSN of subscription \"sub1\" cleared`) ||
		!strings.Contains(logBuf.String(), "Remote transaction's finish WAL location (LSN) 0/3A0 did not match skip-LSN 0/999.") {
		t.Errorf("missing the mismatched-skip WARNING:\n%s", logBuf.String())
	}
	if cur, _ := ps.LookupSubscription("sub1"); cur.SkipLSN != 0 {
		t.Errorf("subskiplsn = %X, want 0", cur.SkipLSN)
	}
}

// TestConflictKeyExistsDetailOrigins pins errdetail_apply_conflict's three
// commit-timestamp forms (conflict.c): modified locally, modified by origin
// "name", modified by a non-existent origin (e.g. a finished table sync's
// origin, TableSyncOrigin). M0149-0071b.
func TestConflictKeyExistsDetailOrigins(t *testing.T) {
	ctx, _, cleanup := newStorageFixture(t)
	defer cleanup()
	ctx.TxnMgr.SetTrackCommitTimestamp(true)
	commitWith := func(origin uint16) uint32 {
		tx, err := ctx.TxnMgr.Begin(0)
		if err != nil {
			t.Fatal(err)
		}
		if origin != 0 {
			ctx.TxnMgr.SetTxnOrigin(tx, origin)
		}
		xid, err := ctx.TxnMgr.AssignXID(tx)
		if err != nil {
			t.Fatal(err)
		}
		if err := ctx.TxnMgr.Commit(tx); err != nil {
			t.Fatal(err)
		}
		return uint32(xid)
	}
	named := uint16(4242)
	replOriginNames.Store(named, "pg_4241")
	defer replOriginNames.Delete(named)
	for _, tc := range []struct {
		origin uint16
		want   string
	}{
		{0, `Key already exists in unique index "i", modified locally in transaction %d at `},
		{named, `Key already exists in unique index "i", modified by origin "pg_4241" in transaction %d at `},
		{TableSyncOrigin(), `Key already exists in unique index "i", modified by a non-existent origin in transaction %d at `},
	} {
		xid := commitWith(tc.origin)
		got := conflictKeyExistsDetail(ctx, "i", xid)
		if !strings.HasPrefix(got, fmt.Sprintf(tc.want, xid)) {
			t.Errorf("origin %d: %q, want prefix %q", tc.origin, got, fmt.Sprintf(tc.want, xid))
		}
	}
	// Without track_commit_timestamp only the transaction is named.
	ctx.TxnMgr.SetTrackCommitTimestamp(false)
	if got := conflictKeyExistsDetail(ctx, "i", 12345); got != `Key already exists in unique index "i", modified in transaction 12345.` {
		t.Errorf("untracked: %q", got)
	}
}

// TestXlogMissingValueText pins the executor's attmissingval renderer for
// the logical decoder (M0149-0073d): the fast-path default's text output,
// none for a column without one.
func TestXlogMissingValueText(t *testing.T) {
	got, ok := xlog.MissingValueText(nil, 0, catalog.Column{Name: "b", Type: catalog.Type{Name: "bool"}, MissingValue: NewBoolDatum(false)})
	if !ok || got != "f" {
		t.Errorf("bool false: %q %v, want f", got, ok)
	}
	if _, ok := xlog.MissingValueText(nil, 0, catalog.Column{Name: "c", Type: catalog.Type{Name: "int4"}}); ok {
		t.Error("a column without a missing value reported one")
	}
}
