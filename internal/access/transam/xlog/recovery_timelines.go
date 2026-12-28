package xlog

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/goopg/goopg/internal/access/transam/control"
)

// RecoveryTimelines is what recovery knows about timelines before it reads WAL.
type RecoveryTimelines struct {
	Start uint32 // of the checkpoint
	// Target is recoveryTargetTLI and Newest the last one that exists: a
	// promotion takes the next, so it cannot collide with an archived one.
	Target, Newest uint32
	// History is the target's history file, kept verbatim for the promotion,
	// which copies it (writeTimeLineHistory). Spans is expectedTLEs, oldest first.
	History []TimelineHistoryEntry
	Spans   []TimelineSpan
}

// archiveSource gets files from the archive or, failing that, from pg_wal.
type archiveSource struct {
	ctx              context.Context
	walDir           string
	restoreCommand   func() string
	lastRestartPoint string // %r
}

// have reports whether name was restored from the archive or is in pg_wal:
// XLogFileReadAnyTLI tries XLOG_FROM_ARCHIVE before XLOG_FROM_PG_WAL because the
// local copy may be an old or partly filled one from the base backup; a restored
// copy replaces it. A shutdown request or a FATAL restore failure is the error.
func (a *archiveSource) have(name, recoverName string, expectedSize int64) (bool, error) {
	if a.ctx.Err() != nil {
		return false, ErrRecoveryShutdown
	}
	if cmd := a.restoreCommand(); cmd != "" {
		err := RestoreArchivedFileContext(a.ctx, cmd, a.walDir, name, recoverName, expectedSize, a.lastRestartPoint)
		if err == nil {
			return true, nil
		}
		var fatal *RestoreFatalError
		if errors.Is(err, ErrRecoveryShutdown) || errors.As(err, &fatal) {
			return false, err
		}
	}
	_, err := os.Stat(filepath.Join(a.walDir, name))
	return err == nil, nil
}

// historyPath finds tli's history file as readTimeLineHistory and
// existsTimeLineHistory do in archive recovery: restored from the archive into
// RECOVERYHISTORY (not kept in pg_wal), else the copy in pg_wal.
func (a *archiveSource) historyPath(tli uint32) (string, bool, error) {
	if a.ctx.Err() != nil {
		return "", false, ErrRecoveryShutdown
	}
	name := TimelineHistoryFileName(tli)
	if cmd := a.restoreCommand(); cmd != "" {
		err := RestoreArchivedFileTemp(a.ctx, cmd, a.walDir, name, RecoveryHistoryName, a.lastRestartPoint)
		if err == nil {
			return filepath.Join(a.walDir, RecoveryHistoryName), true, nil
		}
		var fatal *RestoreFatalError
		if errors.Is(err, ErrRecoveryShutdown) || errors.As(err, &fatal) {
			return "", false, err
		}
	}
	local := filepath.Join(a.walDir, name)
	if _, err := os.Stat(local); err == nil {
		return local, true, nil
	}
	return "", false, nil
}

// findNewest is findNewestTimeLine.
func (a *archiveSource) findNewest(start uint32) (uint32, error) {
	newest := start
	for probe := start + 1; ; probe++ {
		_, ok, err := a.historyPath(probe)
		if err != nil || !ok {
			return newest, err
		}
		newest = probe
	}
}

// removeRecoveryFiles is FinishWalRecovery: a partial RECOVERYXLOG and a leftover
// RECOVERYHISTORY go.
func (a *archiveSource) removeRecoveryFiles() {
	_ = os.Remove(filepath.Join(a.walDir, RecoveryXLogName))
	_ = os.Remove(filepath.Join(a.walDir, RecoveryHistoryName))
}

// timelines does the recovery_target_timeline step of
// validateRecoveryParameters and the check of InitWalRecovery that the
// checkpoint at checkPointLoc and the minimum recovery point (0: none) are on
// the target's history.
func (a *archiveSource) timelines(target TargetTimeline, startTLI uint32, checkPointLoc, minPoint uint64, minTLI uint32) (*RecoveryTimelines, error) {
	if minTLI == 0 {
		minTLI = startTLI
	}
	t := &RecoveryTimelines{Start: startTLI, Target: max(startTLI, minTLI)}
	var err error
	switch target.Goal {
	case TargetTimelineNumeric:
		// Timeline 1 does not have a history file, all else should.
		if target.TLI != 1 {
			_, ok, err := a.historyPath(target.TLI)
			if err != nil {
				return nil, err
			}
			if !ok {
				return nil, &RestoreFatalError{Msg: fmt.Sprintf("recovery target timeline %d does not exist", target.TLI)}
			}
		}
		t.Target = target.TLI
	case TargetTimelineLatest:
		if t.Target, err = a.findNewest(t.Target); err != nil {
			return nil, err
		}
	}
	t.Newest = t.Target
	if target.Goal != TargetTimelineLatest {
		if t.Newest, err = a.findNewest(t.Target); err != nil {
			return nil, err
		}
	}
	if t.Target != 1 {
		path, ok, err := a.historyPath(t.Target)
		if err != nil {
			return nil, err
		}
		if ok {
			if t.History, err = ReadHistoryFile(path); err != nil {
				return nil, err
			}
		}
	}
	var begin, forkedAt uint64
	onHistory := t.Target == startTLI
	for _, e := range t.History {
		t.Spans = append(t.Spans, TimelineSpan{TLI: e.TLI, Begin: begin})
		begin = e.SwitchLSN
		if e.TLI == startTLI {
			onHistory, forkedAt = true, e.SwitchLSN
		}
	}
	t.Spans = append(t.Spans, TimelineSpan{TLI: t.Target, Begin: begin})
	// tliSwitchPoint fails first when the start timeline is not in that history
	// at all; otherwise the checkpoint must precede the fork
	// (tliOfPointInHistory(CheckPointLoc, expectedTLEs) == CheckPointTLI).
	if !onHistory {
		return nil, &RestoreFatalError{Msg: fmt.Sprintf("requested timeline %d is not in this server's history", startTLI)}
	}
	if t.Target != startTLI && checkPointLoc >= forkedAt {
		return nil, &RestoreFatalError{
			Msg: fmt.Sprintf("requested timeline %d is not a child of this server's history", t.Target),
			Detail: fmt.Sprintf("Latest checkpoint in file \"pg_control\" is at %X/%X on timeline %d, but in the history of the requested timeline, the server forked off from that timeline at %X/%X.",
				uint32(checkPointLoc>>32), uint32(checkPointLoc), startTLI, uint32(forkedAt>>32), uint32(forkedAt)),
		}
	}
	if minPoint != 0 && t.tliOf(minPoint-1) != minTLI {
		return nil, &RestoreFatalError{Msg: fmt.Sprintf("requested timeline %d does not contain minimum recovery point %X/%X on timeline %d",
			t.Target, uint32(minPoint>>32), uint32(minPoint), minTLI)}
	}
	return t, nil
}

// tliOf is tliOfPointInHistory.
func (t *RecoveryTimelines) tliOf(lsn uint64) (tli uint32) {
	for _, sp := range t.Spans {
		if sp.Begin <= lsn {
			tli = sp.TLI
		}
	}
	return tli
}

// timelineFiles names the segment files of a target timeline's history. The
// timeline of a segment is chosen when it is reached.
type timelineFiles struct {
	walDir  string
	segSize int64
	spans   []TimelineSpan
	have    func(name string) (bool, error)
	cur     uint32 // of the last segment chosen
	chosen  map[uint64]uint32
}

// find is XLogFileReadAnyTLI.
func (f *timelineFiles) find(seg uint64) (string, error) {
	if tli, ok := f.chosen[seg]; ok {
		return filepath.Join(f.walDir, FormatSegmentNameTLI(seg, tli)), nil
	}
	for i := len(f.spans) - 1; i >= 0; i-- {
		sp := f.spans[i]
		if sp.TLI < f.cur {
			break // don't bother looking at too-old timelines
		}
		if sp.Begin != 0 && seg < sp.Begin/uint64(f.segSize) {
			continue // the segment predates this timeline
		}
		name := FormatSegmentNameTLI(seg, sp.TLI)
		ok, err := f.have(name)
		if err != nil {
			return "", err
		}
		if ok {
			if f.chosen == nil {
				f.chosen = map[uint64]uint32{}
			}
			f.chosen[seg], f.cur = sp.TLI, sp.TLI
			return filepath.Join(f.walDir, name), nil
		}
	}
	return "", nil
}

// endTLI is EndOfLogTLI for a last record from start (1-based) to end: the
// timeline of the file that holds the end, or else the beginning.
func (f *timelineFiles) endTLI(start, end uint64) uint32 {
	if tli, ok := f.chosen[(end-1)/uint64(f.segSize)]; ok {
		return tli
	}
	return f.chosen[(start-1)/uint64(f.segSize)]
}

// ResolveRecoveryTimelines finds the timelines for a recovery that begins at
// pg_control's checkpoint, before anything is replayed.
func ResolveRecoveryTimelines(ctx context.Context, dataDir string, restoreCommand func() string, target TargetTimeline, cd *control.ControlFileData) (*RecoveryTimelines, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if restoreCommand == nil {
		restoreCommand = func() string { return "" }
	}
	walDir := filepath.Join(dataDir, "pg_wal")
	_, segSize, err := walDirSegment(walDir, 0)
	if err != nil {
		return nil, err
	}
	if segSize <= 0 {
		segSize = WALSegmentSize()
	}
	a := &archiveSource{ctx: ctx, walDir: walDir, restoreCommand: restoreCommand, lastRestartPoint: XLogFileName(cd.CheckPointCopyThisTLI, cd.CheckPointCopyRedo/uint64(segSize), segSize)}
	defer a.removeRecoveryFiles()
	return a.timelines(target, cd.CheckPointCopyThisTLI, cd.CheckPoint, cd.MinRecoveryPoint, cd.MinRecoveryPointTLI)
}
