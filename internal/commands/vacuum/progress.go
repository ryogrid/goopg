package vacuum

import (
	"sync/atomic"

	"github.com/goopg/goopg/internal/storage"
)

// Progress is a VACUUM's pg_stat_progress_vacuum feed: the
// PROGRESS_VACUUM_* parameters lazy_scan_heap and lazy_vacuum report through
// pgstat_progress_update_param (commands/progress.h). The fields are atomics
// because pg_stat_progress_vacuum is read from other backends while the
// VACUUM runs. M0149-0033d.
type Progress struct {
	Phase             atomic.Int32 // PROGRESS_VACUUM_PHASE_*
	HeapBlksTotal     atomic.Int64
	HeapBlksScanned   atomic.Int64
	HeapBlksVacuumed  atomic.Int64
	IndexVacuumCount  atomic.Int64
	MaxDeadTupleBytes atomic.Int64
	DeadTupleBytes    atomic.Int64
	NumDeadItemIDs    atomic.Int64
	IndexesTotal      atomic.Int64
	IndexesProcessed  atomic.Int64
}

// PROGRESS_VACUUM_PHASE_* (commands/progress.h) and their
// pg_stat_progress_vacuum phase names (system_views.sql).
const (
	PhaseInitializing int32 = iota
	PhaseScanHeap
	PhaseVacuumIndex
	PhaseVacuumHeap
	PhaseIndexCleanup
	PhaseTruncate
	PhaseFinalCleanup
)

// PhaseName is the phase column's text for p.
func PhaseName(p int32) string {
	switch p {
	case PhaseScanHeap:
		return "scanning heap"
	case PhaseVacuumIndex:
		return "vacuuming indexes"
	case PhaseVacuumHeap:
		return "vacuuming heap"
	case PhaseIndexCleanup:
		return "cleaning up indexes"
	case PhaseTruncate:
		return "truncating heap"
	case PhaseFinalCleanup:
		return "performing final cleanup"
	}
	return "initializing"
}

func (p *Progress) setPhase(ph int32) {
	if p != nil {
		p.Phase.Store(ph)
	}
}

// deadItemsBlockBytes approximates the TidStore memory one heap block with
// dead items costs in PG 18 (a radix-tree leaf with its offset bitmap, in a
// bump context of 8kB blocks), so the dead-item budget fills at PG's rate.
// Calibrated against PG 18.3: 92 pages holding 667 dead items under
// maintenance_work_mem = 64kB take 3 index-vacuum passes (one per ~30
// blocks). An approximation, not TidStoreMemoryUsage itself (ledger).
const deadItemsBlockBytes = 2176

// deadItemsBytes is the dead-item store's memory estimate for tids, which
// are in block order.
func deadItemsBytes(tids []storage.ItemPointer) int64 {
	var blocks int64
	last := storage.BlockNumber(0)
	for i, t := range tids {
		if i == 0 || t.Block != last {
			blocks++
			last = t.Block
		}
	}
	return blocks * deadItemsBlockBytes
}
