package executor

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/access/transam/xlog"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/storage/lmgr"
)

// TestApplyWorkerAppliesStreamedTransactions pins M0149-0063b against PG
// 18.3's apply_handle_stream_start / _stop / _commit / _abort: the changes
// of a streamed transaction (sent in segments, each change carrying the
// xid after its kind byte, other transactions in between) are spooled and
// applied only at its stream commit, in one transaction; a stream abort
// discards them. The frames are goopg's own pgoutput stream output, read
// back the way the receiver reads them (DecodeMessageInStream with the
// stream state tracked across messages).
func TestApplyWorkerAppliesStreamedTransactions(t *testing.T) {
	runStreamApply(t, false)
}

// TestApplyWorkerParallelAppliesStreamedTransactions is the streaming =
// parallel twin (M0149-0063c, applyparallelworker.c): each streamed
// transaction goes to a parallel apply worker that applies its changes as
// the segments arrive, in its own (uncommitted) transaction, and commits
// at the stream commit; the results match the spooled path, and the
// worker logs PG's DEBUG1 lines ("applied N changes in the streaming
// chunk", "finished processing the STREAM COMMIT / ABORT command").
func TestApplyWorkerParallelAppliesStreamedTransactions(t *testing.T) {
	logs := runStreamApply(t, true)
	for _, want := range []string{
		"applied 1 changes in the streaming chunk",
		"finished processing the STREAM ABORT command",
		"finished processing the STREAM COMMIT command",
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("parallel apply log lacks %q:\n%s", want, logs)
		}
	}
}

func runStreamApply(t *testing.T, parallel bool) string {
	t.Helper()
	_, pubCat, pubCleanup := newStorageFixture(t)
	defer pubCleanup()
	pubTbl, _ := pubCat.LookupTable(parser.ObjectName{Name: "items"})
	snap := xlog.BuildCatalogSnapshot(pubCat.(*catalog.InMemory), nil)
	rel := pubCat.RelFileNode(pubTbl)
	tuple := func(id int, label string) []byte {
		return wrapAsHeapTuple(t, encodeBodyV0([]any{id, label}, []string{"int4", "text"}), 2)
	}
	ins := func(id int, label string) xlog.Change {
		return xlog.Change{Kind: xlog.ChangeInsert, Rel: rel, NewTuple: tuple(id, label)}
	}

	// Each Write is one pgoutput message (the walsender sends one per
	// CopyData), so record them separately.
	fw := &frameWriter{}
	po := xlog.NewPgOutput(snap, fw)
	po.SetStreaming(true, false)
	for _, s := range []func() error{
		func() error { return po.StreamStart(500, true) },
		func() error { return po.Change(ins(1, "s1")) },
		func() error { return po.StreamStop() },
		// An ordinary transaction between the segments.
		func() error { return po.Begin(501, 0x150) },
		func() error { return po.Change(ins(9, "plain")) },
		func() error { return po.Commit(501, 0x150) },
		func() error { return po.StreamStart(500, false) },
		func() error { return po.Change(ins(2, "s2")) },
		func() error { return po.StreamStop() },
		// A second streamed transaction that aborts.
		func() error { return po.StreamStart(502, true) },
		func() error { return po.Change(ins(3, "aborted")) },
		func() error { return po.StreamStop() },
		func() error { return po.StreamAbort(502, 502, 0x170) },
		func() error { return po.StreamCommit(500, 0x200) },
	} {
		if err := s(); err != nil {
			t.Fatal(err)
		}
		fw.marks = append(fw.marks, len(fw.frames))
	}
	frames := fw.frames

	subCtx, subCat, subCleanup := newStorageFixture(t)
	defer subCleanup()
	subTbl, _ := subCat.LookupTable(parser.ObjectName{Name: "items"})
	w := NewApplyWorker(subCat, subCtx.Pool, subCtx.TxnMgr)
	defer w.SafeRollback()
	var logBuf bytes.Buffer
	w.SetLogger(slog.New(slog.NewTextHandler(&syncWriter{w: &logBuf}, &slog.HandlerOptions{Level: slog.LevelDebug})))
	w.SetStreamingParallel(parallel)

	count := func() string {
		tx, _ := subCtx.TxnMgr.Begin(0)
		defer subCtx.TxnMgr.Rollback(tx)
		snap2, _ := subCtx.TxnMgr.SnapshotFor(tx)
		sc := NewContext()
		sc.Pool, sc.Catalog, sc.TxnMgr, sc.Tx, sc.Snap = subCtx.Pool, subCat, subCtx.TxnMgr, tx, snap2
		scan := newSeqScanOp(&optimizer.SeqScan{Table: subTbl})
		if err := scan.Open(sc); err != nil {
			t.Fatal(err)
		}
		defer scan.Close()
		rows, err := drainScan(scan)
		if err != nil {
			t.Fatal(err)
		}
		ids := make([]int, 0, len(rows))
		for _, r := range rows {
			ids = append(ids, int(r[0].Int))
		}
		sort.Ints(ids)
		out := make([]string, len(ids))
		for i, id := range ids {
			out[i] = strconv.Itoa(id)
		}
		return strings.Join(out, ",")
	}
	inStream := false
	var commitLSN uint64
	for i, f := range frames {
		// pgoutputMessageLength knows only the plain kinds, so each frame
		// is exactly one message here.
		m, err := xlog.DecodeMessageInStream(f, inStream, false)
		if err != nil {
			t.Fatalf("frame %d (%q): %v", i, f[0], err)
		}
		switch m.Kind {
		case 'S':
			inStream = true
		case 'E':
			inStream = false
		}
		lsn, err := w.ApplyMessage(m)
		if err != nil {
			t.Fatalf("ApplyMessage(%q): %v\nLOG %s", m.Kind, err, logBuf.String())
		}
		if lsn != 0 {
			commitLSN = lsn
		}
		if i == fw.marks[12]-1 { // after the abort, before the stream commit
			if got := count(); got != "9" {
				t.Errorf("before the stream commit: rows %q, want only the plain transaction's 9", got)
			}
		}
	}
	if got := count(); got != "1,2,9" {
		t.Errorf("after the stream commit: rows %q, want 1,2,9 (the aborted stream's 3 discarded)", got)
	}
	if commitLSN != 0x200 {
		t.Errorf("stream commit LSN = %#x, want 0x200", commitLSN)
	}
	return logBuf.String()
}

// syncWriter serialises writes from the leader and parallel workers.
type syncWriter struct {
	mu sync.Mutex
	w  *bytes.Buffer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

// frameWriter records each Write as one frame.
type frameWriter struct {
	frames [][]byte
	marks  []int // len(frames) after each step
}

func (f *frameWriter) Write(p []byte) (int, error) {
	f.frames = append(f.frames, append([]byte(nil), p...))
	return len(p), nil
}

// TestApplyWorkerParallelDeadlockDetected pins M0149-0063c's first 015
// deadlock against PG 18.3 (applyparallelworker.c, the "deadlock between
// the leader and a parallel apply worker" case): a parallel worker holds a
// streamed transaction's uncommitted row and waits for the leader's next
// message, while the leader applies another transaction inserting the
// same unique key and so waits for the worker. That is a cycle; the leader
// reports "deadlock detected" (40P01) instead of waiting forever — before
// the apply insert waited on no in-progress inserter at all and the two
// transactions both committed the key.
func TestApplyWorkerParallelDeadlockDetected(t *testing.T) {
	_, pubCat, pubCleanup := newStorageFixture(t)
	defer pubCleanup()
	pubTbl, _ := pubCat.LookupTable(parser.ObjectName{Name: "items"})
	snap := xlog.BuildCatalogSnapshot(pubCat.(*catalog.InMemory), nil)
	rel := pubCat.RelFileNode(pubTbl)
	tuple := func(id int, label string) []byte {
		return wrapAsHeapTuple(t, encodeBodyV0([]any{id, label}, []string{"int4", "text"}), 2)
	}
	fw := &frameWriter{}
	po := xlog.NewPgOutput(snap, fw)
	po.SetStreaming(true, true)
	for _, s := range []func() error{
		func() error { return po.StreamStart(600, true) },
		func() error {
			return po.Change(xlog.Change{Kind: xlog.ChangeInsert, Rel: rel, NewTuple: tuple(1, "streamed")})
		},
		func() error { return po.StreamStop() },
	} {
		if err := s(); err != nil {
			t.Fatal(err)
		}
	}
	streamFrames := len(fw.frames)
	for _, s := range []func() error{
		func() error { return po.Begin(601, 0x300) },
		func() error {
			return po.Change(xlog.Change{Kind: xlog.ChangeInsert, Rel: rel, NewTuple: tuple(1, "plain")})
		},
	} {
		if err := s(); err != nil {
			t.Fatal(err)
		}
	}

	subCtx, subCat, subCleanup := newStorageFixture(t)
	defer subCleanup()
	if err := runDDL(t, subCtx, "CREATE UNIQUE INDEX items_id_key ON items (id)"); err != nil {
		t.Fatal(err)
	}
	w := NewApplyWorker(subCat, subCtx.Pool, subCtx.TxnMgr)
	defer w.SafeRollback()
	w.SetStreamingParallel(true)

	inStream := false
	apply := func(f []byte) error {
		m, err := xlog.DecodeMessageInStream(f, inStream, true)
		if err != nil {
			t.Fatal(err)
		}
		switch m.Kind {
		case 'S':
			inStream = true
		case 'E':
			inStream = false
		}
		_, err = w.ApplyMessage(m)
		return err
	}
	for _, f := range fw.frames[:streamFrames] {
		if err := apply(f); err != nil {
			t.Fatal(err)
		}
	}
	// Wait until the worker applied the chunk and waits for the leader
	// (015 waits for "applied N changes in the streaming chunk").
	pa := w.paWorkers[600]
	if pa == nil {
		t.Fatal("no parallel apply worker for the streamed transaction")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		xid := w.txnMgr.XIDOfHandle(transam.TxnHandle(pa.handle.Load()))
		wfgMu.Lock()
		_, idle := waitForGraph[xid]
		wfgMu.Unlock()
		if xid != 0 && idle {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the parallel worker never went idle")
		}
		time.Sleep(5 * time.Millisecond)
	}
	var err error
	for _, f := range fw.frames[streamFrames:] {
		if err = apply(f); err != nil {
			break
		}
	}
	var ee *ExecError
	if !errors.As(err, &ee) || ee.Code != "40P01" || ee.Message != "deadlock detected" {
		t.Fatalf("leader's conflicting insert: err = %v, want 40P01 deadlock detected", err)
	}
}

// TestApplyWorkerStreamedSubtransactionAbort pins M0149-0066 against PG
// 18.3's apply_handle_stream_abort for a subtransaction: the rolled-back
// subtransaction's changes, and every change after its first one, are
// discarded while the rest of the streamed transaction commits — from the
// spool under streaming = on (stream_abort_internal truncates the file at
// the subxact's first offset) and in the parallel apply worker under
// streaming = parallel (pa_stream_abort → RollbackToSavepoint). The
// parallel worker used to fail the whole transaction with "rolling back
// subtransaction … is not supported" and the apply worker restarted in a
// loop (018_stream_subxact_abort.pl).
func TestApplyWorkerStreamedSubtransactionAbort(t *testing.T) {
	for _, parallel := range []bool{false, true} {
		name := "spooled"
		if parallel {
			name = "parallel"
		}
		t.Run(name, func(t *testing.T) {
			_, pubCat, pubCleanup := newStorageFixture(t)
			defer pubCleanup()
			pubTbl, _ := pubCat.LookupTable(parser.ObjectName{Name: "items"})
			snap := xlog.BuildCatalogSnapshot(pubCat.(*catalog.InMemory), nil)
			rel := pubCat.RelFileNode(pubTbl)
			ins := func(id int, sub storage.TransactionID) xlog.Change {
				return xlog.Change{Kind: xlog.ChangeInsert, Rel: rel, SubXID: sub,
					NewTuple: wrapAsHeapTuple(t, encodeBodyV0([]any{id, "x"}, []string{"int4", "text"}), 2)}
			}
			fw := &frameWriter{}
			po := xlog.NewPgOutput(snap, fw)
			po.SetStreaming(true, parallel)
			// BEGIN; INSERT 1; SAVEPOINT a (701); INSERT 2; SAVEPOINT b (702);
			// INSERT 3; ROLLBACK TO a; INSERT 4; SAVEPOINT c (703); INSERT 5;
			// SAVEPOINT d (704); INSERT 6; ROLLBACK TO d; COMMIT → 1, 4, 5.
			for _, s := range []func() error{
				func() error { return po.StreamStart(700, true) },
				func() error { return po.Change(ins(1, 0)) },
				func() error { return po.Change(ins(2, 701)) },
				func() error { return po.Change(ins(3, 702)) },
				func() error { return po.StreamStop() },
				func() error { return po.StreamAbort(700, 701, 0x300) },
				func() error { return po.StreamStart(700, false) },
				func() error { return po.Change(ins(4, 0)) },
				func() error { return po.Change(ins(5, 703)) },
				func() error { return po.Change(ins(6, 704)) },
				func() error { return po.StreamStop() },
				func() error { return po.StreamAbort(700, 704, 0x310) },
				func() error { return po.StreamCommit(700, 0x400) },
			} {
				if err := s(); err != nil {
					t.Fatal(err)
				}
			}

			subCtx, subCat, subCleanup := newStorageFixture(t)
			defer subCleanup()
			subTbl, _ := subCat.LookupTable(parser.ObjectName{Name: "items"})
			w := NewApplyWorker(subCat, subCtx.Pool, subCtx.TxnMgr)
			defer w.SafeRollback()
			w.SetStreamingParallel(parallel)
			inStream := false
			for i, f := range fw.frames {
				m, err := xlog.DecodeMessageInStream(f, inStream, parallel)
				if err != nil {
					t.Fatalf("frame %d (%q): %v", i, f[0], err)
				}
				switch m.Kind {
				case 'S':
					inStream = true
				case 'E':
					inStream = false
				}
				if _, err := w.ApplyMessage(m); err != nil {
					t.Fatalf("ApplyMessage(%q): %v", m.Kind, err)
				}
			}

			tx, _ := subCtx.TxnMgr.Begin(0)
			defer subCtx.TxnMgr.Rollback(tx)
			snap2, _ := subCtx.TxnMgr.SnapshotFor(tx)
			sc := NewContext()
			sc.Pool, sc.Catalog, sc.TxnMgr, sc.Tx, sc.Snap = subCtx.Pool, subCat, subCtx.TxnMgr, tx, snap2
			scan := newSeqScanOp(&optimizer.SeqScan{Table: subTbl})
			if err := scan.Open(sc); err != nil {
				t.Fatal(err)
			}
			defer scan.Close()
			rows, err := drainScan(scan)
			if err != nil {
				t.Fatal(err)
			}
			var ids []int
			for _, r := range rows {
				ids = append(ids, int(r[0].Int))
			}
			sort.Ints(ids)
			if !reflect.DeepEqual(ids, []int{1, 4, 5}) {
				t.Errorf("rows after the stream commit = %v, want [1 4 5]", ids)
			}
		})
	}
}

// fakePreparedHooks records the apply worker's two-phase calls.
type fakePreparedHooks struct {
	max      int
	prepared map[string]transam.Transaction
	finished []string
	mgr      *transam.Manager
}

func (f *fakePreparedHooks) MaxPreparedTransactions() int { return f.max }
func (f *fakePreparedHooks) PreparedExists(gid string) bool {
	_, ok := f.prepared[gid]
	return ok
}
func (f *fakePreparedHooks) PrepareApplyTransaction(tx transam.Transaction, gid string, dbOid uint32, _ lmgr.BackendID) error {
	f.prepared[gid] = tx
	return nil
}
func (f *fakePreparedHooks) FinishPreparedApply(gid string, commit bool, _ transam.TxnOrigin) (bool, error) {
	tx, ok := f.prepared[gid]
	if !ok {
		return false, nil
	}
	delete(f.prepared, gid)
	f.finished = append(f.finished, fmt.Sprintf("%s:%t", gid, commit))
	if commit {
		return true, f.mgr.Commit(tx)
	}
	return true, f.mgr.Rollback(tx)
}

// TestApplyWorkerTwoPhase pins M0149-0068b against PG 18.3's
// apply_handle_begin_prepare / _prepare / _commit_prepared /
// _rollback_prepared: begin_prepare + the changes + prepare leave a
// prepared transaction under pg_gid_<subid>_<xid>, which commit_prepared /
// rollback_prepared finish; with max_prepared_transactions = 0 the prepare
// fails "prepared transactions are disabled" and the changes roll back; a
// finish for a gid this subscriber never prepared is skipped. The frames are
// produced by goopg's pgoutput writer and read back by DecodeMessage.
func TestApplyWorkerTwoPhase(t *testing.T) {
	_, pubCat, pubCleanup := newStorageFixture(t)
	defer pubCleanup()
	pubTbl, _ := pubCat.LookupTable(parser.ObjectName{Name: "items"})
	snap := xlog.BuildCatalogSnapshot(pubCat.(*catalog.InMemory), nil)
	rel := pubCat.RelFileNode(pubTbl)
	ins := func(id int) xlog.Change {
		return xlog.Change{Kind: xlog.ChangeInsert, Rel: rel,
			NewTuple: wrapAsHeapTuple(t, encodeBodyV0([]any{id, "x"}, []string{"int4", "text"}), 2)}
	}
	fw := &frameWriter{}
	po := xlog.NewPgOutput(snap, fw)
	for _, s := range []func() error{
		func() error { return po.BeginPrepare(800, 0x100, 0x120, 1, "gx") },
		func() error { return po.Change(ins(1)) },
		func() error { return po.Prepare(800, 0x100, 0x120, 1, "gx") },
		func() error { return po.CommitPrepared(800, 0x200, 0x220, 2, "gx") },
		func() error { return po.BeginPrepare(801, 0x300, 0x320, 3, "gy") },
		func() error { return po.Change(ins(2)) },
		func() error { return po.Prepare(801, 0x300, 0x320, 3, "gy") },
		func() error { return po.RollbackPrepared(801, 0x320, 0x420, 3, 4, "gy") },
		func() error { return po.CommitPrepared(999, 0x500, 0x520, 5, "never") },
	} {
		if err := s(); err != nil {
			t.Fatal(err)
		}
	}

	subCtx, subCat, subCleanup := newStorageFixture(t)
	defer subCleanup()
	subTbl, _ := subCat.LookupTable(parser.ObjectName{Name: "items"})
	ps := catalog.NewPubSub()
	sub, err := ps.CreateSubscription("s2pc", "host=x", []string{"p"}, "s2pc", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ps.AddSubscriptionRel(ps.SubscriptionOID("s2pc"), subTbl.OID); err != nil {
		t.Fatal(err)
	}
	for _, st := range []string{catalog.SubRelStateDataCopy, catalog.SubRelStateSyncDone, catalog.SubRelStateReady} {
		if _, err := ps.AdvanceSubscriptionRel(ps.SubscriptionOID("s2pc"), subTbl.OID, st, 0); err != nil {
			t.Fatal(err)
		}
	}
	hooks := &fakePreparedHooks{max: 10, prepared: map[string]transam.Transaction{}, mgr: subCtx.TxnMgr}
	w := NewApplyWorker(subCat, subCtx.Pool, subCtx.TxnMgr)
	defer w.SafeRollback()
	w.SetSubscriptionContext(ps, ps.SubscriptionOID("s2pc"))
	w.SetPreparedHooks(hooks)
	w.SetTwoPhase(true)

	count := func() int {
		tx, _ := subCtx.TxnMgr.Begin(0)
		defer subCtx.TxnMgr.Rollback(tx)
		snap2, _ := subCtx.TxnMgr.SnapshotFor(tx)
		sc := NewContext()
		sc.Pool, sc.Catalog, sc.TxnMgr, sc.Tx, sc.Snap = subCtx.Pool, subCat, subCtx.TxnMgr, tx, snap2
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
	// Apply frames in order until (and including) the n-th frame of kind.
	next := 0
	applyThrough := func(kind byte, n int) {
		t.Helper()
		for ; next < len(fw.frames); next++ {
			m, err := xlog.DecodeMessage(fw.frames[next])
			if err != nil {
				t.Fatalf("frame %d: %v", next, err)
			}
			if _, err := w.ApplyMessage(m); err != nil {
				t.Fatalf("frame %d (%q): %v", next, m.Kind, err)
			}
			if m.Kind == kind {
				if n--; n == 0 {
					next++
					return
				}
			}
		}
	}
	applyThrough('P', 1)
	gid := fmt.Sprintf("pg_gid_%d_800", sub.OID)
	if _, ok := hooks.prepared[gid]; !ok {
		t.Fatalf("after prepare: prepared = %v, want %s", hooks.prepared, gid)
	}
	if n := count(); n != 0 {
		t.Errorf("a prepared row is visible before COMMIT PREPARED (%d rows)", n)
	}
	applyThrough('K', 2) // commit_prepared gx, the second prepare, rollback, commit_prepared "never"
	if n := count(); n != 1 {
		t.Errorf("rows after commit / rollback prepared = %d, want 1", n)
	}
	want := []string{gid + ":true", fmt.Sprintf("pg_gid_%d_801:false", sub.OID)}
	if !reflect.DeepEqual(hooks.finished, want) {
		t.Errorf("finished = %v, want %v", hooks.finished, want)
	}

	// max_prepared_transactions = 0: replay the second prepared
	// transaction's begin_prepare, change and prepare.
	hooks.max = 0
	var err2 error
	for i, f := range fw.frames {
		m, derr := xlog.DecodeMessage(f)
		if derr != nil {
			t.Fatal(derr)
		}
		if m.XID != 801 && m.Kind != 'I' && m.Kind != 'R' {
			continue
		}
		if m.Kind == 'r' || (m.Kind == 'I' && i < 4) {
			continue
		}
		if _, err2 = w.ApplyMessage(m); m.Kind == 'P' {
			break
		}
	}
	var ee *ExecError
	if !errors.As(err2, &ee) || ee.Message != "prepared transactions are disabled" {
		t.Fatalf("prepare with max_prepared_transactions = 0: err = %v", err2)
	}
	if n := count(); n != 1 {
		t.Errorf("rows after the refused prepare = %d, want 1 (its change rolled back)", n)
	}
}

// streamPrepareFixture is a two_phase subscription's apply worker and the
// pgoutput frames of a transaction (xid 900) streamed in two segments,
// stream-prepared ("gs") and committed prepared.
type streamPrepareFixture struct {
	w      *ApplyWorker
	hooks  *fakePreparedHooks
	frames [][]byte
	gid    string
	log    *bytes.Buffer
	count  func() int
}

func newStreamPrepareFixture(t *testing.T, parallel bool) *streamPrepareFixture {
	t.Helper()
	_, pubCat, pubCleanup := newStorageFixture(t)
	t.Cleanup(pubCleanup)
	pubTbl, _ := pubCat.LookupTable(parser.ObjectName{Name: "items"})
	snap := xlog.BuildCatalogSnapshot(pubCat.(*catalog.InMemory), nil)
	rel := pubCat.RelFileNode(pubTbl)
	ins := func(id int) xlog.Change {
		return xlog.Change{Kind: xlog.ChangeInsert, Rel: rel,
			NewTuple: wrapAsHeapTuple(t, encodeBodyV0([]any{id, "x"}, []string{"int4", "text"}), 2)}
	}
	fw := &frameWriter{}
	po := xlog.NewPgOutput(snap, fw)
	po.SetStreaming(true, false)
	for _, s := range []func() error{
		func() error { return po.StreamStart(900, true) },
		func() error { return po.Change(ins(1)) },
		func() error { return po.StreamStop() },
		func() error { return po.StreamStart(900, false) },
		func() error { return po.Change(ins(2)) },
		func() error { return po.StreamStop() },
		func() error { return po.StreamPrepare(900, 0x100, 0x120, 1, "gs") },
		func() error { return po.CommitPrepared(900, 0x200, 0x220, 2, "gs") },
	} {
		if err := s(); err != nil {
			t.Fatal(err)
		}
	}

	subCtx, subCat, subCleanup := newStorageFixture(t)
	t.Cleanup(subCleanup)
	subTbl, _ := subCat.LookupTable(parser.ObjectName{Name: "items"})
	ps := catalog.NewPubSub()
	sub, err := ps.CreateSubscription("s2pcs", "host=x", []string{"p"}, "s2pcs", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ps.AddSubscriptionRel(ps.SubscriptionOID("s2pcs"), subTbl.OID); err != nil {
		t.Fatal(err)
	}
	for _, st := range []string{catalog.SubRelStateDataCopy, catalog.SubRelStateSyncDone, catalog.SubRelStateReady} {
		if _, err := ps.AdvanceSubscriptionRel(ps.SubscriptionOID("s2pcs"), subTbl.OID, st, 0); err != nil {
			t.Fatal(err)
		}
	}
	f := &streamPrepareFixture{frames: fw.frames, gid: fmt.Sprintf("pg_gid_%d_900", sub.OID), log: &bytes.Buffer{}}
	f.hooks = &fakePreparedHooks{max: 10, prepared: map[string]transam.Transaction{}, mgr: subCtx.TxnMgr}
	f.w = NewApplyWorker(subCat, subCtx.Pool, subCtx.TxnMgr)
	t.Cleanup(f.w.SafeRollback)
	f.w.SetLogger(slog.New(slog.NewTextHandler(&syncWriter{w: f.log}, &slog.HandlerOptions{Level: slog.LevelDebug})))
	f.w.SetSubscriptionContext(ps, ps.SubscriptionOID("s2pcs"))
	f.w.SetPreparedHooks(f.hooks)
	f.w.SetTwoPhase(true)
	f.w.SetStreamingParallel(parallel)
	f.count = func() int {
		tx, _ := subCtx.TxnMgr.Begin(0)
		defer subCtx.TxnMgr.Rollback(tx)
		snap2, _ := subCtx.TxnMgr.SnapshotFor(tx)
		sc := NewContext()
		sc.Pool, sc.Catalog, sc.TxnMgr, sc.Tx, sc.Snap = subCtx.Pool, subCat, subCtx.TxnMgr, tx, snap2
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
	return f
}

// apply decodes and applies the frames in order, calling after (when not
// nil) after each one; it stops at the first error.
func (f *streamPrepareFixture) apply(t *testing.T, after func(m *xlog.DecodedMessage, lsn uint64)) error {
	t.Helper()
	inStream := false
	for i, fr := range f.frames {
		m, err := xlog.DecodeMessageInStream(fr, inStream, false)
		if err != nil {
			t.Fatalf("frame %d (%q): %v", i, fr[0], err)
		}
		switch m.Kind {
		case 'S':
			inStream = true
		case 'E':
			inStream = false
		}
		lsn, err := f.w.ApplyMessage(m)
		if err != nil {
			return err
		}
		if after != nil {
			after(m, lsn)
		}
	}
	return nil
}

// TestApplyWorkerStreamPrepare pins M0149-0069 against PG 18.3's
// apply_handle_stream_prepare (two_phase with streaming = on / parallel):
// a transaction streamed in two segments and then stream-prepared becomes
// a prepared transaction under pg_gid_<subid>_<xid> holding both segments'
// changes, invisible until commit_prepared; the stream prepare's end_lsn
// is the applied position. Under streaming = parallel the parallel apply
// worker prepares the transaction it applied.
func TestApplyWorkerStreamPrepare(t *testing.T) {
	for _, parallel := range []bool{false, true} {
		t.Run(fmt.Sprintf("parallel=%t", parallel), func(t *testing.T) {
			f := newStreamPrepareFixture(t, parallel)
			err := f.apply(t, func(m *xlog.DecodedMessage, lsn uint64) {
				if m.Kind != 'p' {
					return
				}
				if lsn != 0x120 {
					t.Errorf("stream prepare applied LSN = %#x, want 0x120", lsn)
				}
				if _, ok := f.hooks.prepared[f.gid]; !ok {
					t.Fatalf("after stream prepare: prepared = %v, want %s", f.hooks.prepared, f.gid)
				}
				if n := f.count(); n != 0 {
					t.Errorf("a prepared row is visible before COMMIT PREPARED (%d rows)", n)
				}
			})
			if err != nil {
				t.Fatal(err)
			}
			if n := f.count(); n != 2 {
				t.Errorf("rows after commit prepared = %d, want 2 (both segments)", n)
			}
			if want := []string{f.gid + ":true"}; !reflect.DeepEqual(f.hooks.finished, want) {
				t.Errorf("finished = %v, want %v", f.hooks.finished, want)
			}
			if parallel && !strings.Contains(f.log.String(), "finished processing the STREAM PREPARE command") {
				t.Errorf("parallel worker did not log the STREAM PREPARE DEBUG line:\n%s", f.log.String())
			}
		})
	}
}

// TestApplyWorkerParallelPrepareFailure pins M0149-0070 against PG 18.3's
// parallel apply error path (023_twophase_stream.pl's last section): a
// parallel apply worker whose prepare fails — max_prepared_transactions =
// 0 — logs "prepared transactions are disabled" itself, and the leader
// raises "logical replication parallel apply worker exited due to error"
// with the context line "logical replication parallel apply worker"
// (ProcessParallelApplyMessage); nothing is prepared or applied.
func TestApplyWorkerParallelPrepareFailure(t *testing.T) {
	f := newStreamPrepareFixture(t, true)
	f.hooks.max = 0
	err := f.apply(t, nil)
	var ee *ExecError
	if !errors.As(err, &ee) || ee.Code != "55000" || ee.Message != "logical replication parallel apply worker exited due to error" {
		t.Fatalf("leader error = %v, want 55000 logical replication parallel apply worker exited due to error", err)
	}
	if ee.Context != "logical replication parallel apply worker" {
		t.Errorf("leader error context = %q", ee.Context)
	}
	if !strings.Contains(f.log.String(), "prepared transactions are disabled") {
		t.Errorf("the worker's own error was not logged:\n%s", f.log.String())
	}
	if len(f.hooks.prepared) != 0 {
		t.Errorf("prepared = %v, want none", f.hooks.prepared)
	}
	if n := f.count(); n != 0 {
		t.Errorf("rows = %d, want 0", n)
	}
}

// The publisher sends a relation's description once. If that was in a
// transaction for a parallel worker, the leader needs it for the next one
// (handle_streamed_transaction returns false for a RELATION message).
func TestApplyWorkerParallelRelationReachesLeader(t *testing.T) {
	_, pubCat, pubCleanup := newStorageFixture(t)
	defer pubCleanup()
	pubTbl, _ := pubCat.LookupTable(parser.ObjectName{Name: "items"})
	rel := pubCat.RelFileNode(pubTbl)
	insert := func(id int) xlog.Change {
		return xlog.Change{Kind: xlog.ChangeInsert, Rel: rel, NewTuple: wrapAsHeapTuple(t, encodeBodyV0([]any{id, "x"}, []string{"int4", "text"}), 2)}
	}
	fw := &frameWriter{}
	po := xlog.NewPgOutput(xlog.BuildCatalogSnapshot(pubCat.(*catalog.InMemory), nil), fw)
	po.SetStreaming(true, true)
	for _, s := range []func() error{
		func() error { return po.StreamStart(600, true) },
		func() error { return po.Change(insert(1)) },
		func() error { return po.StreamStop() },
		func() error { return po.StreamCommit(600, 0x200) },
		func() error { return po.Begin(601, 0x300) },
		func() error { return po.Change(insert(2)) },
	} {
		if err := s(); err != nil {
			t.Fatal(err)
		}
	}
	subCtx, subCat, subCleanup := newStorageFixture(t)
	defer subCleanup()
	w := NewApplyWorker(subCat, subCtx.Pool, subCtx.TxnMgr)
	defer w.SafeRollback()
	w.SetStreamingParallel(true)
	inStream := false
	for _, f := range fw.frames {
		m, err := xlog.DecodeMessageInStream(f, inStream, true)
		if err != nil {
			t.Fatal(err)
		}
		if m.Kind == 'S' || m.Kind == 'E' {
			inStream = m.Kind == 'S'
		}
		if _, err := w.ApplyMessage(m); err != nil {
			t.Fatalf("%q: %v", m.Kind, err)
		}
	}
}
