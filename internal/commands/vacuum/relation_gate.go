package vacuum

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/goopg/goopg/internal/storage"
)

// relationVacuumGates serialises VACUUMs of one relation, first heap pass
// through second heap pass (M0145-0008v). PG gets this from the
// ShareUpdateExclusiveLock every VACUUM holds for its whole run
// (vacuum_rel, vacuum.c; autovacuum takes it with ConditionalLockRelationOid
// and skips a busy table). goopg's VACUUM only waits for that lock and
// releases it at once, and autovacuum takes none, so without this gate two
// VACUUMs could interleave: A collects dead TIDs, B's second pass frees and
// truncates the same items, an insert reuses one of the offsets, and A's index
// pass then deletes the NEW tuple's index entries.
var relationVacuumGates sync.Map // storage.RelFileNode -> *relationGate

type relationGate struct {
	mu      sync.Mutex
	waiting atomic.Int32
	// since is when the waiting began, in nanoseconds.
	since atomic.Int64
}

func relationVacuumGate(rel storage.RelFileNode) *relationGate {
	g, _ := relationVacuumGates.LoadOrStore(rel, &relationGate{})
	return g.(*relationGate)
}

// LockRelationForVacuum blocks until no other VACUUM of rel is running and
// returns the release function. Manual VACUUM uses it.
func LockRelationForVacuum(rel storage.RelFileNode) func() {
	g := relationVacuumGate(rel)
	if !g.mu.TryLock() {
		if g.waiting.Add(1) == 1 {
			g.since.Store(time.Now().UnixNano())
		}
		g.mu.Lock()
		g.waiting.Add(-1)
	}
	return g.mu.Unlock
}

// TryLockRelationForVacuum is the conditional form: autovacuum and
// VACUUM (SKIP_LOCKED) skip a relation another VACUUM is already processing.
func TryLockRelationForVacuum(rel storage.RelFileNode) (func(), bool) {
	g := relationVacuumGate(rel)
	if !g.mu.TryLock() {
		return nil, false
	}
	return g.mu.Unlock, true
}

// RelationWantedFor reports how long somebody has waited for the gate of rel,
// which the caller holds.
func RelationWantedFor(rel storage.RelFileNode) time.Duration {
	g := relationVacuumGate(rel)
	if g.waiting.Load() == 0 {
		return 0
	}
	return time.Duration(time.Now().UnixNano() - g.since.Load())
}
