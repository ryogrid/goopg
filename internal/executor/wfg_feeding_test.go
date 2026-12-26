package executor

import (
	"testing"

	"github.com/goopg/goopg/internal/storage"
)

// TestFeedingWaitIsNoCycle: a parallel apply worker begins to wait for the
// leader's next message while the leader begins to finish that worker. That
// was a deadlock if it happened between two looks at the graph.
func TestFeedingWaitIsNoCycle(t *testing.T) {
	const worker, other = storage.TransactionID(4000001), storage.TransactionID(4000002)
	looks := 0
	var edges []storage.TransactionID
	node := registerWFGPseudo(func() storage.TransactionID {
		e := edges[min(looks, len(edges)-1)]
		looks++
		return e
	})
	defer deregisterWFGPseudo(node)
	defer deregisterWFG(worker)
	defer deregisterWFG(other)
	for _, tc := range []struct {
		name  string
		edges []storage.TransactionID
		other bool // waits for worker
		want  bool
	}{
		{"idle leader", []storage.TransactionID{0}, false, false},
		{"finishing begins", []storage.TransactionID{0, worker}, false, false},
		{"finishing", []storage.TransactionID{worker}, false, false},
		{"leader waits for another", []storage.TransactionID{other}, false, false},
		{"real cycle", []storage.TransactionID{other}, true, true},
	} {
		looks, edges = 0, tc.edges
		deregisterWFG(other)
		if tc.other && registerWFGAndCheckCycle(other, worker) {
			t.Fatalf("%s: cycle too early", tc.name)
		}
		if got := registerWFGFeedingCheckCycle(worker, node); got != tc.want {
			t.Errorf("%s: cycle = %v, want %v", tc.name, got, tc.want)
		}
		if _, waits := waitForGraph[worker]; waits == tc.want {
			t.Errorf("%s: edge stays = %v", tc.name, waits)
		}
		deregisterWFG(worker)
	}
}
