// Archive recovery: fetch missing WAL segments via restore_command,
// replay them, and promote when the archive is exhausted.
//
// RunArchiveRecovery is called at startup when recovery.signal is
// present. It mirrors upstream PostgreSQL's archive-recovery loop in
// xlogrecovery.c: the server reads local WAL segments first, then
// fetches any missing segments from the archive via restore_command,
// replays them, and promotes to a new timeline when the archive is
// exhausted.
//
// See docs/design/0130-0009-recovery-signal-archive-recovery.md.

package xlog

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/goopg/goopg/internal/access/transam/control"
	"github.com/goopg/goopg/internal/storage"
)

// TimelineSpan is one timeline on the expected history of archive recovery:
// its ID and the WAL position it began at (0 for the oldest).
type TimelineSpan struct {
	TLI   uint32
	Begin uint64
}

// ArchiveRecoveryResult is what archive recovery hands the promotion that
// follows it.
type ArchiveRecoveryResult struct {
	// StartOfLog is the start of the first segment recovery read: the
	// segment of backup_label's redo when there is a label.
	StartOfLog uint64
	// EndOfLog is the end of the last record replayed — PG's EndOfLog, the
	// timeline switch point the promotion writes into the new timeline's
	// history file (xlog.c StartupXLOG → writeTimeLineHistory) and where the
	// new timeline's WAL begins. LastStart is that record's StartLSN; the
	// first record on the new timeline names LastStart-1 as its xl_prev
	// (0-based), as the streaming promotion does (StreamReplayer.LastApplied).
	// Both are 0 when nothing was replayed.
	EndOfLog, LastStart uint64
	// EndTLI is the timeline of the last segment replayed (PG's
	// EndOfLogTLI); 0 when nothing was replayed.
	EndTLI uint32
	// NewestTLI is the newest timeline whose history file exists locally or
	// in the archive, probing from the target (findNewestTimeLine). The
	// promotion's new timeline is NewestTLI+1, so it cannot collide with one
	// already in the archive.
	NewestTLI uint32
	// TargetTLI is the recovery target timeline (recoveryTargetTLI): the
	// timeline whose history recovery follows.
	TargetTLI uint32
	// ReachedTarget reports that the LSN target stopped recovery at StopLSN
	// (the ReadRecPtr of the record it stopped at), after applying that
	// record when StopAfter (recoveryStopLSN / recoveryStopAfter).
	ReachedTarget bool
	StopKind      StopKind
	StopLSN       uint64
	StopAfter     bool
	// StopXid, StopIsCommit and StopXactTime describe the transaction end
	// record an xid target stopped at (recoveryStopXid, recoveryStopTime:
	// xact_time, microseconds since 2000-01-01).
	StopXid      uint32
	StopIsCommit bool
	StopXactTime int64
	// StopName is the restore point a recovery_target_name stop was at.
	StopName string
	// StopPoint is where the recovered WAL ends at the target, as a PG
	// position: the stop record's start, or its end when StopAfter.
	StopPoint uint64
	// TargetHistory is TargetTLI's history file as read (nil for timeline 1
	// or when it has none). The history file is read through RECOVERYHISTORY
	// and not kept in pg_wal, so the promotion builds the new timeline's
	// history from these entries.
	TargetHistory []TimelineHistoryEntry
	// Timelines is the expected history, oldest first (expectedTLEs).
	Timelines []TimelineSpan
}

// TargetTimelineGoal is recovery_target_timeline's kind
// (RecoveryTargetTimeLineGoal); the zero value is 'latest', the default.
type TargetTimelineGoal int

const (
	TargetTimelineLatest  TargetTimelineGoal = iota // 'latest': findNewestTimeLine
	TargetTimelineCurrent                           // 'current': pg_control's timeline
	TargetTimelineNumeric                           // an explicit timeline ID
)

// TargetTimeline is recovery_target_timeline: the goal and, for
// TargetTimelineNumeric, the requested timeline.
type TargetTimeline struct {
	Goal TargetTimelineGoal
	TLI  uint32
}

// RunArchiveRecovery executes the archive-recovery loop, following the
// timeline history as PG's recovery does with recovery_target_timeline =
// 'latest' (the default):
//  1. The start timeline is pg_control's checkpoint timeline. The newest
//     timeline is found by probing <tli>.history files upward from it,
//     locally or through restore_command (findNewestTimeLine), and the
//     expected history is that timeline's history file (readTimeLineHistory)
//     — the start timeline must be on it.
//  2. From the highest local segment onward, each segment is read from the
//     newest expected timeline that has it, skipping a timeline that began
//     after the segment and never going back to an older timeline than the
//     last segment's (XLogFileReadAnyTLI). A missing segment is fetched with
//     restore_command; when no timeline has it, the archive is exhausted.
//  3. Each segment's records are replayed into mgr (idempotent via pd_lsn).
//
// Starting at the highest local segment, not after it, picks up a newer
// timeline's copy of the segment holding a timeline switch.
//
// segmentSize of 0 means "derive from the cluster's own WAL" (via
// detectSegmentSizeAt / DefaultSegmentSize).
func RunArchiveRecovery(mgr *storage.Manager, dataDir, restoreCommand string, segmentSize int64) (ArchiveRecoveryResult, error) {
	return RunArchiveRecoveryWith(context.Background(), mgr, dataDir, func() string { return restoreCommand }, segmentSize, TargetTimeline{}, RecoveryStop{})
}

// RunArchiveRecoveryWith is RunArchiveRecovery with restore_command read
// through restoreCommand before every archive fetch. restore_command is
// PGC_SIGHUP and RestoreArchivedFile reads recoveryRestoreCommand at each
// call, so a reload processed while recovery runs (the startup process's
// ProcessStartupProcInterrupts) changes the command the next fetch uses.
//
// ctx is the shutdown request: it is checked before every fetch and every
// segment replay (ProcessStartupProcInterrupts' shutdown_requested) and
// cancels a running restore_command (StartupProcShutdownHandler while
// in_restore_command); either way the result wraps ErrRecoveryShutdown and
// recovery is left unfinished. A *RestoreFatalError from a fetch aborts
// recovery instead of ending it, as upstream's FATAL does.
// ArchiveReplayHooks are optional callbacks archive recovery invokes as it
// replays. Xact gets every replayed commit or abort, subtransactions first
// and then the top-level xid — xact_redo_commit / xact_redo_abort's clog
// stamping (TransactionIdCommitTree), which goopg keeps in the live
// transaction manager rather than in page replay. M0149-0021.
type ArchiveReplayHooks struct {
	// LocalEnd is where the first pass over pg_wal ended, 0 if there was none.
	LocalEnd uint64
	Xact func(xid storage.TransactionID, committed bool)
	// Prepare gets each replayed XLOG_XACT_PREPARE's end LSN and state
	// buffer (xact_redo's PrepareRedoAdd), so the prepared transaction
	// survives recovery; PreparedFinish gets the xid a COMMIT PREPARED or
	// ABORT PREPARED ends (PrepareRedoRemove). M0149-0024.
	Prepare        func(endLSN uint64, state []byte)
	PreparedFinish func(xid storage.TransactionID)
}

func RunArchiveRecoveryWith(ctx context.Context, mgr *storage.Manager, dataDir string, restoreCommand func() string, segmentSize int64, target TargetTimeline, stop RecoveryStop, hooks ...ArchiveReplayHooks) (ArchiveRecoveryResult, error) {
	var res ArchiveRecoveryResult
	walDir := filepath.Join(dataDir, "pg_wal")

	highestSeg, err := highestLocalSegment(walDir)
	if err != nil {
		return res, fmt.Errorf("wal: archive recovery: scan local segments: %w", err)
	}
	if segmentSize <= 0 {
		var firstSeg uint64
		if highestSeg >= 0 {
			firstSeg = uint64(highestSeg)
		}
		segmentSize = detectSegmentSizeAt(walDir, firstSeg)
		if segmentSize <= 0 {
			segmentSize = WALSegmentSize()
		}
	}

	startTLI := uint32(1)
	// %r: the file holding the oldest restartpoint's redo
	// (GetOldestRestartPoint — pg_control's checkPointCopy). Start-time
	// recovery takes no restartpoints, so it is fixed for the whole pass.
	lastRestartPointFname := XLogFileName(0, 0, segmentSize)
	// CheckPointLoc: the latest checkpoint record (pg_control, or
	// backup_label's CHECKPOINT LOCATION), which must lie on the start timeline
	// in the target's history.
	var checkPointLoc uint64
	// redoLSN is where replay starts (InitWalRecovery: checkPoint.redo
	// from pg_control) — not the last checkpoint record of the first
	// segment, which would skip whatever the archive holds between the
	// backup's redo and that checkpoint (an XLOG_PARAMETER_CHANGE, for
	// one). 0 keeps the goopg scan fallback when there is no pg_control.
	var redoLSN uint64
	if cd, err := control.ReadControlFile(dataDir); err == nil && cd != nil && cd.CheckPointCopyThisTLI != 0 {
		startTLI = cd.CheckPointCopyThisTLI
		checkPointLoc = cd.CheckPoint
		redoLSN = cd.CheckPointCopyRedo
		lastRestartPointFname = XLogFileName(cd.CheckPointCopyThisTLI, cd.CheckPointCopyRedo/uint64(segmentSize), segmentSize)
	}
	// read_backup_label (InitWalRecovery): a backup_label overrides
	// pg_control's checkpoint — a low-level backup copies pg_control last,
	// so its checkpoint may be later than the backup's start, and replay
	// must begin at the label's redo or everything in between is lost.
	label, haveLabel, err := ReadBackupLabel(dataDir)
	if err != nil {
		return res, err
	}
	// consistentAt is where archive recovery is consistent for
	// recovery_target = 'immediate': pg_control's minimum recovery point or
	// backup end, and never before the redo point.
	consistentAt := redoLSN
	var backupEnd uint64 // of a backup made on a standby
	if cd, err := control.ReadControlFile(dataDir); err == nil && cd != nil {
		consistentAt = max(consistentAt, cd.MinRecoveryPoint, cd.BackupEndPoint)
		backupEnd = cd.MinRecoveryPoint
	}
	if haveLabel {
		redoLSN, checkPointLoc = label.StartLSN, label.CheckpointLSN
		consistentAt = max(consistentAt, label.StartLSN)
		if label.TLI != 0 {
			startTLI = label.TLI
		}
		slog.Info(label.StartingBackupRecoveryMessage())
	}
	// have reports whether name was restored from the archive or, failing
	// that, is in pg_wal — XLogFileReadAnyTLI tries XLOG_FROM_ARCHIVE
	// before XLOG_FROM_PG_WAL because the local copy may be an old or
	// partly-filled version restored with the base backup; a restored copy
	// replaces it. A shutdown request or a FATAL restore failure is
	// returned as the error.
	have := func(name, recoverName string, expectedSize int64) (bool, error) {
		if ctx.Err() != nil {
			return false, ErrRecoveryShutdown
		}
		if cmd := restoreCommand(); cmd != "" {
			err := RestoreArchivedFileContext(ctx, cmd, walDir, name, recoverName, expectedSize, lastRestartPointFname)
			if err == nil {
				return true, nil
			}
			var fatal *RestoreFatalError
			if errors.Is(err, ErrRecoveryShutdown) || errors.As(err, &fatal) {
				return false, err
			}
		}
		if _, err := os.Stat(filepath.Join(walDir, name)); err == nil {
			return true, nil
		}
		return false, nil
	}
	// FinishWalRecovery: a partial RECOVERYXLOG or a leftover
	// RECOVERYHISTORY is removed when archive recovery ends.
	defer func() {
		_ = os.Remove(filepath.Join(walDir, RecoveryXLogName))
		_ = os.Remove(filepath.Join(walDir, RecoveryHistoryName))
	}()
	// historyPath finds tli's history file the way readTimeLineHistory and
	// existsTimeLineHistory do in archive recovery: restored from the
	// archive into RECOVERYHISTORY (not kept in pg_wal), else the pg_wal
	// copy. ok is false when neither has it.
	historyPath := func(tli uint32) (string, bool, error) {
		if ctx.Err() != nil {
			return "", false, ErrRecoveryShutdown
		}
		name := TimelineHistoryFileName(tli)
		if cmd := restoreCommand(); cmd != "" {
			err := RestoreArchivedFileTemp(ctx, cmd, walDir, name, RecoveryHistoryName, lastRestartPointFname)
			if err == nil {
				return filepath.Join(walDir, RecoveryHistoryName), true, nil
			}
			var fatal *RestoreFatalError
			if errors.Is(err, ErrRecoveryShutdown) || errors.As(err, &fatal) {
				return "", false, err
			}
		}
		local := filepath.Join(walDir, name)
		if _, err := os.Stat(local); err == nil {
			return local, true, nil
		}
		return "", false, nil
	}
	// findNewestTimeLine: the newest timeline whose history file exists,
	// probing upward from start.
	findNewest := func(start uint32) (uint32, error) {
		newest := start
		for probe := start + 1; ; probe++ {
			_, ok, err := historyPath(probe)
			if err != nil {
				return 0, err
			}
			if !ok {
				return newest, nil
			}
			newest = probe
		}
	}
	// validateRecoveryParameters' recovery_target_timeline step.
	targetTLI := startTLI
	switch target.Goal {
	case TargetTimelineNumeric:
		// Timeline 1 does not have a history file, all else should.
		if target.TLI != 1 {
			_, ok, err := historyPath(target.TLI)
			if err != nil {
				return res, fmt.Errorf("wal: archive recovery: %w", err)
			}
			if !ok {
				return res, &RestoreFatalError{Msg: fmt.Sprintf("recovery target timeline %d does not exist", target.TLI)}
			}
		}
		targetTLI = target.TLI
	case TargetTimelineLatest:
		newest, err := findNewest(startTLI)
		if err != nil {
			return res, fmt.Errorf("wal: archive recovery: %w", err)
		}
		targetTLI = newest
	}
	res.TargetTLI = targetTLI
	// The promotion's new timeline is findNewestTimeLine(recoveryTargetTLI)
	// + 1 whatever the target, so it cannot collide with an archived one.
	res.NewestTLI = targetTLI
	if target.Goal != TargetTimelineLatest {
		newest, err := findNewest(targetTLI)
		if err != nil {
			return res, fmt.Errorf("wal: archive recovery: %w", err)
		}
		res.NewestTLI = newest
	}
	// expectedTLEs = readTimeLineHistory(recoveryTargetTLI), read through
	// RECOVERYHISTORY; the entries are kept verbatim for the promotion's
	// writeTimeLineHistory, which copies the parent's history the same way.
	// The start timeline must be on it (InitWalRecovery's "not a child"
	// FATAL).
	res.Timelines = []TimelineSpan{{TLI: startTLI}}
	if targetTLI != 1 {
		path, ok, err := historyPath(targetTLI)
		if err != nil {
			return res, fmt.Errorf("wal: archive recovery: %w", err)
		}
		var entries []TimelineHistoryEntry
		if ok {
			if entries, err = ReadHistoryFile(path); err != nil {
				return res, fmt.Errorf("wal: archive recovery: %w", err)
			}
		}
		res.TargetHistory = entries
	}
	if targetTLI != startTLI {
		res.Timelines = res.Timelines[:0]
		var begin uint64
		onHistory := false
		for _, e := range res.TargetHistory {
			res.Timelines = append(res.Timelines, TimelineSpan{TLI: e.TLI, Begin: begin})
			begin = e.SwitchLSN
			onHistory = onHistory || e.TLI == startTLI
		}
		res.Timelines = append(res.Timelines, TimelineSpan{TLI: targetTLI, Begin: begin})
		// InitWalRecovery: the checkpoint must lie on its own timeline in
		// the target's history. tliSwitchPoint fails first when the start
		// timeline is not in that history at all; otherwise the checkpoint
		// must precede the point where the target forked off from it
		// (tliOfPointInHistory(CheckPointLoc, expectedTLEs) == CheckPointTLI).
		if !onHistory {
			return res, &RestoreFatalError{Msg: fmt.Sprintf("requested timeline %d is not in this server's history", startTLI)}
		}
		for _, e := range res.TargetHistory {
			if e.TLI == startTLI && checkPointLoc >= e.SwitchLSN {
				return res, &RestoreFatalError{
					Msg: fmt.Sprintf("requested timeline %d is not a child of this server's history", targetTLI),
					Detail: fmt.Sprintf("Latest checkpoint in file \"pg_control\" is at %X/%X on timeline %d, but in the history of the requested timeline, the server forked off from that timeline at %X/%X.",
						uint32(checkPointLoc>>32), uint32(checkPointLoc), startTLI, uint32(e.SwitchLSN>>32), uint32(e.SwitchLSN)),
				}
			}
		}
	}
	// restoreTimeLineHistoryFiles(checkpoint TLI, recoveryTargetTLI)
	// (StartupXLOG): the history files of the timelines between the start
	// and the target — not the target's own — are copied into pg_wal for a
	// cascading standby or a later archive.
	for tli := startTLI; tli < targetTLI; tli++ {
		if tli == 1 {
			continue
		}
		err := RestoreArchivedFileContext(ctx, restoreCommand(), walDir, TimelineHistoryFileName(tli), RecoveryHistoryName, 0, lastRestartPointFname)
		var fatal *RestoreFatalError
		if errors.Is(err, ErrRecoveryShutdown) || errors.As(err, &fatal) {
			return res, fmt.Errorf("wal: archive recovery: %w", err)
		}
	}

	start := redoLSN
	if start == 0 && highestSeg >= 0 {
		start = uint64(highestSeg) * uint64(segmentSize)
	}
	stops := stop.Set || stop.XidSet || stop.NameSet || stop.TimeSet || stop.Immediate
	if !haveLabel {
		for _, h := range hooks {
			start = max(start, h.LocalEnd) // replayed before
		}
	}
	res.StartOfLog = start - start%uint64(segmentSize)
	if stops {
		start = res.StartOfLog // the target can be in front of LocalEnd
	}

	// The segments are one stream: a record can go on in the next one. For
	// each segment the timeline is chosen when it is reached.
	curTLI := startTLI
	chosen := map[uint64]uint32{}
	find := func(seg uint64) (string, error) {
		if tli, ok := chosen[seg]; ok {
			return filepath.Join(walDir, FormatSegmentNameTLI(seg, tli)), nil
		}
		for i := len(res.Timelines) - 1; i >= 0; i-- {
			sp := res.Timelines[i]
			if sp.TLI < curTLI {
				break // don't bother looking at too-old timelines
			}
			if sp.Begin != 0 && seg < sp.Begin/uint64(segmentSize) {
				continue // the segment predates this timeline
			}
			name := FormatSegmentNameTLI(seg, sp.TLI)
			ok, err := have(name, RecoveryXLogName, segmentSize)
			if err != nil {
				return "", err
			}
			if ok {
				chosen[seg], curTLI = sp.TLI, sp.TLI
				return filepath.Join(walDir, name), nil
			}
		}
		return "", nil // archive exhausted — the normal end
	}
	open := func(lsn uint64) (*walReader, *walFiles, error) {
		src := newWALFiles(walDir, segmentSize)
		src.find = find
		r := pageReader(src, segmentSize, lsn, walReaderWindow)
		r.noLookBehind = true
		return r, src, r.skipContRecord()
	}
	r, src, err := open(start)
	defer src.close()
	if err != nil {
		return res, fmt.Errorf("wal: archive recovery: %w", err)
	}

	// recoveryStopsBefore / recoveryStopsAfter: recovery ends before the
	// record that reaches the target, or after applying it.
	//
	// recovery_target_xid: only the end record of that transaction —
	// a COMMIT or an ABORT whose xl_xid equals the target (equality,
	// never "greater": xids are assigned at start, not in completion
	// order) — ends recovery, before it or after applying it.
	next := func() (Record, bool, error) {
		for !res.ReachedTarget {
			rec, ok, err := r.next()
			if !ok || err != nil {
				return rec, false, err
			}
			if label.EndRequired && (IsBackupEnd(rec, label.StartLSN) || label.FromStandby && rec.EndLSN >= backupEnd) {
				label.EndRequired = false
			}
			if stops {
				if ev, hit := EvaluateRecoveryStop(stop, rec, rec.EndLSN >= consistentAt && !label.EndRequired); hit {
					ev.fill(&res)
					res.ReachedTarget, res.StopAfter = true, ev.After
					res.StopPoint = rec.StartLSN - 1 // 1-based internal start -> PG ReadRecPtr
					if !ev.After {
						break
					}
					res.StopPoint = rec.EndLSN
				}
			}
			// Behind a segment switch the new timeline begins in the next segment.
			res.EndOfLog, res.LastStart = endOfRecord(rec, segmentSize), rec.StartLSN
			res.EndTLI = chosen[(rec.EndLSN-1)/uint64(segmentSize)]
			if rec.EndLSN > start {
				return rec, true, nil
			}
		}
		return Record{}, false, nil
	}
	rr := redoRun{mgr: mgr, interrupted: func() bool { return ctx.Err() != nil }, record: func(rec Record) error {
		for _, h := range hooks {
			h.replayed(rec)
		}
		return nil
	}}
	err = rr.run(next, func(rec Record) (func() (Record, bool, error), func()) {
		ahead, src, err := open(rec.EndLSN)
		return func() (Record, bool, error) {
			for err == nil {
				next, ok, err := ahead.next()
				if !ok || err != nil || next.EndLSN > rec.EndLSN {
					return next, ok, err
				}
			}
			return Record{}, false, err
		}, src.close
	})
	if err != nil {
		return res, fmt.Errorf("wal: archive recovery: %w", err)
	}
	if label.EndRequired && res.ReachedTarget {
		return res, &RestoreFatalError{Msg: "requested recovery stop point is before consistent recovery point"}
	} else if label.EndRequired {
		return res, errBackupEndMissing()
	}
	return res, nil
}

// replayed calls the hooks for a record.
func (h ArchiveReplayHooks) replayed(r Record) {
	finishesPrepared := false
	if r.XLog != nil && r.XLog.Header.Rmid == RmgrXact {
		switch r.XLog.Header.Info & xlogXactOpMask {
		case xlogXactPrepare:
			if h.Prepare != nil {
				h.Prepare(r.EndLSN, append([]byte(nil), r.XLog.MainData...))
			}
		case xlogXactCommitPrepared, xlogXactAbortPrepared:
			finishesPrepared = true
		}
	}
	xid, committed, ok := replayedXactInfo(r)
	if !ok {
		return
	}
	if h.Xact != nil {
		for _, sub := range replayedSubxacts(r) {
			h.Xact(sub, committed)
		}
		h.Xact(xid, committed)
	}
	if finishesPrepared && h.PreparedFinish != nil {
		h.PreparedFinish(xid)
	}
}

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
		return fmt.Sprintf("%s %s", when, pgTimestampTzString(r.StopXactTime))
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

// highestLocalSegment returns the highest segment number found in walDir
// by scanning for files matching the WAL segment naming pattern.
// Returns -1 when no segments exist (fresh basebackup with empty pg_wal).
func highestLocalSegment(walDir string) (int, error) {
	entries, err := os.ReadDir(walDir)
	if err != nil {
		if os.IsNotExist(err) {
			return -1, nil
		}
		return -1, fmt.Errorf("wal: readdir %s: %w", walDir, err)
	}
	highest := -1
	for _, e := range entries {
		name := e.Name()
		// WAL segment names are 24 hex digits (8 TLI + 8 log + 8 seg).
		if len(name) != 24 {
			continue
		}
		// The absolute segment number: log and segment-in-log, at the
		// cluster's segment size (the low 8 hex digits alone wrap every
		// 4 GB of WAL).
		if _, segNo, ok := ParseXLogFileName(name, WALSegmentSize()); ok {
			if int(segNo) > highest {
				highest = int(segNo)
			}
		}
	}
	return highest, nil
}

// ReadSegmentRecords reads and decodes WAL records from a single
// segment at segNo in walDir. The records carry absolute LSNs
// (including the base offset from segNo * segmentSize), matching the
// values the WAL writer assigned and the page pd_lsn headers use for
// idempotency.
func ReadSegmentRecords(walDir string, segNo uint64, segmentSize int64) ([]Record, error) {
	stream, err := readStreamFrom(walDir, segmentSize, segNo)
	if err != nil {
		return nil, err
	}
	if len(stream) == 0 {
		return nil, nil
	}
	baseOffset := segNo * uint64(segmentSize)
	return readAllPageAware(stream, segmentSize, baseOffset)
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

// EvaluateRecoveryStop is recoveryStopsBefore and recoveryStopsAfter for one
// record (xlogrecovery.c), shared by archive recovery and a standby's
// continuous replay:
//   - an LSN target stops at the first record whose ReadRecPtr reaches it,
//     after it when recovery_target_inclusive, else before;
//   - an xid target at that transaction's COMMIT or ABORT, likewise;
//   - a time target at a transaction end: inclusive stops after one at
//     exactly the target and before a later one, exclusive before one at or
//     past it;
//   - a name target after the matching XLOG_RESTORE_POINT;
//   - 'immediate' after the record that makes recovery consistent.
//
// consistent reports whether recovery is consistent once r is applied.
func EvaluateRecoveryStop(stop RecoveryStop, r Record, consistent bool) (StopEval, bool) {
	readRecPtr := r.StartLSN - 1 // 1-based internal start -> PG ReadRecPtr
	isXactEnd, isCommit, xactTime := false, false, int64(0)
	if r.XLog != nil && r.XLog.Header.Rmid == RmgrXact {
		op := r.XLog.Header.Info & xlogXactOpMask
		if op == xlogXactCommit || op == xlogXactAbort {
			isXactEnd, isCommit = true, op == xlogXactCommit
			if len(r.XLog.MainData) >= 8 {
				xactTime = int64(binary.LittleEndian.Uint64(r.XLog.MainData[:8]))
			}
		}
	}
	ev := StopEval{After: stop.Inclusive}
	switch {
	case stop.Set && readRecPtr >= stop.LSN:
		ev.Kind, ev.LSN = StopAtLSN, readRecPtr
	case stop.XidSet && isXactEnd && r.XLog.Header.XID == stop.Xid:
		ev.Kind = StopAtXid
	case stop.TimeSet && isXactEnd && xactTime >= stop.Time:
		ev.Kind = StopAtTime
		ev.After = stop.Inclusive && xactTime == stop.Time
	case stop.NameSet:
		name, rpTime, ok := RestorePointOf(r)
		if !ok || name != stop.Name {
			return ev, false
		}
		ev.Kind, ev.After, ev.Name, ev.Time = StopAtName, true, name, rpTime
	case stop.Immediate && consistent:
		ev.Kind, ev.After = StopAtImmediate, true
	default:
		return ev, false
	}
	if ev.Kind == StopAtXid || ev.Kind == StopAtTime {
		ev.Xid, ev.IsCommit, ev.Time = r.XLog.Header.XID, isCommit, xactTime
	}
	return ev, true
}
