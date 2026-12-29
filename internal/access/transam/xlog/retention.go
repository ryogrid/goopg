// Slot-aware WAL retention: the post-checkpoint hook that decides
// which WAL segments are safe to unlink.
//
// Upstream PostgreSQL drives retention from RemoveOldXlogFiles +
// KeepLogSeg + InvalidateObsoleteReplicationSlots in
// postgres/src/backend/access/transam/xlog.c. The chain is:
//
//   1. Compute the keep-LSN baseline from the just-completed
//      checkpoint (everything strictly before that LSN is durable in
//      data files, so the WAL records are no longer needed for crash
//      recovery).
//   2. For every replication slot, push the keep-LSN backwards to
//      include the slot's RestartLSN so a connected — or recently
//      disconnected — standby can still resume from where it left off.
//   3. Cap that backwards-push by `max_slot_wal_keep_size`: a slot
//      whose lag exceeds the cap is INVALIDATED (loses its hold on
//      WAL) so a single laggy standby can't pin retention forever.
//   4. Unlink every segment whose final byte sits strictly before the
//      segment containing the resulting keep-LSN.
//
// goopg's v0 retention follows the same shape, including min_wal_size/
// max_wal_size/checkpoint-distance-estimate-sized recycle-by-rename
// (Writer.RemoveOldSegmentsWithEstimate, wired via
// CheckPointDistanceEstimateFn below — see
// docs/design/0122-0009-wal-segment-recycling.md), minus archive-mode
// integration (no pg_wal/archive_status yet).
//
// See docs/design/0005-0004-slot-aware-wal-retention.md.

package xlog

import (
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/goopg/goopg/internal/utils/injection"
)

// Retainer is the seam the Checkpointer calls after a checkpoint
// marker has been appended and flushed. Implementations decide what
// (if anything) to do with the now-superseded WAL.
type Retainer interface {
	// Retain is invoked with the LSN of the just-flushed
	// checkpoint marker (i.e. the upper bound of WAL the
	// checkpointer just made redundant for crash recovery).
	// Implementations must not block the checkpointer for long;
	// the canonical implementation does cheap unlinks only.
	Retain(checkpointLSN uint64) error
	// RetainAt is Retain after a checkpoint whose record ends at recPtr: a
	// slot's lag is measured up to there (CreateCheckPoint: KeepLogSeg(recptr)),
	// not up to WAL written since.
	RetainAt(checkpointLSN, recPtr uint64) error
}

// SlotAwareRetainer is the production retention policy: honour
// active replication slots, invalidate ones that have lagged past
// max_slot_wal_keep_size, then remove every segment that's no longer
// needed by either crash recovery or any live slot.
type SlotAwareRetainer struct {
	// lastRemoved and lastRecycled are the last Retain's segment counts
	// (LastRetainCounts). M0149-0078i.
	lastRemoved, lastRecycled atomic.Int64
	// Writer is the WAL writer whose pg_wal/ directory is being
	// pruned. Required.
	Writer *Writer

	// Slots is the replication-slot registry. May be nil — a nil
	// registry collapses retention to "keep nothing earlier than
	// the checkpoint", which matches the upstream behaviour when
	// no slots exist.
	Slots *Slots

	// MaxSlotKeepBytes mirrors `max_slot_wal_keep_size`. <= 0
	// means unlimited (no slot is ever invalidated for lag).
	// Stored as int64 so the GUC's signed sentinel passes through
	// unchanged.
	MaxSlotKeepBytes int64

	// Settings, when non-nil, returns the settings in force (they change on
	// a reload), and its wal_keep_size and max_slot_wal_keep_size replace
	// KeepMB and MaxSlotKeepBytes at each Retain. M0149-0078b.
	Settings func() KeepSettings

	// Logger receives the per-checkpoint retention summary
	// (segments removed, slots invalidated). Defaults to slog
	// default.
	Logger *slog.Logger

	// CheckPointDistanceEstimateFn, when non-nil, returns the current
	// moving-average estimate (bytes) of inter-checkpoint WAL volume —
	// wired to (*Checkpointer).CheckPointDistanceEstimate in production.
	// Combined with CompletionTarget and Writer's Config.MinWALSize/
	// MaxWALSize, it drives RemoveOldSegmentsWithEstimate's
	// XLOGfileslop-style sizing so segment recycling can grow past the
	// MinWALSize floor under sustained write volume (capped at
	// MaxWALSize). nil falls back to RemoveOldSegments' pre-existing
	// MinWALSize-only floor. M0122-0009 follow-up; see
	// docs/design/0122-0009-wal-segment-recycling.md.
	CheckPointDistanceEstimateFn func() float64

	// KeepLSNFn, when non-nil, returns an LSN whose WAL must be kept as
	// well, or 0 for no constraint: the WAL summarizer's oldest
	// unsummarized LSN (KeepLogSeg's summarize_wal clamp, xlog.c), so
	// segments are not removed before they are summarized.
	KeepLSNFn func() uint64

	// KeepMB mirrors `wal_keep_size` (MB): at least this much WAL behind
	// the checkpoint record's segment stays in pg_wal for standbys
	// (KeepLogSeg's "keep at least wal_keep_size" clamp, xlog.c). <= 0
	// disables. M0149-0017.
	KeepMB int64

	// CompletionTarget mirrors checkpoint_completion_target, one of the
	// XLOGfileslop distance-formula inputs. Only consulted when
	// CheckPointDistanceEstimateFn is non-nil.
	CompletionTarget float64
}

// Retain implements Retainer. Steps mirror the order documented in
// the file header.
func (r *SlotAwareRetainer) Retain(checkpointLSN uint64) error {
	if r == nil || r.Writer == nil {
		return nil
	}
	return r.RetainAt(checkpointLSN, r.Writer.WrittenLSN())
}

// RetainAt implements Retainer.
func (r *SlotAwareRetainer) RetainAt(checkpointLSN, currentLSN uint64) error {
	if r == nil || r.Writer == nil || checkpointLSN == 0 {
		return nil
	}
	r.lastRemoved.Store(0)
	r.lastRecycled.Store(0)
	if r.Settings != nil {
		// The checkpointer is the only caller, so these fields are not
		// read concurrently. A non-positive limit keeps the existing
		// "unlimited" meaning (deferral ledger: PG's 0 keeps no slot WAL).
		set := r.Settings()
		r.KeepMB = set.WALKeepSizeMB
		r.MaxSlotKeepBytes = 0
		if set.MaxSlotWALKeepSizeMB > 0 {
			r.MaxSlotKeepBytes = set.MaxSlotWALKeepSizeMB * 1024 * 1024
		}
	}
	// slotKeepSegs is KeepLogSeg's max_slot_wal_keep_size cap in whole
	// segments, < 0 for no limit. PG's only "no limit" value is -1: 0 is a
	// limit that keeps no WAL for slots (KeepLogSeg: `if
	// (max_slot_wal_keep_size_mb >= 0)`, ConvertToXSegs rounding down), so
	// a slot behind the redo pointer's segment is invalidated. 040 sets
	// 64kB, which the MB GUC rounds to 0. The Settings path carries the
	// GUC as stored; a struct-literal MaxSlotKeepBytes keeps its "<= 0
	// unlimited" meaning.
	slotKeepSegs := int64(-1)
	if r.Settings != nil {
		if mb := r.Settings().MaxSlotWALKeepSizeMB; mb >= 0 {
			slotKeepSegs = int64(mbToSegs(mb, r.Writer.SegmentSize()))
		}
	} else if r.MaxSlotKeepBytes > 0 {
		if seg := r.Writer.SegmentSize(); seg > 0 {
			slotKeepSegs = r.MaxSlotKeepBytes / seg
		}
	}

	// Step 1 + 3: invalidate slots whose lag exceeds the cap.
	// Done BEFORE computing the keep horizon so the freshly-
	// invalidated slots stop pinning WAL on this very checkpoint.
	// The lag is measured up to currentLSN, not the redo pointer, as
	// KeepLogSeg does.
	var invalidated []InvalidatedSlot
	if r.Slots != nil && slotKeepSegs >= 0 {
		// Pre-eviction warning sweep: any slot whose lag has
		// crossed LagWarnFraction of the cap gets an INFO log so
		// the operator can react (raise the cap, fix the standby)
		// before the next checkpoint flips the slot to
		// invalidated. Done before the actual invalidation pass
		// so the warning fires on the same checkpoint where the
		// slot has crossed the threshold but not yet the cap.
		r.warnLaggingSlots(currentLSN)

		var err error
		// CreateCheckPoint: the oldest segment to keep is KeepLogSeg's,
		// from the redo pointer's segment; slots before it are
		// invalidated (InvalidateObsoleteReplicationSlots,
		// RS_INVAL_WAL_REMOVED). In whole segments, and wal_keep_size
		// counts, as in PG. M0149-0078b.
		oldestLSN := r.oldestKeptSegment(checkpointLSN, currentLSN, slotKeepSegs) * uint64(r.Writer.SegmentSize())
		invalidated, err = r.Slots.InvalidateWALRemoved(oldestLSN)
		if err != nil {
			r.logger().Warn("wal retention: slot invalidation failed",
				"event", EventSlotInvalidated, "err", err)
			// Fall through — we still want to unlink whatever
			// the unchanged slot horizon allows.
		}
		for _, inv := range invalidated {
			logSlotInvalidation(r.logger(), inv, oldestLSN)
		}
	}

	// InvalidateObsoleteReplicationSlots(RS_INVAL_WAL_REMOVED |
	// RS_INVAL_IDLE_TIMEOUT): the same checkpoint pass invalidates slots
	// idle longer than idle_replication_slot_timeout. M0149-0037.
	if r.Slots != nil && r.Settings != nil {
		if sec := r.Settings().IdleSlotTimeoutSec; sec > 0 {
			idle, err := r.Slots.InvalidateIdle(sec, injection.Attached("slot-timeout-inval"), time.Now())
			if err != nil {
				r.logger().Warn("wal retention: idle slot invalidation failed",
					"event", EventSlotInvalidated, "err", err)
			}
			for _, inv := range idle {
				logIdleSlotInvalidation(r.logger(), inv, sec)
			}
		}
	}

	// Step 2: derive the keep horizon. Start at the checkpoint
	// LSN (everything strictly before is redo-redundant) and pull
	// backwards if any non-invalidated slot needs WAL we'd
	// otherwise drop.
	keepLSN := checkpointLSN
	if r.Slots != nil {
		// A slot's restart_lsn is a PG byte position (0-based: the first
		// byte the slot still needs), while keepLSN follows the writer's
		// 1-based convention (segmentForLSN subtracts 1). Without the +1 a
		// restart_lsn on a segment boundary kept the previous segment too,
		// where KeepLogSeg's XLByteToSeg(restart_lsn) releases it.
		// M0149-0077j.
		if minSlot := r.Slots.MinRestartLSN(); minSlot > 0 && minSlot+1 < keepLSN {
			keepLSN = minSlot + 1
		}
	}
	if r.KeepLSNFn != nil {
		if keep := r.KeepLSNFn(); keep > 0 && keep < keepLSN {
			keepLSN = keep
		}
	}

	keepLSN = r.applyWalKeepSize(checkpointLSN, keepLSN)

	// Step 4: retire obsolete segments (unlink, or recycle-by-rename up to
	// a spares count sized by min_wal_size/max_wal_size and — when a
	// distance estimate is wired — the same XLOGfileslop-style formula
	// upstream uses). The writer guarantees the segment containing
	// keepLSN is preserved.
	var removed, recycled int
	var err error
	if r.CheckPointDistanceEstimateFn != nil {
		removed, recycled, err = r.Writer.RemoveOldSegmentsWithEstimate(keepLSN, r.CheckPointDistanceEstimateFn(), r.CompletionTarget)
	} else {
		removed, recycled, err = r.Writer.RemoveOldSegments(keepLSN)
	}
	if err != nil {
		return fmt.Errorf("wal retention: remove old segments: %w", err)
	}
	r.lastRemoved.Store(int64(removed))
	r.lastRecycled.Store(int64(recycled))

	if removed > 0 || recycled > 0 || len(invalidated) > 0 {
		r.logger().Info("wal retention: pruned",
			"event", EventWALSegmentsRecycled,
			"checkpoint_lsn", checkpointLSN,
			"keep_lsn", keepLSN,
			"segments_removed", removed,
			"segments_recycled", recycled,
			"slots_invalidated", invalidatedNames(invalidated),
		)
	}
	return nil
}

// applyWalKeepSize is KeepLogSeg's wal_keep_size clamp: with currSegNo the
// segment of recptr (the checkpoint record) and keep_segs = wal_keep_size
// in segments (XLogMBVarToSegs), the oldest kept segment is pulled back to
// currSegNo - keep_segs (but not below segment 1) when fewer than keep_segs
// segments would otherwise remain.
func (r *SlotAwareRetainer) applyWalKeepSize(recptr, keepLSN uint64) uint64 {
	if r.KeepMB <= 0 || r.Writer == nil {
		return keepLSN
	}
	segSize := uint64(r.Writer.SegmentSize())
	if segSize == 0 {
		return keepLSN
	}
	keepSegs := mbToSegs(r.KeepMB, int64(segSize))
	currSeg := recptr / segSize
	segno := keepLSN / segSize
	if currSeg-segno >= keepSegs {
		return keepLSN
	}
	if currSeg <= keepSegs {
		segno = 1
	} else {
		segno = currSeg - keepSegs
	}
	if lsn := segno * segSize; lsn < keepLSN {
		return lsn
	}
	return keepLSN
}

// oldestKeptSegment is the segment number CreateCheckPoint passes to
// InvalidateObsoleteReplicationSlots: XLByteToSeg(RedoRecPtr) then
// KeepLogSeg(recptr). checkpointLSN uses the writer's 1-based convention;
// slot positions and currentLSN are PG byte positions; slotKeepSegs is the
// max_slot_wal_keep_size cap in segments (callers pass >= 0).
func (r *SlotAwareRetainer) oldestKeptSegment(checkpointLSN, currentLSN uint64, slotKeepSegs int64) uint64 {
	segSize := r.Writer.SegmentSize()
	if segSize <= 0 {
		return 0
	}
	var extra uint64
	if r.KeepLSNFn != nil {
		extra = r.KeepLSNFn()
	}
	var walKeepSegs uint64
	if r.KeepMB > 0 {
		walKeepSegs = mbToSegs(r.KeepMB, segSize)
	}
	redoSeg := (checkpointLSN - 1) / uint64(segSize)
	return keepLogSegSegs(currentLSN, r.Slots.MinRestartLSN(), extra, slotKeepSegs, walKeepSegs, segSize, redoSeg)
}

// warnLaggingSlots emits an INFO event for any slot whose lag has
// crossed LagWarnFraction of MaxSlotKeepBytes but hasn't yet
// exceeded the cap. Acts as a heads-up so the operator can raise
// the cap or unblock the standby before the slot is invalidated.
// Caller must guarantee r.Slots != nil and r.MaxSlotKeepBytes > 0.
func (r *SlotAwareRetainer) warnLaggingSlots(currentLSN uint64) {
	if r.Slots == nil || r.MaxSlotKeepBytes <= 0 {
		return
	}
	warnThreshold := uint64(float64(r.MaxSlotKeepBytes) * LagWarnFraction)
	if warnThreshold == 0 {
		return
	}
	for _, slot := range r.Slots.List() {
		// A slot that has not reserved WAL has no lag (M0149-0078a).
		if slot.Invalidated || slot.RestartLSN == 0 {
			continue
		}
		if slot.RestartLSN >= currentLSN {
			continue
		}
		lag := currentLSN - slot.RestartLSN
		if lag <= warnThreshold {
			continue
		}
		if lag > uint64(r.MaxSlotKeepBytes) {
			// About to be invalidated below; the WARN log fires
			// from the post-invalidation loop instead so we
			// don't double-log the same slot.
			continue
		}
		r.logger().Info("replication slot lag approaching cap",
			"event", EventSlotLagWarning,
			"slot", slot.Name,
			"lag_bytes", lag,
			"max_slot_wal_keep_bytes", r.MaxSlotKeepBytes,
			"warn_fraction", LagWarnFraction)
	}
}

func (r *SlotAwareRetainer) logger() *slog.Logger {
	if r.Logger != nil {
		return r.Logger
	}
	return slog.Default()
}

// logSlotInvalidation is ReportSlotInvalidation (slot.c) for
// RS_INVAL_WAL_REMOVED with no walsender to terminate: a LOG with the bytes
// by which the slot's restart_lsn is behind oldestLSN, the first byte the
// checkpoint keeps, and a hint to raise max_slot_wal_keep_size. M0149-0078h.
func logSlotInvalidation(logger *slog.Logger, inv InvalidatedSlot, oldestLSN uint64) {
	ex := oldestLSN - inv.RestartLSN
	unit := "bytes"
	if ex == 1 {
		unit = "byte"
	}
	logger.Info(fmt.Sprintf("invalidating obsolete replication slot \"%s\"", inv.Name),
		"detail", fmt.Sprintf("The slot's restart_lsn %X/%X exceeds the limit by %d %s.",
			uint32(inv.RestartLSN>>32), uint32(inv.RestartLSN), ex, unit),
		"hint", "You might need to increase \"max_slot_wal_keep_size\".",
		"event", EventSlotInvalidated)
}

// logIdleSlotInvalidation is ReportSlotInvalidation for
// RS_INVAL_IDLE_TIMEOUT. M0149-0037.
func logIdleSlotInvalidation(logger *slog.Logger, inv InvalidatedSlot, timeoutSec int64) {
	logger.Info(fmt.Sprintf("invalidating obsolete replication slot \"%s\"", inv.Name),
		"detail", fmt.Sprintf("The slot's idle time of %ds exceeds the configured \"%s\" duration of %ds.",
			inv.IdleSeconds, "idle_replication_slot_timeout", timeoutSec),
		"hint", fmt.Sprintf("You might need to increase \"%s\".", "idle_replication_slot_timeout"),
		"event", EventSlotInvalidated)
}

// invalidatedNames lists the names of invalidated slots for the summary log.
func invalidatedNames(inv []InvalidatedSlot) []string {
	names := make([]string, len(inv))
	for i, s := range inv {
		names[i] = s.Name
	}
	return names
}

// LastRetainCounts reports the segments the last Retain removed and recycled,
// for the checkpoint complete log line (CheckpointStats.ckpt_segs_removed
// and ckpt_segs_recycled). M0149-0078i.
func (r *SlotAwareRetainer) LastRetainCounts() (removed, recycled int) {
	return int(r.lastRemoved.Load()), int(r.lastRecycled.Load())
}
