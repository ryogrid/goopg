package xlog

import (
	"encoding/binary"
	"fmt"
	"time"

	"github.com/goopg/goopg/internal/access/transam/control"
)

// RecoveryStop is the recovery target: recovery_target_lsn (Set when that
// setting is non-empty), recovery_target_xid (XidSet), and
// recovery_target_inclusive. At most one target is set (the
// "multiple recovery targets specified" check).
type RecoveryStop struct {
	Set       bool
	LSN       uint64 // PG LSN (0-based)
	XidSet    bool
	Xid       uint32
	NameSet   bool   // recovery_target_name
	Name      string // a restore point (pg_create_restore_point)
	TimeSet   bool   // recovery_target_time
	Time      int64  // TimestampTz: microseconds since 2000-01-01
	Immediate bool   // recovery_target = 'immediate'
	Inclusive bool
}

// StopKind is which recovery target stopped recovery.
type StopKind int

const (
	StopAtLSN StopKind = iota + 1
	StopAtXid
	StopAtTime
	StopAtName
	StopAtImmediate
)

// StopReason is getRecoveryStopReason's text, which the promotion writes
// as the new timeline history's reason: "before|after LSN X/X\n" (the
// trailing newline is upstream's) when an LSN target stopped recovery,
// "no recovery target specified" otherwise.
func (r ArchiveRecoveryResult) StopReason() string {
	if !r.ReachedTarget {
		return "no recovery target specified"
	}
	when := "before"
	if r.StopAfter {
		when = "after"
	}
	switch r.StopKind {
	case StopAtXid:
		return fmt.Sprintf("%s transaction %d", when, r.StopXid)
	case StopAtTime:
		return fmt.Sprintf("%s %s\n", when, pgTimestampTzString(r.StopXactTime))
	case StopAtName:
		return fmt.Sprintf("at restore point \"%s\"", r.StopName)
	case StopAtImmediate:
		return "reached consistency"
	}
	return fmt.Sprintf("%s LSN %X/%X\n", when, uint32(r.StopLSN>>32), uint32(r.StopLSN))
}

// StopMessage is the LOG line recoveryStopsBefore/After writes when the
// target is reached: "recovery stopping before|after WAL location (LSN)
// "X/X"", or "recovery stopping before|after commit|abort of transaction N,
// time T" (T as timestamptz_to_str in the server's zone).
func (r ArchiveRecoveryResult) StopMessage() string {
	when := "before"
	if r.StopAfter {
		when = "after"
	}
	switch r.StopKind {
	case StopAtXid, StopAtTime:
		what := "abort"
		if r.StopIsCommit {
			what = "commit"
		}
		return fmt.Sprintf("recovery stopping %s %s of transaction %d, time %s", when, what, r.StopXid, pgTimestampTzString(r.StopXactTime))
	case StopAtName:
		return fmt.Sprintf("recovery stopping at restore point \"%s\", time %s", r.StopName, pgTimestampTzString(r.StopXactTime))
	case StopAtImmediate:
		return "recovery stopping after reaching consistency"
	}
	return fmt.Sprintf("recovery stopping %s WAL location (LSN) \"%X/%X\"", when, uint32(r.StopLSN>>32), uint32(r.StopLSN))
}

// pgTimestampTzString is timestamptz_to_str for a TimestampTz (microseconds
// since 2000-01-01) in the server's local zone.
func pgTimestampTzString(ts int64) string {
	const pgEpochUnixMicros = 946684800 * 1000000
	return time.UnixMicro(ts + pgEpochUnixMicros).Format("2006-01-02 15:04:05.999999-07")
}

// StopEval is one record's recovery-target verdict: which target it reaches,
// whether recovery stops after applying it (else before), and what
// StopMessage / StopReason report.
type StopEval struct {
	Kind     StopKind
	After    bool
	LSN      uint64 // the record's PG ReadRecPtr (LSN targets)
	Xid      uint32
	IsCommit bool
	Time     int64 // xact_time, or the restore point's time
	Name     string
}

func (ev StopEval) fill(res *ArchiveRecoveryResult) {
	res.StopKind = ev.Kind
	switch ev.Kind {
	case StopAtLSN:
		res.StopLSN = ev.LSN
	case StopAtXid, StopAtTime:
		res.StopXid, res.StopIsCommit, res.StopXactTime = ev.Xid, ev.IsCommit, ev.Time
	case StopAtName:
		res.StopName, res.StopXactTime = ev.Name, ev.Time
	}
}

// Result is the ArchiveRecoveryResult view of a reached target, for its
// StopMessage and StopReason texts.
func (ev StopEval) Result() ArchiveRecoveryResult {
	res := ArchiveRecoveryResult{ReachedTarget: true, StopAfter: ev.After}
	ev.fill(&res)
	return res
}

// Requested reports whether there is a recovery target.
func (s RecoveryStop) Requested() bool {
	return s.Set || s.XidSet || s.NameSet || s.TimeSet || s.Immediate
}

// xactEnd returns the transaction that r ends, for a prepared one its own xid
// and not that of the record, and the time.
func xactEnd(r Record) (xid uint32, isCommit bool, t int64, ok bool) {
	if r.XLog == nil || r.XLog.Header.Rmid != RmgrXact {
		return 0, false, 0, false
	}
	id, isCommit, ok := replayedXactInfo(r)
	if ok && len(r.XLog.MainData) >= 8 {
		t = int64(binary.LittleEndian.Uint64(r.XLog.MainData[:8]))
	}
	return uint32(id), isCommit, t, ok
}

// StopsBefore is recoveryStopsBefore: recovery ends in front of r. consistent
// is reachedConsistency before r is applied.
func (s RecoveryStop) StopsBefore(r Record, consistent bool) (StopEval, bool) {
	if s.Immediate && consistent {
		return StopEval{Kind: StopAtImmediate}, true
	}
	if s.Set && !s.Inclusive && r.StartLSN-1 >= s.LSN {
		return StopEval{Kind: StopAtLSN, LSN: r.StartLSN - 1}, true
	}
	if !s.TimeSet && (!s.XidSet || s.Inclusive) {
		return StopEval{}, false
	}
	xid, isCommit, t, ok := xactEnd(r)
	if !ok {
		return StopEval{}, false
	}
	ev := StopEval{Kind: StopAtXid, Xid: xid, IsCommit: isCommit, Time: t}
	if s.XidSet {
		// Equal only: xids are given at the start, not in the order of the ends.
		return ev, xid == s.Xid
	}
	// Many transactions can have the same time: after the last of them, or in
	// front of the first.
	ev.Kind = StopAtTime
	return ev, t > s.Time || !s.Inclusive && t == s.Time
}

// StopsAfter is recoveryStopsAfter: recovery ends behind r, which has been
// applied. consistent is reachedConsistency with r.
func (s RecoveryStop) StopsAfter(r Record, consistent bool) (StopEval, bool) {
	switch {
	case s.NameSet:
		name, t, ok := RestorePointOf(r)
		return StopEval{Kind: StopAtName, After: true, Name: name, Time: t}, ok && name == s.Name
	case s.Set:
		return StopEval{Kind: StopAtLSN, After: true, LSN: r.StartLSN - 1}, s.Inclusive && r.StartLSN-1 >= s.LSN
	case s.XidSet && s.Inclusive:
		xid, isCommit, t, ok := xactEnd(r)
		return StopEval{Kind: StopAtXid, After: true, Xid: xid, IsCommit: isCommit, Time: t}, ok && xid == s.Xid
	case s.Immediate:
		return StopEval{Kind: StopAtImmediate, After: true}, consistent
	}
	return StopEval{}, false
}

// Consistency is what CheckRecoveryConsistency decides by.
type Consistency struct {
	// MinRecoveryPoint is 0 in crash recovery: all of the WAL is needed.
	MinRecoveryPoint uint64
	// BackupStart, BackupEnd and BackupEndRequired are pg_control's.
	BackupStart, BackupEnd uint64
	BackupEndRequired      bool
	Reached                bool
}

// ConsistencyOf reads pg_control for a server that is in archive recovery:
// its minimum recovery point is not before the redo point (InitWalRecovery).
func ConsistencyOf(cd *control.ControlFileData) Consistency {
	return Consistency{
		MinRecoveryPoint: max(cd.MinRecoveryPoint, cd.CheckPointCopyRedo, 1),
		BackupStart:      cd.BackupStartPoint, BackupEnd: cd.BackupEndPoint, BackupEndRequired: cd.BackupEndRequired,
	}
}

// Replayed notes that the WAL is replayed up to end, and that r, if it is not
// nil, was the last record.
func (c *Consistency) Replayed(r *Record, end uint64) {
	if r != nil && IsBackupEnd(*r, c.BackupStart) {
		c.BackupEndRequired = false
		if c.MinRecoveryPoint != 0 {
			c.MinRecoveryPoint = max(c.MinRecoveryPoint, end)
		}
	}
	if c.MinRecoveryPoint == 0 {
		return
	}
	if c.BackupEnd != 0 && c.BackupEnd <= end {
		c.BackupEnd, c.BackupEndRequired = 0, false
	}
	c.Reached = c.Reached || !c.BackupEndRequired && c.BackupEnd == 0 && c.MinRecoveryPoint <= end
}

// ErrStopBeforeConsistent is the error for a target that is reached too early.
func ErrStopBeforeConsistent() error {
	return &RecoveryFatalError{Msg: "requested recovery stop point is before consistent recovery point"}
}
