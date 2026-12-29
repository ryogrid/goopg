package storage

import (
	"cmp"
	"slices"
	"sync"
	"sync/atomic"
)

// writeback.go implements pg_stat_io's writeback/writeback_time columns
// (M0122-0003 follow-up; see .ralph/deferral_ledger.md 2026-07-05 row on
// pg_stat_io fsyncs/fsync_time for the sibling op this narrows). Upstream
// (postgres/src/backend/storage/buffer/bufmgr.c's ScheduleBufferTagForWriteback
// / IssuePendingWritebacks) accumulates dirty writes into a per-context
// WritebackContext (one each for the checkpointer, the bgwriter, and — when
// backend_flush_after is set — the issuing backend), coalesces them into up
// to WRITEBACK_MAX_PENDING_FLUSHES per-relation-segment ranges, and issues
// sync_file_range(2) once *_flush_after pages have accumulated.
//
// writeback_time is added separately by the caller's On*WritebackDone hook
// (initdb.Open), as for write_time and extend_time.
func (p *Pool) accountCheckpointerWrite(tag BufferTag) {
	p.accountWrite(tag, p.checkpointFlushAfterBlocks.Load(), &p.checkpointWriteback,
		&p.sharedCheckpointWritebackCount, p.OnCheckpointerWritebackWait, p.OnCheckpointerWritebackDone)
}

func (p *Pool) accountBgwriterWrite(tag BufferTag) {
	p.accountWrite(tag, p.bgwriterFlushAfterBlocks.Load(), &p.bgwriterWriteback,
		&p.sharedBgwriterWritebackCount, p.OnBgwriterWritebackWait, p.OnBgwriterWritebackDone)
}

// accountBackendWrite resolves the calling backend's own effective
// backend_flush_after threshold via BackendFlushAfterOverride (upstream's
// GUC is PGC_USERSET, so each session may diverge from the boot-time
// default) before falling back to backendFlushAfterBlocks — the
// process-wide default set at boot / by a caller with no per-session
// context (M0122-0003 writeback follow-up, "backend_flush_after applied
// process-wide" simplification).
func (p *Pool) accountBackendWrite(tag BufferTag) {
	threshold := p.backendFlushAfterBlocks.Load()
	if p.BackendFlushAfterOverride != nil {
		if n, ok := p.BackendFlushAfterOverride(); ok {
			threshold = n
		}
	}
	p.accountWrite(tag, threshold, &p.backendWriteback,
		&p.sharedBackendWritebackCount, p.OnBackendWritebackWait, p.OnBackendWritebackDone)
}

// accountWrite is the shared threshold-crossing logic behind
// accountCheckpointerWrite/accountBgwriterWrite/accountBackendWrite. It
// takes the resolved threshold and the specific counters/hooks as
// parameters rather than a context enum so each call site stays a plain,
// greppable, independently-labelled method matching this package's
// existing per-context counter style.
func (p *Pool) accountWrite(tag BufferTag, threshold int32, wb *writebackContext,
	writebackCount *atomic.Int64, onWait, onDone func()) {
	if threshold <= 0 {
		return
	}
	pending := wb.add(tag, int(threshold))
	if pending == nil {
		return
	}
	if onWait != nil {
		onWait()
	}
	for _, r := range coalesceWriteback(pending) {
		if p.mgr.SyncFileRangeHint(r.tag.Rel, r.tag.Block, r.nblocks) == nil {
			writebackCount.Add(int64(r.nblocks))
		}
	}
	if onDone != nil {
		onDone()
	}
}

// writebackContext is WritebackContext (buf_internals.h).
type writebackContext struct {
	mu      sync.Mutex
	pending []BufferTag
}

// add is ScheduleBufferTagForWriteback: it returns the blocks to write back, if
// there are enough now.
func (wb *writebackContext) add(tag BufferTag, threshold int) []BufferTag {
	wb.mu.Lock()
	defer wb.mu.Unlock()
	wb.pending = append(wb.pending, tag)
	if len(wb.pending) < threshold {
		return nil
	}
	full := wb.pending
	wb.pending = nil
	return full
}

type writebackRange struct {
	tag     BufferTag // the first block
	nblocks int
}

// coalesceWriteback sorts the blocks and joins neighbours, but nothing else, as
// IssuePendingWritebacks does. Blocks between them that others are filling are
// not written: with the whole file as the range each round of the bgwriter wrote
// all pages that a load had just added, and the load waited for it.
func coalesceWriteback(tags []BufferTag) []writebackRange {
	slices.SortFunc(tags, func(a, b BufferTag) int {
		return cmp.Or(cmp.Compare(a.Rel.TblOid, b.Rel.TblOid), cmp.Compare(a.Rel.DBOid, b.Rel.DBOid),
			cmp.Compare(a.Rel.RelOid, b.Rel.RelOid), cmp.Compare(a.Rel.Fork, b.Rel.Fork), cmp.Compare(a.Block, b.Block))
	})
	var out []writebackRange
	for i, tag := range slices.Compact(tags) {
		if i > 0 {
			last := &out[len(out)-1]
			if last.tag.Rel == tag.Rel && last.tag.Block+BlockNumber(last.nblocks) == tag.Block {
				last.nblocks++
				continue
			}
		}
		out = append(out, writebackRange{tag, 1})
	}
	return out
}
