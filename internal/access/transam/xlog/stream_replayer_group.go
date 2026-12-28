package xlog

import (
	"context"
	"errors"
)

// SetMinRecoveryPointDir makes Run move the minimum recovery point in the
// pg_control of dataDir ahead of the pages it changes. Must be called before Run.
func (sr *StreamReplayer) SetMinRecoveryPointDir(dataDir string) { sr.minDir = dataDir }

// streamGroups hands out the records of the iterator in groups, see
// minRecoveryPoint. What can hold up or end replay is done between groups.
type streamGroups struct {
	sr    *StreamReplayer
	iter  *RecordIterator
	min   *minRecoveryPoint // nil: each record is a group
	queue []Record
	held  *Record
}

func (sr *StreamReplayer) groups(iter *RecordIterator) (*streamGroups, error) {
	g := &streamGroups{sr: sr, iter: iter}
	var err error
	if sr.minDir != "" {
		g.min, err = newMinRecoveryPoint(sr.minDir, func(end uint64) error {
			if end <= iter.writer.FlushedLSN() {
				return nil
			}
			if err := iter.writer.FlushUpTo(end); !errors.Is(err, ErrLSNNotWritten) {
				return err
			}
			return nil // the records were there: RewindTo came in between and has flushed them
		})
	}
	return g, err
}

// next waits for the next record. target is set if replay ends in front of it.
func (g *streamGroups) next(ctx context.Context) (rec Record, target *StopEval, err error) {
	if len(g.queue) != 0 {
		if ctx.Err() != nil {
			// A query conflict is not waited for any more. The WAL up to the
			// point is durable, so the next start replays the rest.
			return rec, nil, ctx.Err()
		}
		rec, g.queue = g.queue[0], g.queue[1:]
		return rec, nil, nil
	}
	sr := g.sr
	if g.held != nil {
		rec, g.held = *g.held, nil
	} else if rec, err = g.iter.Next(ctx); err != nil {
		return rec, nil, err
	}
	// The recovery loop checks for a requested pause before each record,
	// and holds commit records for recovery_min_apply_delay
	// (xlogrecovery.c PerformWalRecovery). M0149-0013.
	sr.recoveryPausesHere(ctx)
	// recoveryStopsBefore: the target ends replay before this record.
	if ev, stop := sr.targetBefore(rec); stop {
		return rec, &ev, nil
	}
	sr.recoveryApplyDelay(ctx, rec)
	sr.recoveryPausesHere(ctx)
	if ctx.Err() != nil { // it can have ended a wait above
		return rec, nil, ctx.Err()
	}
	if g.min == nil {
		return rec, nil, nil
	}
	recs, held, _, err := g.min.group(rec, g.iter.TryNext, func(r Record) bool {
		_, stop := sr.targetBefore(r)
		return stop || sr.applyDelayLeft(r) > 0
	}, func(r Record) bool {
		_, stop := sr.targetAfter(r)
		return stop || sr.becomesConsistent(r, g.iter.segSize)
	})
	if recs == nil {
		return rec, nil, err
	}
	g.queue, g.held = recs[1:], held // an error of TryNext comes again from Next
	return rec, nil, nil
}

// becomesConsistent: with recovery_target = 'immediate' a group must end where
// the server becomes consistent.
func (sr *StreamReplayer) becomesConsistent(r Record, segSize int64) bool {
	t := sr.target
	if t == nil || !t.Stop.Immediate || t.consistent() {
		return false
	}
	return IsBackupEnd(r, sr.backupStart) || t.ConsistentAt == nil || t.ConsistentAt(endOfRecord(r, segSize))
}
