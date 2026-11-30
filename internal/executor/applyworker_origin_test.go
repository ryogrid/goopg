package executor

import (
	"testing"

	"github.com/goopg/goopg/internal/catalog"
)

// TestApplyWorkerSetupReplOrigin: starting a worker makes its subscription's
// progress entry, and a restart keeps the progress. A worker whose
// subscription is already gone makes none. M0149-0081b.
func TestApplyWorkerSetupReplOrigin(t *testing.T) {
	ctx, cat, cleanup := newStorageFixture(t)
	defer cleanup()
	ps := catalog.NewPubSub()
	sub, err := ps.CreateSubscription("s", "host=remote", []string{"p"}, "", true)
	if err != nil {
		t.Fatal(err)
	}
	start := func() {
		w := NewApplyWorker(cat, ctx.Pool, ctx.TxnMgr)
		w.SetSubscriptionContext(ps, sub.OID)
		w.SetupReplOrigin()
	}
	start()
	id := ReplOriginID(sub.OID)
	ctx.TxnMgr.AdvanceReplOrigin(id, 100, 200)
	start()
	if got := ctx.TxnMgr.ReplOriginStates(); len(got) != 1 || got[0].ID != id || got[0].RemoteLSN != 100 || got[0].LocalLSN != 200 {
		t.Fatalf("after a restart: %+v", got)
	}
	ctx.TxnMgr.DropReplOrigin(id)
	if err := ps.DropSubscription("s"); err != nil {
		t.Fatal(err)
	}
	start()
	if got := ctx.TxnMgr.ReplOriginStates(); len(got) != 0 {
		t.Errorf("a worker without a subscription made %+v", got)
	}
}
