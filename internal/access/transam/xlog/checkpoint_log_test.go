package xlog

import (
	"bytes"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestCheckpointLogFlags: LogCheckpointStart's flag words, in its order, for
// the requests goopg makes (utility.c CHECKPOINT, ShutdownXLOG,
// end-of-recovery, the timeout and the max_wal_size trigger). M0149-0078i.
func TestCheckpointLogFlags(t *testing.T) {
	for _, tc := range []struct {
		o    checkpointOpts
		want string
	}{
		{checkpointOpts{immediate: true, force: true, wait: true}, " immediate force wait"},
		{checkpointOpts{shutdown: true, immediate: true}, " shutdown immediate"},
		{checkpointOpts{endOfRecovery: true, immediate: true, wait: true}, " end-of-recovery immediate wait"},
		{checkpointOpts{spread: true, timed: true}, " time"},
		{checkpointOpts{causeXLog: true}, " wal"},
		{checkpointOpts{spread: true, force: true}, " force"},
	} {
		if got := tc.o.logFlags(); got != tc.want {
			t.Errorf("logFlags(%+v) = %q, want %q", tc.o, got, tc.want)
		}
	}
}

// TestFormatCheckpointComplete: LogCheckpointEnd's text — %.1f%% of
// NBuffers, %ld.%03d s timings, kB truncated, LSN_FORMAT_ARGS. M0149-0078i.
func TestFormatCheckpointComplete(t *testing.T) {
	st := checkpointLogStats{
		bufsWritten: 375, nBuffers: 16384, segsRemoved: 3, segsRecycled: 1,
		write: 10 * time.Millisecond, sync: 1005 * time.Millisecond, total: 2*time.Second + 82*time.Millisecond,
		distance: 2708*1024 + 1023, estimate: 2708 * 1024,
		lsn: 0x1_00B9_0BE8, redo: 0xB01F28,
	}
	want := "checkpoint complete: wrote 375 buffers (2.3%), wrote 0 SLRU buffers; 0 WAL file(s) added, " +
		"3 removed, 1 recycled; write=0.010 s, sync=1.005 s, total=2.082 s; sync files=0, " +
		"longest=0.000 s, average=0.000 s; distance=2708 kB, estimate=2708 kB; lsn=1/B90BE8, redo lsn=0/B01F28"
	if got := formatCheckpointComplete(false, st); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	if got := formatCheckpointComplete(true, checkpointLogStats{}); !strings.HasPrefix(got, "restartpoint complete: wrote 0 buffers (0.0%),") {
		t.Errorf("restartpoint, no buffers: %s", got)
	}
}

// countingFakeFlusher is a buffer pool that writes 7 buffers per flush.
type countingFakeFlusher struct{ written int64 }

func (f *countingFakeFlusher) FlushAll() error               { f.written += 7; return nil }
func (f *countingFakeFlusher) CheckpointWrittenCount() int64 { return f.written }
func (f *countingFakeFlusher) Capacity() int                 { return 128 }

type countingFakeRetainer struct{}

func (countingFakeRetainer) Retain(uint64) error          { return nil }
func (countingFakeRetainer) RetainAt(_, _ uint64) error   { return nil }
func (countingFakeRetainer) LastRetainCounts() (int, int) { return 2, 3 }

// TestCheckpointLogLines: a checkpoint logs PG's starting and complete lines
// with its own buffers, segments and record positions; log_checkpoints = off
// silences both. M0149-0078i.
func TestCheckpointLogLines(t *testing.T) {
	w, err := NewWriter(Config{WALDir: filepath.Join(t.TempDir(), "pg_wal"), SegmentSize: 4096})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	var buf bytes.Buffer
	f := &countingFakeFlusher{written: 100}
	cp := NewCheckpointer(f, w, CheckpointerConfig{Logger: slog.New(slog.NewTextHandler(&buf, nil))})
	cp.SetRetainer(countingFakeRetainer{})
	if err := cp.CheckpointNow(); err != nil {
		t.Fatal(err)
	}
	lsn := cp.lastCheckpointStartLSN.Load() - 1
	redo := cp.lastCheckpointRedoLSN.Load() - 1
	for _, want := range []string{
		`level=INFO msg="checkpoint starting: immediate force wait"`,
		`msg="checkpoint complete: wrote 7 buffers (5.5%), wrote 0 SLRU buffers; 0 WAL file(s) added, 2 removed, 3 recycled; write=`,
		fmt.Sprintf("; lsn=%X/%X, redo lsn=%X/%X\"", uint32(lsn>>32), uint32(lsn), uint32(redo>>32), uint32(redo)),
	} {
		if !strings.Contains(buf.String(), want) {
			t.Fatalf("log lacks %s:\n%s", want, buf.String())
		}
	}
	buf.Reset()
	cp.SetLogCheckpoints(false)
	if err := cp.CheckpointNow(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "checkpoint starting") || strings.Contains(buf.String(), "checkpoint complete") {
		t.Fatalf("log_checkpoints = off still logged:\n%s", buf.String())
	}
}
