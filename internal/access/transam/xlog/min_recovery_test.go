package xlog

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/access/transam/control"
	"github.com/goopg/goopg/internal/storage"
)

func minPoint(t *testing.T, dir string) (uint64, uint32) {
	t.Helper()
	cd, err := control.ReadControlFile(dir)
	if err != nil || cd == nil {
		t.Fatal(cd, err)
	}
	return cd.MinRecoveryPoint, cd.MinRecoveryPointTLI
}

// TestMinRecoveryPointGroup: what a group holds and where the point goes.
func TestMinRecoveryPointGroup(t *testing.T) {
	rec := func(start uint64, rmid Rmgr, info uint8, main []byte) Record {
		return Record{StartLSN: start + 1, EndLSN: start + 100, XLog: &XLogDecodedRecord{Header: XLogRecord{Rmid: rmid, Info: info}, MainData: main}}
	}
	heap := func(start uint64) Record { return rec(start, RmgrHeap, 0, nil) }
	standby := func(start uint64) Record { return rec(start, RmgrStandby, 0x10, nil) }
	newTLI := rec(1300, RmgrXLog, xlogXLogEndOfRecovery, append(make([]byte, 8), 2, 0, 0, 0))
	never := func(Record) bool { return false }
	at := func(lsn uint64) func(Record) bool { return func(r Record) bool { return r.StartLSN == lsn+1 } }
	for _, c := range []struct {
		name          string
		min           uint64
		recs          []Record
		before, after func(Record) bool
		n             int
		held          bool
		point         uint64
		tli           uint32
	}{
		{"all", 500, []Record{heap(1000), heap(1100), heap(1200)}, never, never, 3, false, 1300, 1},
		{"the last change", 500, []Record{heap(1000), standby(1100)}, never, never, 2, false, 1100, 1},
		{"no change", 500, []Record{standby(1000), standby(1100)}, never, never, 2, false, 500, 1},
		{"not before the point", 9000, []Record{heap(1000), heap(1100)}, never, never, 2, false, 9000, 1},
		{"in front of", 500, []Record{heap(1000), heap(1100), heap(1200)}, at(1100), never, 1, true, 1100, 1},
		{"behind", 500, []Record{heap(1000), heap(1100), heap(1200)}, never, at(1100), 2, false, 1200, 1},
		{"behind the first", 500, []Record{heap(1000), heap(1100)}, never, at(1000), 1, false, 1100, 1},
		{"new timeline", 500, []Record{heap(1200), newTLI}, never, never, 2, false, 1400, 2},
		{"size", 500, []Record{heap(1000), heap(1000 + replayGroupBytes), heap(1100 + replayGroupBytes)}, never, never, 2, false, 1100 + replayGroupBytes, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			writeTestControl(t, dir, control.DBStateInArchiveRecovery, 400)
			if err := control.UpdateControlFile(dir, func(cd *control.ControlFileData) {
				cd.MinRecoveryPoint, cd.MinRecoveryPointTLI, cd.CheckPointCopyThisTLI = c.min, 1, 1
			}); err != nil {
				t.Fatal(err)
			}
			var flushed uint64
			m, err := newMinRecoveryPoint(dir, func(end uint64) error { flushed = end; return nil })
			if err != nil || m == nil {
				t.Fatal(m, err)
			}
			rest := c.recs[1:]
			recs, held, _, err := m.group(c.recs[0], func() (Record, bool, error) {
				if len(rest) == 0 {
					return Record{}, false, nil
				}
				r := rest[0]
				rest = rest[1:]
				return r, true, nil
			}, c.before, c.after)
			if err != nil || len(recs) != c.n || (held != nil) != c.held {
				t.Fatalf("%d records, held %v, %v", len(recs), held, err)
			}
			if point, tli := minPoint(t, dir); point != c.point || tli != c.tli {
				t.Errorf("point %d on timeline %d, want %d on %d", point, tli, c.point, c.tli)
			}
			if c.point != c.min && flushed != c.point {
				t.Errorf("flushed up to %d, want %d", flushed, c.point)
			}
		})
	}
	// Crash recovery has no point and sets none.
	dir := t.TempDir()
	writeTestControl(t, dir, control.DBStateInCrashRecovery, 400)
	if m, err := newMinRecoveryPoint(dir, nil); m != nil || err != nil {
		t.Errorf("without a point: %v %v", m, err)
	}
}

// TestStreamReplayerMovesMinRecoveryPoint: the point is ahead of every record
// that is applied, and pg_control is not written for each of them.
func TestStreamReplayerMovesMinRecoveryPoint(t *testing.T) {
	dir := t.TempDir()
	writeTestControl(t, dir, control.DBStateInArchiveRecovery, 1)
	if err := control.UpdateControlFile(dir, func(cd *control.ControlFileData) {
		cd.MinRecoveryPoint, cd.MinRecoveryPointTLI = 1, 1
	}); err != nil {
		t.Fatal(err)
	}
	walDir := filepath.Join(dir, "pg_wal")
	if err := os.MkdirAll(walDir, 0o700); err != nil {
		t.Fatal(err)
	}
	w, err := NewWriter(Config{WALDir: walDir, SegmentSize: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Close() }()
	const n = 500
	var last uint64
	for i := range n {
		rec, err := EncodeXactCommitPGWithRelsAt(TimestampTzNow(), storage.TransactionID(800+i), nil, nil, false)
		if err != nil {
			t.Fatal(err)
		}
		if _, last, err = w.Append(rec); err != nil {
			t.Fatal(err)
		}
	}
	it, err := NewRecordIterator(w, walDir, 1<<20, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = it.Close() }()
	sr := NewStreamReplayer(storage.NewManager(storage.ManagerConfig{DataDir: dir}), 0)
	sr.SetMinRecoveryPointDir(dir)
	points := map[uint64]bool{}
	seen := 0
	sr.SetXactReplayHook(func(xid storage.TransactionID, _ bool) {
		point, _ := minPoint(t, dir)
		points[point] = true
		if flushed := w.FlushedLSN(); flushed < point {
			t.Errorf("the point %d is ahead of the flushed WAL %d", point, flushed)
		}
		seen++
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- sr.Run(ctx, it) }()
	for end := time.Now().Add(20 * time.Second); sr.ApplyLSN() < last && time.Now().Before(end); {
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if point, _ := minPoint(t, dir); point != last || seen != n {
		t.Errorf("point %d after %d commits, want %d after %d", point, seen, last, n)
	}
	if len(points) != 1 {
		t.Errorf("pg_control was written %d times for %d records", len(points), n)
	}
}

// TestUpdateControlFileConcurrent: replay and the checkpointer change different
// fields at the same time, and neither change is lost.
func TestUpdateControlFileConcurrent(t *testing.T) {
	dir := t.TempDir()
	writeTestControl(t, dir, control.DBStateInArchiveRecovery, 0)
	const n = 200
	var wg sync.WaitGroup
	for _, fn := range []func(*control.ControlFileData){
		func(cd *control.ControlFileData) { cd.MinRecoveryPoint++ },
		func(cd *control.ControlFileData) { cd.CheckPointCopyRedo++ },
	} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range n {
				if err := control.UpdateControlFile(dir, fn); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	wg.Wait()
	cd, err := control.ReadControlFile(dir)
	if err != nil {
		t.Fatal(err)
	}
	if cd.MinRecoveryPoint != n || cd.CheckPointCopyRedo != n {
		t.Errorf("%d and %d of %d changes", cd.MinRecoveryPoint, cd.CheckPointCopyRedo, n)
	}
}

// TestRecoveryTimelinesMinRecoveryPoint: the pages of a server that replayed
// beyond the fork do not belong to the new timeline.
func TestRecoveryTimelinesMinRecoveryPoint(t *testing.T) {
	const fork = 5000
	dir := t.TempDir()
	if err := WriteHistory(dir, 2, []TimelineHistoryEntry{{TLI: 1, SwitchLSN: fork, Reason: "test"}}); err != nil {
		t.Fatal(err)
	}
	a := &archiveSource{ctx: context.Background(), walDir: dir, restoreCommand: func() string { return "" }}
	latest, current := TargetTimeline{Goal: TargetTimelineLatest}, TargetTimeline{Goal: TargetTimelineCurrent}
	for _, c := range []struct {
		name           string
		target         TargetTimeline
		start          uint32
		loc, min       uint64
		minTLI, wanted uint32 // 0: refused
	}{
		{"up to the fork", latest, 1, 1000, fork, 1, 2},
		{"beyond the fork", latest, 1, 1000, fork + 1, 1, 0},
		{"beyond the fork, no timeline given", latest, 1, 1000, fork + 1, 0, 0},
		{"on the new timeline", latest, 1, 1000, fork + 100, 2, 2},
		{"in front of the fork, wrong timeline", latest, 1, 1000, fork, 2, 0},
		{"no point", latest, 1, 1000, 0, 0, 2},
		{"stays on the old one", current, 1, 1000, fork + 1, 1, 1},
		{"pg_control's timeline is that of the point", current, 1, 1000, fork + 100, 2, 2},
		{"checkpoint on the new one", latest, 2, 6000, 7000, 2, 2},
	} {
		tl, err := a.timelines(c.target, c.start, c.loc, c.min, c.minTLI)
		if c.wanted == 0 {
			if err == nil || !strings.Contains(err.Error(), "does not contain minimum recovery point") {
				t.Errorf("%s: %v", c.name, err)
			}
		} else if err != nil || tl.Target != c.wanted {
			t.Errorf("%s: %+v %v", c.name, tl, err)
		}
	}
}

// TestStreamGroupsStopAndRewind: a stop does not wait for the rest of a group,
// and WAL that RewindTo has taken back from the writer is durable.
func TestStreamGroupsStopAndRewind(t *testing.T) {
	const seg = 1 << 20
	dir := t.TempDir()
	writeTestControl(t, dir, control.DBStateInArchiveRecovery, 1)
	if err := control.UpdateControlFile(dir, func(cd *control.ControlFileData) { cd.MinRecoveryPoint, cd.MinRecoveryPointTLI = 1, 1 }); err != nil {
		t.Fatal(err)
	}
	walDir := filepath.Join(dir, "pg_wal")
	if err := os.MkdirAll(walDir, 0o700); err != nil {
		t.Fatal(err)
	}
	w, err := NewWriter(Config{WALDir: walDir, SegmentSize: seg})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Close() }()
	var last uint64
	for i := range 3 {
		rec, err := EncodeXactCommitPGWithRelsAt(TimestampTzNow(), storage.TransactionID(800+i), nil, nil, false)
		if err != nil {
			t.Fatal(err)
		}
		if _, last, err = w.Append(rec); err != nil {
			t.Fatal(err)
		}
	}
	it, err := NewRecordIterator(w, walDir, seg, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = it.Close() }()
	sr := NewStreamReplayer(storage.NewManager(storage.ManagerConfig{DataDir: dir}), 0)
	sr.SetMinRecoveryPointDir(dir)
	g, err := sr.groups(it)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	first, _, err := g.next(ctx)
	if err != nil || len(g.queue) != 2 {
		t.Fatalf("%d records wait, %v", len(g.queue), err)
	}
	cancel()
	if _, _, err := g.next(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("after the stop: %v", err)
	}
	if err := w.RewindTo(0); err != nil {
		t.Fatal(err)
	}
	if w.WrittenLSN() >= first.EndLSN {
		t.Fatalf("not rewound: %d", w.WrittenLSN())
	}
	if err := g.min.flush(last); err != nil {
		t.Errorf("flush after a rewind: %v", err)
	}
}
