package postmaster

import (
	"reflect"
	"testing"

	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/storage"
)

// TestOwnXactRespectsAsyncCommit pins the M0117-0007 Part B follow-up: the
// commit of a transaction the server opened (COPY's included) must honor
// the session-effective synchronous_commit GUC the same way every other live
// commit call site does via executor.Context.CommitTransaction, instead of
// always committing synchronously.
func TestOwnXactRespectsAsyncCommit(t *testing.T) {
	mgr := transam.NewManager()
	var got []bool
	mgr.SetXactMarkerLogger(func(_ storage.TransactionID, _ transam.XactMarker, waitLocalFlush bool) error {
		got = append(got, waitLocalFlush)
		return nil
	})

	beginAndAssign := func() transam.Transaction {
		tx, err := mgr.Begin(transam.IsolationReadCommitted)
		if err != nil {
			t.Fatal(err)
		}
		xid, err := mgr.AssignXID(tx)
		if err != nil {
			t.Fatal(err)
		}
		tx.XID = xid
		return tx
	}

	commitOwn := func(tx transam.Transaction, async bool) error {
		ectx := executor.NewContext()
		ectx.TxnMgr, ectx.AsyncCommit = mgr, async
		return (&ownXact{s: &Server{}, tx: tx, open: true, ectx: ectx}).commit()
	}

	tx1 := beginAndAssign()
	if err := commitOwn(tx1, false); err != nil {
		t.Fatalf("commit (sync): %v", err)
	}

	tx2 := beginAndAssign()
	if err := commitOwn(tx2, true); err != nil {
		t.Fatalf("commit (async): %v", err)
	}

	want := []bool{true, false}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("waitLocalFlush sequence=%v want=%v (asyncCommit=false, asyncCommit=true)", got, want)
	}
}
