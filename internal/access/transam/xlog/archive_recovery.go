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
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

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
	// LocalEnd is where the first pass over pg_wal ended, 0 if there was none,
	// and LocalEndTLI the timeline there. Timelines is what that pass followed.
	// Reached is set if it ended at the recovery target, LocalLastRec is then
	// the start of its last record, and Consistent says that it has reported
	// the consistent state.
	LocalEnd, LocalLastRec uint64
	LocalEndTLI            uint32
	Timelines              *RecoveryTimelines
	Reached                *StopEval
	Consistent             bool
	// Xid gets the transaction of each record that has one, before the record is
	// applied (AdvanceNextFullTransactionIdPastXid).
	Xid  func(xid storage.TransactionID)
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
	// The position of the end of a backup made on a standby is in the minimum
	// recovery point of its pg_control.
	cons, haveControl := Consistency{Reached: true}, false
	var minPoint uint64
	var minTLI uint32
	if cd, err := control.ReadControlFile(dataDir); err == nil && cd != nil {
		cons, haveControl = ConsistencyOf(cd), true
		minPoint, minTLI = cd.MinRecoveryPoint, cd.MinRecoveryPointTLI
	}
	if haveLabel {
		cons = Consistency{MinRecoveryPoint: max(cons.MinRecoveryPoint, label.StartLSN), BackupStart: label.StartLSN, BackupEndRequired: label.EndRequired}
		if label.FromStandby {
			cons.BackupEnd = cons.MinRecoveryPoint
		}
		redoLSN, checkPointLoc = label.StartLSN, label.CheckpointLSN
		if label.TLI != 0 {
			startTLI = label.TLI
		}
		slog.Info(label.StartingBackupRecoveryMessage())
	}
	src := &archiveSource{ctx: ctx, walDir: walDir, restoreCommand: restoreCommand, lastRestartPoint: lastRestartPointFname}
	defer src.removeRecoveryFiles()
	var local ArchiveReplayHooks // what the first pass did
	for _, h := range hooks {
		if h.LocalEnd != 0 && !haveLabel {
			local = h
		}
	}
	tl := local.Timelines
	if tl == nil {
		if tl, err = src.timelines(target, startTLI, checkPointLoc, minPoint, minTLI); err != nil {
			return res, fmt.Errorf("wal: archive recovery: %w", err)
		}
	}
	res.TargetTLI, res.NewestTLI, res.TargetHistory, res.Timelines = tl.Target, tl.Newest, tl.History, tl.Spans
	// restoreTimeLineHistoryFiles(checkpoint TLI, recoveryTargetTLI)
	// (StartupXLOG): the history files of the timelines between the start
	// and the target — not the target's own — are copied into pg_wal for a
	// cascading standby or a later archive.
	for tli := startTLI; tli < tl.Target; tli++ {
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
	start = max(start, local.LocalEnd)
	res.StartOfLog = start - start%uint64(segmentSize)
	if local.Reached != nil {
		local.Reached.fill(&res)
		res.ReachedTarget, res.StopAfter = true, local.Reached.After
		res.EndOfLog, res.LastStart, res.StopPoint = local.LocalEnd, local.LocalLastRec+1, local.LocalEnd
		res.EndTLI = local.LocalEndTLI
		return res, nil
	}

	// The segments are one stream: a record can go on in the next one.
	files := &timelineFiles{walDir: walDir, segSize: segmentSize, spans: tl.Spans, cur: max(startTLI, local.LocalEndTLI), have: func(name string) (bool, error) {
		return src.have(name, RecoveryXLogName, segmentSize)
	}}
	if haveLabel && haveControl {
		// The label's checkpoint and redo point go to pg_control before anything
		// is replayed, or a later start would begin behind WAL that is needed.
		if _, err := files.find(checkPointLoc / uint64(segmentSize)); err != nil {
			return res, fmt.Errorf("wal: archive recovery: %w", err)
		}
		if _, err := label.adopt(dataDir, false, files.find); err != nil {
			return res, fmt.Errorf("wal: archive recovery: %w", err)
		}
	}
	open := func(lsn uint64) (*walReader, *walFiles, error) {
		src := newWALFiles(walDir, segmentSize)
		src.find = files.find
		r := pageReader(src, segmentSize, lsn, walReaderWindow)
		r.noLookBehind = true
		return r, src, r.skipContRecord()
	}
	r, wal, err := open(start)
	defer wal.close()
	if err != nil {
		return res, fmt.Errorf("wal: archive recovery: %w", err)
	}

	if local.LocalLastRec != 0 && start == local.LocalEnd {
		// The next record must name the last one of the first pass.
		r.last = Record{StartLSN: local.LocalLastRec + 1, EndLSN: local.LocalEnd}
	}

	next := func() (Record, bool, error) {
		for {
			rec, ok, err := r.next()
			if !ok || err != nil || rec.EndLSN > start {
				return rec, ok && err == nil, err
			}
		}
	}
	rr := redoRun{mgr: mgr, interrupted: func() bool { return ctx.Err() != nil }, record: func(rec Record) error {
		for _, h := range hooks {
			h.replayed(rec)
		}
		return nil
	}, cons: &cons, stop: stop, checkpoint: checkPointLoc, segSize: segmentSize, logConsistent: !local.Consistent}
	if haveControl {
		if rr.min, err = newMinRecoveryPoint(dataDir, nil); err != nil {
			return res, fmt.Errorf("wal: archive recovery: %w", err)
		}
	}
	if local.LocalEnd != 0 || start < checkPointLoc {
		rr.replayed(nil, start)
	}
	if local.LocalEnd != 0 {
		rr.checkpoint = 0 // it has been replayed
	}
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
	end := start
	res.EndTLI = local.LocalEndTLI
	if rr.lastEnd != 0 {
		// Behind a segment switch the new timeline begins in the next segment.
		res.EndOfLog, res.LastStart = rr.lastEnd, rr.lastStart
		res.EndTLI = files.endTLI(rr.lastStart, rr.lastEnd)
		end = rr.lastEnd
	}
	if haveControl && !cons.BackupEndRequired && cons.BackupEnd == 0 {
		if err := CheckBackup(dataDir, end, true, false); err != nil {
			return res, fmt.Errorf("wal: archive recovery: %w", err)
		}
	}
	if rr.reached != nil {
		rr.reached.fill(&res)
		res.ReachedTarget, res.StopAfter, res.StopPoint = true, rr.reached.After, end
		if !cons.Reached {
			return res, ErrStopBeforeConsistent()
		}
		return res, nil
	}
	if stop.Requested() {
		return res, &RestoreFatalError{Msg: "recovery ended before configured recovery target was reached"}
	}
	// The checks of StartupXLOG behind the redo.
	if cons.BackupEndRequired || cons.BackupEnd != 0 {
		return res, errBackupEndMissing()
	}
	if end < cons.MinRecoveryPoint {
		return res, &RecoveryFatalError{Msg: "WAL ends before consistent recovery point"}
	}
	return res, nil
}

// replayed calls the hooks for a record.
func (h ArchiveReplayHooks) replayed(r Record) {
	if h.Xid != nil && r.XLog != nil && r.XLog.Header.XID != 0 {
		h.Xid(storage.TransactionID(r.XLog.Header.XID))
	}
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
