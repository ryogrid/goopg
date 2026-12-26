package replication

import (
	"testing"

	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/access/transam/xlog"
	"github.com/goopg/goopg/internal/executor"
)

// TestLogicalReceiverFeedbackPositions pins send_feedback's position choice
// (worker.c, M0149-0040a): write is the last received position — a 'w'
// frame's start or walEnd, or a keepalive's walEnd — and flush/apply follow
// it while no transaction is in progress, so an idle subscriber confirms up
// to the publisher's WAL end; inside a transaction they stay at the last
// applied commit. No reported position moves backwards.
func TestLogicalReceiverFeedbackPositions(t *testing.T) {
	r := NewLogicalReceiver(LogicalReceiverConfig{StartLSN: 100})
	if w, f, _ := r.feedbackPositions(); w != 100 || f != 100 {
		t.Fatalf("fresh: write %d flush %d, want 100 100", w, f)
	}
	r.noteReceived(500) // keepalive walEnd on a quiet publisher
	if w, f, _ := r.feedbackPositions(); w != 500 || f != 500 {
		t.Fatalf("idle: write %d flush %d, want 500 500", w, f)
	}
	if !r.statusMoved() {
		t.Fatal("a moved position must trigger a reply")
	}
	r.lastSentWrite.Store(500)
	r.lastSentFlush.Store(500)
	r.lastSentApply.Store(500)
	if r.statusMoved() {
		t.Fatal("an unmoved position must not trigger a reply")
	}
	r.inXact.Store(true) // Begin seen, Commit not yet
	r.noteReceived(800)
	if w, f, _ := r.feedbackPositions(); w != 800 || f != 500 {
		t.Fatalf("in transaction: write %d flush %d, want 800 500", w, f)
	}
	r.noteReceived(300) // an older position never lowers last_received
	r.inXact.Store(false)
	r.applyLSN.Store(800)
	if w, f, _ := r.feedbackPositions(); w != 800 || f != 800 {
		t.Fatalf("after commit: write %d flush %d, want 800 800", w, f)
	}
}

// get_flush_position: a commit that is not on this server's disk
// (synchronous_commit = off) is reported as applied, not as flushed, also not by
// the worker after the one that applied it. The publisher would drop WAL that a
// crash here still needs.
func TestLogicalReceiverFeedbackUnflushedCommit(t *testing.T) {
	w, err := xlog.NewWriter(xlog.Config{WALDir: t.TempDir(), SegmentSize: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	const subOID = 16400
	mgr := transam.NewManager()
	apply := executor.NewApplyWorker(nil, nil, mgr)
	apply.SetSubscriptionContext(nil, subOID)
	apply.SetProc(&executor.ApplyProc{WAL: w})
	id := executor.ReplOriginID(subOID)
	mgr.SetupReplOrigin(id)
	r := NewLogicalReceiver(LogicalReceiverConfig{Apply: apply})
	commit := func(remote uint64) (local uint64) {
		_, local, err := w.Append([]byte("commit"))
		if err != nil {
			t.Fatal(err)
		}
		mgr.AdvanceReplOrigin(id, remote, local)
		r.noteReceived(remote + 10)
		r.applyLSN.Store(remote)
		r.noteCommitted(remote)
		return local
	}
	check := func(what string, r *LogicalReceiver, write, flush, apply uint64) {
		t.Helper()
		if gw, gf, ga := r.feedbackPositions(); gw != write || gf != flush || ga != apply {
			t.Errorf("%s: write %d flush %d apply %d, want %d %d %d", what, gw, gf, ga, write, flush, apply)
		}
	}
	one := commit(100)
	check("one commit", r, 110, 0, 100)
	if err := w.FlushUpTo(one); err != nil {
		t.Fatal(err)
	}
	two := commit(200)
	check("the first is flushed", r, 210, 100, 200)
	next := NewLogicalReceiver(LogicalReceiverConfig{Apply: apply, StartLSN: 200})
	next.noteCommitted(200)
	check("the next worker", next, 200, 0, 200)
	if err := w.FlushUpTo(two); err != nil {
		t.Fatal(err)
	}
	check("all are flushed", r, 210, 210, 210)
	check("the next worker, all flushed", next, 200, 200, 200)
}
