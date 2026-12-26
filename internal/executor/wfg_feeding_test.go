package executor

import (
	"testing"

	"github.com/goopg/goopg/internal/storage"
)

// TestFeedingWaitIsNoDeadlock has a leader that begins to wait for the worker
// while the worker registers its own wait for the leader's next message.
func TestFeedingWaitIsNoDeadlock(t *testing.T) {
	const worker, other = storage.TransactionID(4000000001), storage.TransactionID(4000000002)
	looks := 0
	leader := registerWFGPseudo(func() storage.TransactionID {
		if looks++; looks == 1 {
			return storage.InvalidTransactionID
		}
		return worker
	})
	defer deregisterWFGPseudo(leader)
	if registerWFGFeedingCheckCycle(worker, leader) {
		t.Error("a worker that waits for the leader's next message is no deadlock")
	}
	if registerWFGFeedingCheckCycle(leader, worker) {
		t.Error("a leader that hands the worker its next message is no deadlock")
	}
	deregisterWFG(worker)
	deregisterWFG(leader)

	// The leader waits for a transaction that waits for the worker.
	blocked := registerWFGPseudo(func() storage.TransactionID { return other })
	defer deregisterWFGPseudo(blocked)
	if registerWFGAndCheckCycle(other, worker) {
		t.Fatal("one wait is no cycle")
	}
	defer deregisterWFG(other)
	if !registerWFGFeedingCheckCycle(worker, blocked) {
		t.Error("a cycle through another transaction was not found")
		deregisterWFG(worker)
	}
}
