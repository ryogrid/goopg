package xlog

import (
	"encoding/binary"
	"fmt"

	"github.com/goopg/goopg/internal/access/transam/control"
)

// replayGroupBytes is how much WAL is replayed for one change of the minimum
// recovery point.
const replayGroupBytes = 1 << 20

// minRecoveryPoint is UpdateMinRecoveryPoint. PostgreSQL calls it before a page
// is written, which its buffers make rare. Redo here writes a page at once, so
// the point is moved to the end of a group of records before they are replayed.
type minRecoveryPoint struct {
	dataDir string
	flush   func(end uint64) error // makes the WAL durable; nil: it is
	point   uint64                 // as pg_control has it, or less
	tli     uint32                 // replayEndTLI
}

// newMinRecoveryPoint returns nil if pg_control has no minimum recovery point:
// crash recovery replays all WAL and never sets one.
func newMinRecoveryPoint(dataDir string, flush func(uint64) error) (*minRecoveryPoint, error) {
	cd, err := control.ReadControlFile(dataDir)
	if err != nil || cd == nil || cd.MinRecoveryPoint == 0 {
		return nil, err
	}
	// Nothing is raised before replay passes the point, and that is not on an
	// older timeline.
	return &minRecoveryPoint{dataDir: dataDir, flush: flush, point: cd.MinRecoveryPoint, tli: max(cd.CheckPointCopyThisTLI, cd.MinRecoveryPointTLI)}, nil
}

// group collects first and the records behind it that next returns at once, and
// moves the point. before says that a record must begin another group (it is then
// returned as held), after that it is the last. ok is what next said last.
func (m *minRecoveryPoint) group(first Record, next func() (Record, bool, error), before, after func(Record) bool) (recs []Record, held *Record, ok bool, err error) {
	recs, ok = []Record{first}, true
	for !after(recs[len(recs)-1]) && recs[len(recs)-1].EndLSN-first.StartLSN < replayGroupBytes {
		var r Record
		if r, ok, err = next(); !ok || err != nil {
			break
		}
		if before(r) {
			held = &r
			break
		}
		recs = append(recs, r)
	}
	end, tli := uint64(0), uint32(0)
	for _, r := range recs {
		newTLI := replayTLIOf(r)
		if newTLI != 0 && newTLI != m.tli {
			m.tli = newTLI
		} else if !changesFiles(r) {
			continue
		}
		end, tli = r.EndLSN, m.tli
	}
	if end <= m.point {
		return recs, held, ok, err
	}
	if m.flush != nil {
		if ferr := m.flush(end); ferr != nil {
			return nil, nil, false, fmt.Errorf("wal: minimum recovery point: %w", ferr)
		}
	}
	if uerr := control.UpdateControlFile(m.dataDir, func(cd *control.ControlFileData) {
		if cd.MinRecoveryPoint != 0 && cd.MinRecoveryPoint < end {
			cd.MinRecoveryPoint, cd.MinRecoveryPointTLI = end, tli
		}
	}); uerr != nil {
		return nil, nil, false, fmt.Errorf("wal: minimum recovery point: %w", uerr)
	}
	m.point = end
	return recs, held, ok, err
}

// replayTLIOf is the timeline a record switches replay to (ApplyWalRecord), or 0.
func replayTLIOf(r Record) uint32 {
	if r.XLog == nil || r.XLog.Header.Rmid != RmgrXLog {
		return 0
	}
	switch r.XLog.Header.Info & XLRRmgrInfoMask {
	case xlogXLogCheckpointShutdown:
		if f, _, ok := decodeCheckPointStruct(checkpointStructOf(r)); ok {
			return f.ThisTLI
		}
	case xlogXLogEndOfRecovery:
		if len(r.XLog.MainData) >= 12 {
			return binary.LittleEndian.Uint32(r.XLog.MainData[8:]) // xl_end_of_recovery
		}
	}
	return 0
}

// changesFiles reports whether replay of a record can write something that must
// not be older than the consistent state: all but the records known not to.
func changesFiles(r Record) bool {
	if isCheckpointRecord(r) {
		return false
	}
	if r.XLog == nil {
		return true
	}
	switch r.XLog.Header.Rmid {
	case RmgrStandby, RmgrLogicalMessage:
		return false
	case RmgrXLog:
		switch r.XLog.Header.Info & XLRRmgrInfoMask {
		case xlogXLogNoop, xlogXLogNextOid, xlogXLogSwitch, xlogXLogBackupEnd, xlogXLogRestorePoint,
			xlogXLogFPWChange, xlogXLogEndOfRecovery, xlogXLogOverwriteContrecord, xlogXLogCheckpointRedo:
			return false
		}
	}
	return true
}

// grouped returns next with the minimum recovery point moved ahead of what it
// returns. rr.inGroup is set for all records of a group but the first: nothing
// may end replay between them.
func (rr *redoRun) grouped(next func() (Record, bool, error)) func() (Record, bool, error) {
	var queue []Record
	var held *Record
	var err error
	ok := true
	return func() (Record, bool, error) {
		if len(queue) != 0 {
			r := queue[0]
			queue, rr.inGroup = queue[1:], true
			return r, true, nil
		}
		rr.inGroup = false
		var first Record
		if held != nil {
			first, held = *held, nil
		} else {
			if ok && err == nil {
				first, ok, err = next()
			}
			if !ok || err != nil {
				return Record{}, false, err
			}
		}
		stops := rr.looksForStop(first)
		if rr.interrupted != nil && rr.interrupted() || stops && rr.stopsBefore(first) {
			return first, true, nil // it is not replayed
		}
		cons := *rr.cons
		recs, h, o, e := rr.min.group(first, next, rr.stopsBefore, func(r Record) bool {
			end := r.EndLSN
			if rr.segSize != 0 {
				end = endOfRecord(r, rr.segSize)
			}
			cons.Replayed(&r, end)
			if cons.Reached != rr.cons.Reached {
				return true
			}
			_, hit := rr.stop.StopsAfter(r, cons.Reached)
			return hit && (stops || r.StartLSN != first.StartLSN)
		})
		if recs == nil {
			return Record{}, false, e
		}
		queue, held, ok, err = recs[1:], h, o, e
		return first, true, nil
	}
}

// looksForStop: PostgreSQL does not replay the checkpoint record that recovery
// starts from if it is the first, so no target is looked for in it.
func (rr *redoRun) looksForStop(r Record) bool {
	return rr.cons != nil && rr.stop.Requested() && (rr.lastEnd != 0 || r.StartLSN-1 != rr.checkpoint)
}

func (rr *redoRun) stopsBefore(r Record) bool {
	_, hit := rr.stop.StopsBefore(r, rr.cons.Reached)
	return hit && rr.stop.Requested()
}
