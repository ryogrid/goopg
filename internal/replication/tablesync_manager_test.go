package replication

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/libpq"
	"github.com/goopg/goopg/internal/access/transam/xlog"
)

// fakePublisherConn returns a ConnPair backed by an in-memory
// pre-recorded publisher response (the bytes that would arrive
// from a publisher's CopyOutResponse / CopyData* / CopyDone /
// CommandComplete / ReadyForQuery sequence) and a discard sink
// for outbound subscriber bytes. Used by the manager tests so
// they don't have to spin up real TCP.
func fakePublisherConn(t *testing.T, rows []string) *ConnPair {
	t.Helper()
	// fetch_remote_table_info's column query is answered first (one
	// column, "a"), then its relkind query (an ordinary table, "r";
	// M0149-0057b), then the COPY (M0149-0044a).
	pubBytes := append(columnQueryRespond(t, "a"), columnQueryRespond(t, "r")...)
	pubBytes = append(pubBytes, pubRespond(t, rows)...)
	return &ConnPair{
		Reader: libpq.NewFrameReader(bytes.NewReader(pubBytes)),
		Writer: libpq.NewFrameWriter(&bytes.Buffer{}),
		Close:  func() error { return nil },
	}
}

// fakeWriterPair wraps a recordingLineWriter in a WriterPair so
// the manager's close path runs.
func fakeWriterPair(rec *recordingLineWriter) *WriterPair {
	return &WriterPair{
		Writer: rec,
		Close:  func() error { return nil },
	}
}

// TestRunTableSyncManagerWalksUnsyncedRels: a subscription with
// three rels (one each at i, d, r) drives exactly two sync
// invocations (the i and d rows), producing 's' at the end of
// each. The 'r' row is skipped — the manager doesn't touch
// already-ready rels.
func TestRunTableSyncManagerWalksUnsyncedRels(t *testing.T) {
	ps := catalog.NewPubSub()
	if _, err := ps.CreateSubscription("sub1", "x", []string{"p"}, "", true); err != nil {
		t.Fatal(err)
	}
	for _, oid := range []uint32{10, 20, 30} {
		if _, err := ps.AddSubscriptionRel(ps.SubscriptionOID("sub1"), oid); err != nil {
			t.Fatal(err)
		}
	}
	// 10 stays at 'i', 20 advances to 'd', 30 walks all the way
	// to 'r' so the manager skips it.
	if _, err := ps.AdvanceSubscriptionRel(ps.SubscriptionOID("sub1"), 20, catalog.SubRelStateDataCopy, 0); err != nil {
		t.Fatal(err)
	}
	for _, st := range []string{
		catalog.SubRelStateDataCopy,
		catalog.SubRelStateSyncDone,
		catalog.SubRelStateReady,
	} {
		if _, err := ps.AdvanceSubscriptionRel(ps.SubscriptionOID("sub1"), 30, st, 0); err != nil {
			t.Fatal(err)
		}
	}

	resolveCalls := 0
	connCalls := 0
	writerCalls := 0
	writers := map[uint32]*recordingLineWriter{}

	results, err := RunTableSyncManager(context.Background(), TableSyncManagerConfig{
		PubSub:  ps,
		SubName: "sub1",
		SubOID:  ps.SubscriptionOID("sub1"),
		ResolveRel: func(oid uint32) (string, bool) {
			resolveCalls++
			return fmt.Sprintf("public.t%d", oid), true
		},
		OpenConn: func(_ context.Context, oid uint32) (*ConnPair, error) {
			connCalls++
			return fakePublisherConn(t, []string{
				fmt.Sprintf("%d\trow", oid),
			}), nil
		},
		OpenWriter: func(_ context.Context, oid uint32, _ []string) (*WriterPair, error) {
			writerCalls++
			rec := &recordingLineWriter{}
			writers[oid] = rec
			return fakeWriterPair(rec), nil
		},
	})
	if err != nil {
		t.Fatalf("RunTableSyncManager: %v", err)
	}

	// Two non-'r' rels means two visits.
	if got := len(results); got != 2 {
		t.Fatalf("results=%d want 2", got)
	}
	if resolveCalls != 2 || connCalls != 2 || writerCalls != 2 {
		t.Errorf("resolveCalls=%d connCalls=%d writerCalls=%d, all want 2",
			resolveCalls, connCalls, writerCalls)
	}

	// Both visited rels should now be at 's'.
	for _, oid := range []uint32{10, 20} {
		got, _ := ps.LookupSubscriptionRel(ps.SubscriptionOID("sub1"), oid)
		if got.State != catalog.SubRelStateSyncDone {
			t.Errorf("rel %d state=%q want s", oid, got.State)
		}
		if writers[oid].RowsInserted() != 1 {
			t.Errorf("rel %d rows=%d want 1", oid, writers[oid].RowsInserted())
		}
	}
	// The 'r' rel must be untouched.
	got, _ := ps.LookupSubscriptionRel(ps.SubscriptionOID("sub1"), 30)
	if got.State != catalog.SubRelStateReady {
		t.Errorf("rel 30 state=%q want r (manager should not touch ready rels)", got.State)
	}
	if _, opened := writers[30]; opened {
		t.Errorf("writer for ready rel 30 should never have been opened")
	}

	// Per-result bookkeeping: InitialState reflects the state
	// BEFORE the visit; FinalState reflects the state AFTER.
	for _, r := range results {
		if r.FinalState != catalog.SubRelStateSyncDone {
			t.Errorf("rel %d FinalState=%q want s", r.RelOID, r.FinalState)
		}
		if r.Err != nil {
			t.Errorf("rel %d unexpected Err=%v", r.RelOID, r.Err)
		}
		if r.Rows != 1 {
			t.Errorf("rel %d Rows=%d want 1", r.RelOID, r.Rows)
		}
	}
}

// TestRunTableSyncManagerOneFailureDoesNotAbortRest: when one
// rel's OpenConn fails, the manager records the per-rel error
// and continues to the next rel. Mirrors upstream's behaviour
// where one stuck table doesn't block the rest.
func TestRunTableSyncManagerOneFailureDoesNotAbortRest(t *testing.T) {
	ps := catalog.NewPubSub()
	if _, err := ps.CreateSubscription("sub1", "x", nil, "", true); err != nil {
		t.Fatal(err)
	}
	for _, oid := range []uint32{1, 2, 3} {
		if _, err := ps.AddSubscriptionRel(ps.SubscriptionOID("sub1"), oid); err != nil {
			t.Fatal(err)
		}
	}

	dialErr := errors.New("dial refused")
	results, err := RunTableSyncManager(context.Background(), TableSyncManagerConfig{
		PubSub:     ps,
		SubName:    "sub1",
		SubOID:  ps.SubscriptionOID("sub1"),
		ResolveRel: func(oid uint32) (string, bool) { return fmt.Sprintf("t%d", oid), true },
		OpenConn: func(_ context.Context, oid uint32) (*ConnPair, error) {
			if oid == 2 {
				return nil, dialErr
			}
			return fakePublisherConn(t, []string{"x\ty"}), nil
		},
		OpenWriter: func(_ context.Context, _ uint32, _ []string) (*WriterPair, error) {
			return fakeWriterPair(&recordingLineWriter{}), nil
		},
	})
	if err != nil {
		t.Fatalf("manager-level err=%v want nil", err)
	}
	if len(results) != 3 {
		t.Fatalf("results=%d want 3", len(results))
	}

	// rel 2 should carry the dial error; rels 1 and 3 succeed.
	var failed *TableSyncResult
	for i, r := range results {
		if r.RelOID == 2 {
			failed = &results[i]
		}
	}
	if failed == nil || !errors.Is(failed.Err, dialErr) {
		t.Errorf("failed result for rel 2 missing or wrong err: %+v", failed)
	}
	if failed.FinalState != catalog.SubRelStateInit {
		t.Errorf("failed rel 2 FinalState=%q want i (sync did not run)", failed.FinalState)
	}
	got1, _ := ps.LookupSubscriptionRel(ps.SubscriptionOID("sub1"), 1)
	got3, _ := ps.LookupSubscriptionRel(ps.SubscriptionOID("sub1"), 3)
	if got1.State != catalog.SubRelStateSyncDone || got3.State != catalog.SubRelStateSyncDone {
		t.Errorf("siblings of failed rel didn't reach s: 1=%q 3=%q", got1.State, got3.State)
	}
	got2, _ := ps.LookupSubscriptionRel(ps.SubscriptionOID("sub1"), 2)
	if got2.State != catalog.SubRelStateInit {
		t.Errorf("failed rel 2 state=%q want i (no advance on conn failure)", got2.State)
	}
}

// TestRunTableSyncManagerUnresolvedRelnameSkips: a rel whose
// ResolveRel returns ok=false produces a per-rel error and is
// left in its original state.
func TestRunTableSyncManagerUnresolvedRelnameSkips(t *testing.T) {
	ps := catalog.NewPubSub()
	if _, err := ps.CreateSubscription("sub1", "x", nil, "", true); err != nil {
		t.Fatal(err)
	}
	if _, err := ps.AddSubscriptionRel(ps.SubscriptionOID("sub1"), 42); err != nil {
		t.Fatal(err)
	}

	connOpened := false
	results, err := RunTableSyncManager(context.Background(), TableSyncManagerConfig{
		PubSub:     ps,
		SubName:    "sub1",
		SubOID:  ps.SubscriptionOID("sub1"),
		ResolveRel: func(_ uint32) (string, bool) { return "", false },
		OpenConn: func(_ context.Context, _ uint32) (*ConnPair, error) {
			connOpened = true
			return nil, errors.New("should not dial")
		},
		OpenWriter: func(_ context.Context, _ uint32, _ []string) (*WriterPair, error) {
			return fakeWriterPair(&recordingLineWriter{}), nil
		},
	})
	if err != nil {
		t.Fatalf("manager err=%v", err)
	}
	if connOpened {
		t.Errorf("OpenConn called for unresolved rel; should bail before dialling")
	}
	if len(results) != 1 || results[0].Err == nil {
		t.Errorf("results=%+v want one with non-nil Err", results)
	}
	got, _ := ps.LookupSubscriptionRel(ps.SubscriptionOID("sub1"), 42)
	if got.State != catalog.SubRelStateInit {
		t.Errorf("state=%q want i (no advance on resolve failure)", got.State)
	}
}

// TestRunTableSyncManagerRegistersStatHandle: when OpenStat is
// supplied, each visited rel gets a *wal.Subscriber registered
// (visible in subs.Snapshot during sync, absent after). The
// CopyData frames flowing through RunTableSync stamp the
// per-rel last_msg_receipt_time so an operator selecting
// pg_stat_subscription mid-sync sees freshness.
func TestRunTableSyncManagerRegistersStatHandle(t *testing.T) {
	ps := catalog.NewPubSub()
	if _, err := ps.CreateSubscription("sub1", "x", nil, "", true); err != nil {
		t.Fatal(err)
	}
	if _, err := ps.AddSubscriptionRel(ps.SubscriptionOID("sub1"), 16400); err != nil {
		t.Fatal(err)
	}

	subs := xlog.NewSubscribers()
	// Capture the snapshot mid-sync via a probe inside the
	// LineWriter — at PushLine time the registry must show one
	// active tablesync row.
	var midSnapshot []xlog.SubscriberState
	probe := &probingLineWriter{onPush: func() { midSnapshot = subs.Snapshot() }}

	results, err := RunTableSyncManager(context.Background(), TableSyncManagerConfig{
		PubSub:     ps,
		SubName:    "sub1",
		SubOID:  ps.SubscriptionOID("sub1"),
		ResolveRel: func(_ uint32) (string, bool) { return "public.t", true },
		OpenConn: func(_ context.Context, _ uint32) (*ConnPair, error) {
			return fakePublisherConn(t, []string{"1\trow"}), nil
		},
		OpenWriter: func(_ context.Context, _ uint32, _ []string) (*WriterPair, error) {
			return &WriterPair{Writer: probe, Close: func() error { return nil }}, nil
		},
		OpenStat: func(_ context.Context, relOID uint32) (*StatPair, error) {
			h := subs.Register(xlog.SubscriberState{
				SubID:      42,
				SubName:    "sub1",
				WorkerType: xlog.SubscriberWorkerTablesync,
				PID:        9000,
				LeaderPID:  1000,
				RelOID:     relOID,
			})
			return &StatPair{Stat: h, Close: func() error { subs.Unregister(h); return nil }}, nil
		},
	})
	if err != nil {
		t.Fatalf("RunTableSyncManager: %v", err)
	}
	if len(results) != 1 || results[0].Err != nil {
		t.Fatalf("results=%+v want 1 success", results)
	}
	if len(midSnapshot) != 1 {
		t.Fatalf("mid-sync registry len=%d want 1 tablesync row", len(midSnapshot))
	}
	if midSnapshot[0].RelOID != 16400 {
		t.Errorf("mid-sync rel=%d want 16400", midSnapshot[0].RelOID)
	}
	if midSnapshot[0].WorkerType != xlog.SubscriberWorkerTablesync {
		t.Errorf("mid-sync worker_type=%q want tablesync", midSnapshot[0].WorkerType)
	}
	// MarkMessage in RunTableSync should have stamped
	// last_msg_receipt_time during the CopyData frame.
	if midSnapshot[0].LastMsgReceiptTime.IsZero() {
		t.Errorf("mid-sync LastMsgReceiptTime is zero; CopyData frames should stamp it")
	}
	// After the manager closes the StatPair, the entry must
	// vanish so the registry never accrues stale tablesync rows.
	if got := subs.Snapshot(); len(got) != 0 {
		t.Errorf("post-sync registry=%+v want empty (manager must Close StatPair)", got)
	}
}

// probingLineWriter wraps recordingLineWriter with a callback
// that fires at PushLine entry — used by tests that need to
// observe registry/state in mid-sync, not just before/after.
type probingLineWriter struct {
	rec    recordingLineWriter
	onPush func()
}

func (p *probingLineWriter) PushLine(line []byte) error {
	if p.onPush != nil {
		p.onPush()
	}
	return p.rec.PushLine(line)
}

func (p *probingLineWriter) RowsInserted() int64 { return p.rec.RowsInserted() }

// TestRunTableSyncManagerStatClosedOnFailure: when the per-rel
// sync fails, the StatPair's Close still runs so the registry
// doesn't accrue zombie rows.
func TestRunTableSyncManagerStatClosedOnFailure(t *testing.T) {
	ps := catalog.NewPubSub()
	if _, err := ps.CreateSubscription("sub1", "x", nil, "", true); err != nil {
		t.Fatal(err)
	}
	if _, err := ps.AddSubscriptionRel(ps.SubscriptionOID("sub1"), 1); err != nil {
		t.Fatal(err)
	}

	subs := xlog.NewSubscribers()
	results, err := RunTableSyncManager(context.Background(), TableSyncManagerConfig{
		PubSub:     ps,
		SubName:    "sub1",
		SubOID:  ps.SubscriptionOID("sub1"),
		ResolveRel: func(_ uint32) (string, bool) { return "t", true },
		OpenConn: func(_ context.Context, _ uint32) (*ConnPair, error) {
			// Force RunTableSync to fail by returning an
			// out-of-shape publisher response (RowDescription
			// before CopyOutResponse — TableSync rejects this).
			var pubOut bytes.Buffer
			w := libpq.NewFrameWriter(&pubOut)
			w.WriteRowDescription(nil)
			w.Flush()
			return &ConnPair{
				Reader: libpq.NewFrameReader(bytes.NewReader(pubOut.Bytes())),
				Writer: libpq.NewFrameWriter(&bytes.Buffer{}),
				Close:  func() error { return nil },
			}, nil
		},
		OpenWriter: func(_ context.Context, _ uint32, _ []string) (*WriterPair, error) {
			return fakeWriterPair(&recordingLineWriter{}), nil
		},
		OpenStat: func(_ context.Context, relOID uint32) (*StatPair, error) {
			h := subs.Register(xlog.SubscriberState{
				SubName: "sub1", WorkerType: xlog.SubscriberWorkerTablesync, RelOID: relOID,
			})
			return &StatPair{Stat: h, Close: func() error { subs.Unregister(h); return nil }}, nil
		},
	})
	if err != nil {
		t.Fatalf("manager err=%v", err)
	}
	if len(results) != 1 || results[0].Err == nil {
		t.Fatalf("results=%+v want one failed entry", results)
	}
	if got := subs.Snapshot(); len(got) != 0 {
		t.Errorf("registry=%+v want empty after failed sync (StatPair.Close must still run)", got)
	}
}

// TestRunTableSyncManagerNoUnsyncedRelsReturnsEmpty: an all-`r`
// subscription produces no results and never invokes any
// callback.
func TestRunTableSyncManagerNoUnsyncedRelsReturnsEmpty(t *testing.T) {
	ps := catalog.NewPubSub()
	if _, err := ps.CreateSubscription("sub1", "x", nil, "", true); err != nil {
		t.Fatal(err)
	}
	if _, err := ps.AddSubscriptionRel(ps.SubscriptionOID("sub1"), 99); err != nil {
		t.Fatal(err)
	}
	for _, st := range []string{
		catalog.SubRelStateDataCopy,
		catalog.SubRelStateSyncDone,
		catalog.SubRelStateReady,
	} {
		if _, err := ps.AdvanceSubscriptionRel(ps.SubscriptionOID("sub1"), 99, st, 0); err != nil {
			t.Fatal(err)
		}
	}

	results, err := RunTableSyncManager(context.Background(), TableSyncManagerConfig{
		PubSub:     ps,
		SubName:    "sub1",
		SubOID:  ps.SubscriptionOID("sub1"),
		ResolveRel: func(_ uint32) (string, bool) { t.Fatal("ResolveRel should not be called"); return "", false },
		OpenConn:   func(_ context.Context, _ uint32) (*ConnPair, error) { t.Fatal("OpenConn should not be called"); return nil, nil },
		OpenWriter: func(_ context.Context, _ uint32, _ []string) (*WriterPair, error) { t.Fatal("OpenWriter should not be called"); return nil, nil },
	})
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	if len(results) != 0 {
		t.Errorf("results=%v want empty", results)
	}
}

// columnQueryRespond scripts the publisher's reply to FetchRemoteColumns:
// one DataRow per column name, CommandComplete, ReadyForQuery.
func columnQueryRespond(t *testing.T, cols ...string) []byte {
	t.Helper()
	var out bytes.Buffer
	w := libpq.NewFrameWriter(&out)
	for _, c := range cols {
		if err := w.WriteDataRow([][]byte{[]byte(c)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.WriteCommandComplete(fmt.Sprintf("SELECT %d", len(cols))); err != nil {
		t.Fatal(err)
	}
	if err := w.WriteReadyForQuery(libpq.TxStatusIdle); err != nil {
		t.Fatal(err)
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// TestRunTableSyncManagerFailedCopyAborts pins M0149-0071a: a table copy
// that fails partway (a row the writer rejects — on goopg's subscriber, a
// unique violation) aborts the copy's transaction instead of committing
// it, as the tablesync worker's ERROR aborts its transaction; a copy that
// succeeds still commits. The manager used to close (commit) a failed copy,
// so the rows before the failure — and the rejected row's heap tuple —
// survived.
func TestRunTableSyncManagerFailedCopyAborts(t *testing.T) {
	ps := catalog.NewPubSub()
	if _, err := ps.CreateSubscription("sub1", "x", nil, "", true); err != nil {
		t.Fatal(err)
	}
	for _, oid := range []uint32{1, 2} {
		if _, err := ps.AddSubscriptionRel(ps.SubscriptionOID("sub1"), oid); err != nil {
			t.Fatal(err)
		}
	}
	dup := errors.New("duplicate key value violates unique constraint")
	commits, aborts := map[uint32]int{}, map[uint32]int{}
	results, err := RunTableSyncManager(context.Background(), TableSyncManagerConfig{
		PubSub:     ps,
		SubName:    "sub1",
		SubOID:  ps.SubscriptionOID("sub1"),
		ResolveRel: func(oid uint32) (string, bool) { return fmt.Sprintf("t%d", oid), true },
		OpenConn: func(_ context.Context, _ uint32) (*ConnPair, error) {
			return fakePublisherConn(t, []string{"1", "2"}), nil
		},
		OpenWriter: func(_ context.Context, oid uint32, _ []string) (*WriterPair, error) {
			rec := &recordingLineWriter{}
			if oid == 2 {
				rec.failOnRow, rec.failErr = 2, dup
			}
			return &WriterPair{
				Writer: rec,
				Close:  func() error { commits[oid]++; return nil },
				Abort:  func() { aborts[oid]++ },
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("manager-level err=%v want nil", err)
	}
	for _, r := range results {
		if r.RelOID == 2 && !errors.Is(r.Err, dup) {
			t.Errorf("rel 2 err = %v, want the writer's error", r.Err)
		}
	}
	if commits[1] != 1 || aborts[1] != 0 {
		t.Errorf("good copy: commits=%d aborts=%d, want 1/0", commits[1], aborts[1])
	}
	if commits[2] != 0 || aborts[2] != 1 {
		t.Errorf("failed copy: commits=%d aborts=%d, want 0/1", commits[2], aborts[2])
	}
}
