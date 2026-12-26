package xlog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
)

// logCapture buffers slog records as JSON so tests can introspect
// emitted events. Use logger() to feed a SlotAwareRetainer; use
// entries() to iterate the resulting structured records.
type logCapture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func newLogCapture() *logCapture { return &logCapture{} }

func (c *logCapture) logger() *slog.Logger {
	return slog.New(slog.NewJSONHandler(&syncBuffer{c: c}, nil))
}

func (c *logCapture) entries() []map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := []map[string]any{}
	dec := json.NewDecoder(bytes.NewReader(c.buf.Bytes()))
	for dec.More() {
		var m map[string]any
		if err := dec.Decode(&m); err != nil {
			break
		}
		out = append(out, m)
	}
	return out
}

type syncBuffer struct{ c *logCapture }

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	return s.c.buf.Write(p)
}

var _ context.Context // keep import live for future test additions

// retentionTestSegSize is the segment size the retention tests use.
// A9: the retired legacy frame let a 24-byte payload exactly fill a
// 32-byte segment (8-byte header). The PG frame's smallest record is
// larger than that whole segment (24-byte XLogRecord header + chunk
// header + 8-byte alignment, plus page headers), so these tests use
// 512-byte segments and fill them by observed end-LSN instead
// (appendThroughSegment). A 24-byte payload emits 56 bytes — small
// enough that every segment number the tests reason about is hit
// exactly, with no overshoot past the target segment.
const retentionTestSegSize = int64(512)

// appendThroughSegment appends 24-byte records until the writer's end
// LSN lands inside segment segNo (0-based), guaranteeing segment files
// 0..segNo all exist and none beyond.
func appendThroughSegment(t *testing.T, w *Writer, segSize int64, segNo uint64) {
	t.Helper()
	for i := 0; ; i++ {
		payload := make([]byte, 24)
		payload[0] = byte('a' + i%26)
		_, end, err := w.Append(payload)
		if err != nil {
			t.Fatal(err)
		}
		if end > uint64(segSize)*segNo {
			return
		}
	}
}

// TestRemoveOldSegmentsKeepsContainingSegment confirms the writer
// preserves the segment that contains the keep-LSN itself: a
// caller passing the LSN of the latest checkpoint marker must not
// have that marker's WAL deleted out from under recovery.
func TestRemoveOldSegmentsKeepsContainingSegment(t *testing.T) {
	walDir := filepath.Join(t.TempDir(), "pg_wal")
	const segSize = retentionTestSegSize
	w, err := NewWriter(Config{WALDir: walDir, SegmentSize: segSize})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	// Write enough records to span four segments.
	appendThroughSegment(t, w, segSize, 3)

	// Pre-condition: four segments exist.
	if names := segmentNames(t, walDir); len(names) != 4 {
		t.Fatalf("pre-recycle segment count = %d (%v), want 4", len(names), names)
	}

	// Keep the LSN at the very first byte of the third segment
	// (segNo=2, byte offset 0 inside the segment, 1-based LSN =
	// 2*segSize + 1). Segments 0 and 1 are obsolete; 2 and 3 stay.
	keepLSN := uint64(2*segSize + 1)
	removed, _, err := w.RemoveOldSegments(keepLSN)
	if err != nil {
		t.Fatal(err)
	}
	if removed != 2 {
		t.Fatalf("removed = %d, want 2", removed)
	}
	got := segmentNames(t, walDir)
	want := []string{
		formatSegmentName(2),
		formatSegmentName(3),
	}
	if !equalStringSlices(got, want) {
		t.Fatalf("post-recycle segments = %v, want %v", got, want)
	}
}

// TestRemoveOldSegmentsZeroLSNIsNoop pins the entry-point guard so a
// caller that hasn't observed any LSN yet (fresh process, no slots,
// no checkpoint) doesn't accidentally drop everything in pg_wal.
func TestRemoveOldSegmentsZeroLSNIsNoop(t *testing.T) {
	walDir := filepath.Join(t.TempDir(), "pg_wal")
	w, err := NewWriter(Config{WALDir: walDir, SegmentSize: retentionTestSegSize})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if _, _, err := w.Append(make([]byte, 24)); err != nil {
		t.Fatal(err)
	}
	removed, _, err := w.RemoveOldSegments(0)
	if err != nil {
		t.Fatal(err)
	}
	if removed != 0 {
		t.Fatalf("removed = %d, want 0", removed)
	}
	if names := segmentNames(t, walDir); len(names) != 1 {
		t.Fatalf("post-noop segment count = %d, want 1", len(names))
	}
}

// TestRemoveOldSegmentsClosesCachedHandle ensures the writer drops
// its open file descriptor for a removed segment. Without the
// delete(s.files, segNo) cleanup, a subsequent op that reused that
// segment number would write to the unlinked inode.
func TestRemoveOldSegmentsClosesCachedHandle(t *testing.T) {
	walDir := filepath.Join(t.TempDir(), "pg_wal")
	w, err := NewWriter(Config{WALDir: walDir, SegmentSize: 32})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	for i := 0; i < 3; i++ {
		if _, _, err := w.Append(make([]byte, 24)); err != nil {
			t.Fatal(err)
		}
	}
	// Drop segments 0 and 1 (keep segment 2).
	if _, _, err := w.RemoveOldSegments(uint64(2*32 + 1)); err != nil {
		t.Fatal(err)
	}
	// Append more — the writer should open segment 3 fresh.
	for i := 0; i < 2; i++ {
		if _, _, err := w.Append(make([]byte, 24)); err != nil {
			t.Fatal(err)
		}
	}
	// Segments 0 and 1 must remain unlinked.
	for _, name := range []string{formatSegmentName(0), formatSegmentName(1)} {
		if _, err := os.Stat(filepath.Join(walDir, name)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("segment %s reappeared (err=%v)", name, err)
		}
	}
}

// TestRemoveOldSegmentsRecyclesUpToMinWALSize confirms MinWALSize
// caps how many of the newest obsolete segments get recycled
// (renamed into a future slot) instead of unlinked, and that the
// file keeps its content: filling it took seconds on a busy disk while
// all writers waited (P17-66).
func TestRemoveOldSegmentsRecyclesUpToMinWALSize(t *testing.T) {
	walDir := filepath.Join(t.TempDir(), "pg_wal")
	const segSize = retentionTestSegSize
	w, err := NewWriter(Config{WALDir: walDir, SegmentSize: segSize, MinWALSize: 2 * segSize})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	// Fill segments 0..4 (5 segments).
	appendThroughSegment(t, w, segSize, 4)
	if names := segmentNames(t, walDir); len(names) != 5 {
		t.Fatalf("pre-recycle segment count = %d (%v), want 5", len(names), names)
	}

	if err := w.FlushUpTo(w.WrittenLSN()); err != nil {
		t.Fatal(err)
	}
	old := map[string]bool{}
	for _, segNo := range []uint64{1, 2} {
		data, err := os.ReadFile(filepath.Join(walDir, formatSegmentName(segNo)))
		if err != nil {
			t.Fatal(err)
		}
		old[string(data)] = true
	}

	// Keep segment 3 onward (segments 0,1,2 obsolete). MinWALSize=2
	// segments caps recycling at the 2 newest obsolete segments (2
	// and 1); the oldest (0) is unlinked.
	keepLSN := uint64(3*segSize + 1)
	removed, recycled, err := w.RemoveOldSegments(keepLSN)
	if err != nil {
		t.Fatal(err)
	}
	if removed != 1 {
		t.Fatalf("removed = %d, want 1", removed)
	}
	if recycled != 2 {
		t.Fatalf("recycled = %d, want 2", recycled)
	}

	// Segment 0 must be gone; segments 3,4 (kept) plus two freshly
	// recycled slots (5,6 -- the first free slots at/after keepSeg=3)
	// must be present.
	got := segmentNames(t, walDir)
	want := []string{
		formatSegmentName(3),
		formatSegmentName(4),
		formatSegmentName(5),
		formatSegmentName(6),
	}
	if !equalStringSlices(got, want) {
		t.Fatalf("post-recycle segments = %v, want %v", got, want)
	}

	// The recycled slots hold the donor segments' bytes.
	for _, segNo := range []uint64{5, 6} {
		data, err := os.ReadFile(filepath.Join(walDir, formatSegmentName(segNo)))
		if err != nil {
			t.Fatal(err)
		}
		if int64(len(data)) != segSize {
			t.Fatalf("recycled segment %d size = %d, want %d", segNo, len(data), segSize)
		}
		if !old[string(data)] {
			t.Fatalf("recycled segment %d does not have the content of segment 1 or 2", segNo)
		}
	}
}

// TestRemoveOldSegmentsRecycleCapExceedsObsoleteCount confirms that
// when MinWALSize requests more spares than there are obsolete
// segments, every obsolete segment is recycled and none are
// unlinked (no divide-by-zero or out-of-range panics on the small
// side either).
func TestRemoveOldSegmentsRecycleCapExceedsObsoleteCount(t *testing.T) {
	walDir := filepath.Join(t.TempDir(), "pg_wal")
	const segSize = retentionTestSegSize
	w, err := NewWriter(Config{WALDir: walDir, SegmentSize: segSize, MinWALSize: 10 * segSize})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	appendThroughSegment(t, w, segSize, 2)
	keepLSN := uint64(2*segSize + 1)
	removed, recycled, err := w.RemoveOldSegments(keepLSN)
	if err != nil {
		t.Fatal(err)
	}
	if removed != 0 {
		t.Fatalf("removed = %d, want 0", removed)
	}
	if recycled != 2 {
		t.Fatalf("recycled = %d, want 2", recycled)
	}
	got := segmentNames(t, walDir)
	want := []string{formatSegmentName(2), formatSegmentName(3), formatSegmentName(4)}
	if !equalStringSlices(got, want) {
		t.Fatalf("post-recycle segments = %v, want %v", got, want)
	}
}

// TestComputeSpareSegmentsMatchesMinWALSizeFloorWhenNoEstimate confirms
// computeSpareSegments(minWALSize, maxWALSize, segSize, 0, 0) reduces to
// exactly the pre-M0122-0009-follow-up `ceil(minWALSize/segSize)` floor —
// the invariant RemoveOldSegments (and every test above) depends on.
func TestComputeSpareSegmentsMatchesMinWALSizeFloorWhenNoEstimate(t *testing.T) {
	cases := []struct {
		minWALSize, maxWALSize, segSize int64
		want                            int
	}{
		{0, 0, 32, 0},
		{2 * 32, 0, 32, 2},
		{33, 0, 32, 2},  // ceil(33/32) = 2
		{64, 0, 32, 2},
		{2 * 32, 10 * 32, 32, 2}, // maxWALSize well above the floor: no clamp
	}
	for _, tc := range cases {
		if got := computeSpareSegments(tc.minWALSize, tc.maxWALSize, tc.segSize, 0, 0); got != tc.want {
			t.Errorf("computeSpareSegments(%d, %d, %d, 0, 0) = %d, want %d",
				tc.minWALSize, tc.maxWALSize, tc.segSize, got, tc.want)
		}
	}
}

// TestComputeSpareSegmentsGrowsWithDistanceEstimate confirms a non-zero
// CheckPointDistanceEstimate can push spares above the MinWALSize floor
// (mirrors upstream XLOGfileslop's distance term).
func TestComputeSpareSegmentsGrowsWithDistanceEstimate(t *testing.T) {
	const segSize = int64(32)
	// MinWALSize floor alone wants 1 segment; a distance estimate of 5
	// segments' worth of bytes should win.
	distanceBytes := float64(5 * segSize)
	got := computeSpareSegments(segSize, 0 /* no max */, segSize, distanceBytes, 0)
	// distance *= 1.10 fudge factor -> ceil(5*1.10) = 6 segments.
	if want := 6; got != want {
		t.Fatalf("computeSpareSegments with distance estimate = %d, want %d", got, want)
	}
}

// TestComputeSpareSegmentsCapsAtMaxWALSize confirms MaxWALSize clamps the
// distance-driven spares count back down, even when the distance estimate
// alone would request more (mirrors upstream's maxSegNo clamp).
func TestComputeSpareSegmentsCapsAtMaxWALSize(t *testing.T) {
	const segSize = int64(32)
	distanceBytes := float64(20 * segSize) // would want ~22 segments after the 1.10 fudge
	got := computeSpareSegments(segSize, 3*segSize /* max */, segSize, distanceBytes, 0)
	if want := 3; got != want {
		t.Fatalf("computeSpareSegments with max_wal_size cap = %d, want %d", got, want)
	}
}

// TestRemoveOldSegmentsWithEstimateHonoursDistanceAndMax is the
// RemoveOldSegments-level integration counterpart to the
// computeSpareSegments unit tests above: no MinWALSize floor is
// configured, so only a wired distance estimate causes any recycling —
// and MaxWALSize still caps it below what the raw estimate would request.
func TestRemoveOldSegmentsWithEstimateHonoursDistanceAndMax(t *testing.T) {
	walDir := filepath.Join(t.TempDir(), "pg_wal")
	const segSize = 32
	w, err := NewWriter(Config{WALDir: walDir, SegmentSize: segSize, MaxWALSize: 2 * segSize})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	for i := 0; i < 5; i++ {
		if _, _, err := w.Append(make([]byte, 24)); err != nil {
			t.Fatal(err)
		}
	}
	// Keep segment 3 onward (0,1,2 obsolete). Plain RemoveOldSegments
	// (MinWALSize unset) would unlink all three.
	keepLSN := uint64(3*segSize + 1)
	distanceBytes := float64(10 * segSize) // would want far more than 3 obsolete segments exist
	removed, recycled, err := w.RemoveOldSegmentsWithEstimate(keepLSN, distanceBytes, 0)
	if err != nil {
		t.Fatal(err)
	}
	// MaxWALSize=2 segments caps recycling at 2; the 3rd obsolete segment
	// (the oldest) is unlinked instead.
	if recycled != 2 {
		t.Fatalf("recycled = %d, want 2 (capped by MaxWALSize)", recycled)
	}
	if removed != 1 {
		t.Fatalf("removed = %d, want 1", removed)
	}
}

// TestSlotsInvalidateWALRemoved covers InvalidateObsoleteReplicationSlots
// with RS_INVAL_WAL_REMOVED: every valid slot whose restart_lsn is before the
// oldest kept position is invalidated, loses its restart_lsn, and keeps
// both through a restart. M0149-0078b.
func TestSlotsInvalidateWALRemoved(t *testing.T) {
	dir := t.TempDir()
	s, err := OpenSlots(dir)
	if err != nil {
		t.Fatal(err)
	}
	for name, at := range map[string]uint64{"near": 100, "far": 10, "kept": 200, "unreserved": 0} {
		if _, err := s.Create(name, SlotPhysical, at); err != nil {
			t.Fatal(err)
		}
	}
	invalidated, err := s.InvalidateWALRemoved(101)
	if err != nil {
		t.Fatal(err)
	}
	want := []InvalidatedSlot{{Name: "far", RestartLSN: 10}, {Name: "near", RestartLSN: 100}}
	if !reflect.DeepEqual(invalidated, want) {
		t.Fatalf("invalidated = %v, want %v (each with the restart_lsn it had)", invalidated, want)
	}
	if got := s.MinRestartLSN(); got != 200 {
		t.Fatalf("MinRestartLSN after invalidation = %d, want 200 (kept)", got)
	}
	s2, err := OpenSlots(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"near", "far"} {
		got, err := s2.Get(name)
		if err != nil {
			t.Fatal(err)
		}
		if !got.Invalidated || got.RestartLSN != 0 {
			t.Fatalf("slot %q after reload: invalidated %v restart_lsn %d, want true and 0", name, got.Invalidated, got.RestartLSN)
		}
	}
	for _, name := range []string{"kept", "unreserved"} {
		if got, _ := s2.Get(name); got.Invalidated {
			t.Fatalf("slot %q invalidated", name)
		}
	}
	// A slot exactly at the oldest kept position stays (restart_lsn <
	// oldestLSN, slot.c).
	if inv, err := s.InvalidateWALRemoved(200); err != nil || len(inv) != 0 {
		t.Fatalf("at the boundary: %v, %v; want none", inv, err)
	}
}

// TestRetainInvalidatesByWholeSegments: the slot limit counts whole segments
// from the slot's segment (KeepLogSeg), not bytes. A slot exactly
// max_slot_wal_keep_size segments behind stays even when its byte lag is a
// little more (019 assertion 9); one more segment invalidates it; and
// wal_keep_size keeps it valid as well. No limit invalidates nothing.
// M0149-0078b.
func TestRetainInvalidatesByWholeSegments(t *testing.T) {
	const segSize = retentionTestSegSize
	for _, tc := range []struct {
		name              string
		segsBehind        uint64
		limitSegs, keepMB int64
		want              bool
	}{
		{"at the limit", 3, 3, 0, false},
		{"one segment past", 4, 3, 0, true},
		{"past the limit, kept by wal_keep_size", 4, 3, 1, false},
		{"no limit", 4, 0, 0, false},
		{"unlimited sentinel", 4, -1, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			walDir := filepath.Join(t.TempDir(), "pg_wal")
			w, err := NewWriter(Config{WALDir: walDir, SegmentSize: segSize})
			if err != nil {
				t.Fatal(err)
			}
			defer w.Close()
			appendThroughSegment(t, w, segSize, 6)
			slots, err := OpenSlots(filepath.Dir(walDir))
			if err != nil {
				t.Fatal(err)
			}
			// 6 is the write position's segment; the slot starts 10 bytes
			// into its segment, so the byte lag is over the limit.
			at := (6-tc.segsBehind)*uint64(segSize) + 10
			if _, err := slots.Create("s", SlotPhysical, at); err != nil {
				t.Fatal(err)
			}
			if lag := w.WrittenLSN() - at; tc.name == "at the limit" && lag <= uint64(tc.limitSegs*segSize) {
				t.Fatalf("set-up: byte lag %d is not past the limit", lag)
			}
			var logBuf bytes.Buffer
			r := &SlotAwareRetainer{Writer: w, Slots: slots, MaxSlotKeepBytes: tc.limitSegs * segSize, KeepMB: tc.keepMB,
				Logger: slog.New(slog.NewTextHandler(&logBuf, nil))}
			if err := r.Retain(w.WrittenLSN()); err != nil {
				t.Fatal(err)
			}
			if got, _ := slots.Get("s"); got.Invalidated != tc.want {
				t.Fatalf("invalidated = %v, want %v", got.Invalidated, tc.want)
			}
			// ReportSlotInvalidation: LOG, the bytes behind the first kept
			// byte (the start of segment 6-limit), and the hint. M0149-0078h.
			logged := strings.Contains(logBuf.String(), `msg="invalidating obsolete replication slot \"s\""`)
			if logged != tc.want {
				t.Fatalf("invalidation logged = %v, want %v; log:\n%s", logged, tc.want, logBuf.String())
			}
			if tc.want {
				oldest := uint64(6-tc.limitSegs) * uint64(segSize)
				detail := fmt.Sprintf(`detail="The slot's restart_lsn 0/%X exceeds the limit by %d bytes."`, at, oldest-at)
				hint := `hint="You might need to increase \"max_slot_wal_keep_size\"."`
				for _, want := range []string{"level=INFO", detail, hint} {
					if !strings.Contains(logBuf.String(), want) {
						t.Fatalf("log lacks %s:\n%s", want, logBuf.String())
					}
				}
			}
		})
	}
}

// TestSlotAwareRetainerPrunesBelowSlotHorizon is the integration test
// that ties the three pieces together: a checkpointer-style call into
// the retainer must keep WAL the active slot still needs and remove
// everything older.
func TestSlotAwareRetainerPrunesBelowSlotHorizon(t *testing.T) {
	walDir := filepath.Join(t.TempDir(), "pg_wal")
	const segSize = retentionTestSegSize
	w, err := NewWriter(Config{WALDir: walDir, SegmentSize: segSize})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	appendThroughSegment(t, w, segSize, 5)

	slots, err := OpenSlots(filepath.Dir(walDir))
	if err != nil {
		t.Fatal(err)
	}
	// Slot anchored at the start of segment 1. Even though the
	// checkpoint marker says "everything below segment 5 is
	// redo-redundant", retention must NOT delete segment 1
	// because the slot still needs it.
	if _, err := slots.Create("standby", SlotPhysical, uint64(segSize+1)); err != nil {
		t.Fatal(err)
	}

	r := &SlotAwareRetainer{
		Writer:           w,
		Slots:            slots,
		MaxSlotKeepBytes: 0, // unlimited — slot keeps WAL forever
	}
	// "Checkpoint" sits inside segment 5.
	if err := r.Retain(uint64(5*segSize + 1)); err != nil {
		t.Fatal(err)
	}
	// Segment 0 is obsolete (slot starts at segment 1). Segments
	// 1..5 must remain.
	got := segmentNames(t, walDir)
	want := []string{
		formatSegmentName(1),
		formatSegmentName(2),
		formatSegmentName(3),
		formatSegmentName(4),
		formatSegmentName(5),
	}
	if !equalStringSlices(got, want) {
		t.Fatalf("segments after retain = %v, want %v", got, want)
	}
}

// TestSlotAwareRetainerUsesCheckPointDistanceEstimateFn confirms Retain
// routes through RemoveOldSegmentsWithEstimate (not the plain
// MinWALSize-only RemoveOldSegments) whenever CheckPointDistanceEstimateFn
// is wired — the production path main.go sets up alongside
// (*Checkpointer).CheckPointDistanceEstimate. No MinWALSize/MaxWALSize is
// configured on the writer, so any recycling observed can only have come
// from the distance-estimate path.
func TestSlotAwareRetainerUsesCheckPointDistanceEstimateFn(t *testing.T) {
	walDir := filepath.Join(t.TempDir(), "pg_wal")
	const segSize = retentionTestSegSize
	w, err := NewWriter(Config{WALDir: walDir, SegmentSize: segSize})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	appendThroughSegment(t, w, segSize, 4)

	r := &SlotAwareRetainer{
		Writer:                       w,
		CheckPointDistanceEstimateFn: func() float64 { return float64(10 * segSize) },
	}
	// Checkpoint sits at the start of segment 3 (0,1,2 obsolete).
	if err := r.Retain(uint64(3*segSize + 1)); err != nil {
		t.Fatal(err)
	}
	got := segmentNames(t, walDir)
	// Every obsolete segment must have been recycled (renamed into a
	// fresh future slot), not unlinked — proof the large distance
	// estimate reached RemoveOldSegmentsWithEstimate, since plain
	// RemoveOldSegments (MinWALSize unset) would have unlinked all three.
	if len(got) != 5 {
		t.Fatalf("segments after retain = %v, want 5 (3 kept + 2 recycled by keepSeg=3..7 slot fill)", got)
	}
	for _, name := range got {
		segNo, ok := parseSegmentName(name)
		if !ok {
			t.Fatalf("unparseable segment name %q", name)
		}
		if segNo < 3 {
			t.Fatalf("segment %s (segNo=%d) should have been recycled away, not left below keepSeg=3", name, segNo)
		}
	}
}

// TestSlotAwareRetainerEmitsLagWarning pins the warning behaviour:
// a slot whose lag has crossed LagWarnFraction of MaxSlotKeepBytes
// (but hasn't yet exceeded the cap) gets an event=slot_lag_warning
// log so the operator can act before invalidation.
func TestSlotAwareRetainerEmitsLagWarning(t *testing.T) {
	walDir := filepath.Join(t.TempDir(), "pg_wal")
	const segSize = retentionTestSegSize
	w, err := NewWriter(Config{WALDir: walDir, SegmentSize: segSize})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	appendThroughSegment(t, w, segSize, 3)
	slots, err := OpenSlots(filepath.Dir(walDir))
	if err != nil {
		t.Fatal(err)
	}
	// Slot anchored at LSN 1; current write position is just past
	// 3*segSize = 1536 (and < 1536+56). MaxSlotKeepBytes=3000 →
	// cap not exceeded, but LagWarnFraction*3000 = 1500, so
	// lag > 1500 should warn.
	if _, err := slots.Create("warn_me", SlotPhysical, 1); err != nil {
		t.Fatal(err)
	}

	logs := newLogCapture()
	r := &SlotAwareRetainer{
		Writer:           w,
		Slots:            slots,
		MaxSlotKeepBytes: 3000,
		Logger:           logs.logger(),
	}
	if err := r.Retain(uint64(3*segSize + 1)); err != nil {
		t.Fatal(err)
	}
	// Slot must NOT be invalidated (lag ~1590 < cap 3000).
	got, _ := slots.Get("warn_me")
	if got.Invalidated {
		t.Fatal("slot invalidated; want lag-warning only")
	}
	// We expect at least one log line carrying event=slot_lag_warning
	// for this slot.
	found := false
	for _, e := range logs.entries() {
		if e["event"] == EventSlotLagWarning && e["slot"] == "warn_me" {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("expected slot_lag_warning log; got %v", logs.entries())
	}
}

// TestSlotAwareRetainerInvalidatesAndPrunes confirms that when
// max_slot_wal_keep_size kicks in the retainer flips the slot AND
// then unlinks the segments the now-invalidated slot was holding.
func TestSlotAwareRetainerInvalidatesAndPrunes(t *testing.T) {
	walDir := filepath.Join(t.TempDir(), "pg_wal")
	const segSize = retentionTestSegSize
	w, err := NewWriter(Config{WALDir: walDir, SegmentSize: segSize})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	appendThroughSegment(t, w, segSize, 5)

	slots, err := OpenSlots(filepath.Dir(walDir))
	if err != nil {
		t.Fatal(err)
	}
	// Slot still anchored way back at LSN 1 (start of segment 0).
	// Lag = WrittenLSN - 1 ≈ 5*segSize. With a 32-byte bound the
	// slot is far past the cap and must be invalidated.
	if _, err := slots.Create("laggy", SlotPhysical, 1); err != nil {
		t.Fatal(err)
	}
	r := &SlotAwareRetainer{
		Writer:           w,
		Slots:            slots,
		MaxSlotKeepBytes: 32,
	}
	if err := r.Retain(uint64(5*segSize + 1)); err != nil {
		t.Fatal(err)
	}
	got, err := slots.Get("laggy")
	if err != nil {
		t.Fatal(err)
	}
	if !got.Invalidated {
		t.Fatalf("slot not invalidated; want invalidated after retain")
	}
	// With the slot out of the way, retention falls back to the
	// checkpoint horizon: segments 0..4 are obsolete, segment 5
	// (containing the marker) stays.
	if names := segmentNames(t, walDir); !equalStringSlices(names, []string{formatSegmentName(5)}) {
		t.Fatalf("segments after retain = %v, want [%s]", names, formatSegmentName(5))
	}
}

// segmentNames returns the sorted list of WAL segment file names in
// dir. Anything that doesn't parse as a 24-hex-digit segment name is
// skipped (e.g. tempfiles, subdirs).
func segmentNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if _, ok := parseSegmentName(e.Name()); !ok {
			continue
		}
		out = append(out, e.Name())
	}
	sort.Strings(out)
	return out
}

func equalStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestLogSlotInvalidationText: ReportSlotInvalidation's DETAIL uses
// LSN_FORMAT_ARGS (high and low halves, upper-case hex, no padding) and
// ngettext's singular for one byte. M0149-0078h.
func TestLogSlotInvalidationText(t *testing.T) {
	for _, tc := range []struct {
		restart, oldest uint64
		detail          string
	}{
		{0x1_0000_00A0, 0x1_0000_00A1, "The slot's restart_lsn 1/A0 exceeds the limit by 1 byte."},
		{0x3F0000, 0x500000, "The slot's restart_lsn 0/3F0000 exceeds the limit by 1114112 bytes."},
	} {
		var buf bytes.Buffer
		logSlotInvalidation(slog.New(slog.NewTextHandler(&buf, nil)), InvalidatedSlot{Name: "rep1", RestartLSN: tc.restart}, tc.oldest)
		for _, want := range []string{`msg="invalidating obsolete replication slot \"rep1\""`, `detail="` + tc.detail + `"`} {
			if !strings.Contains(buf.String(), want) {
				t.Errorf("log lacks %s:\n%s", want, buf.String())
			}
		}
	}
}
