package xlog

import (
	"os"
	"sync/atomic"
	"testing"
)

// TestNewSegmentSyncFollowsFsync: a new segment is synced, but not with
// fsync = off, where pg_fsync does nothing.
func TestNewSegmentSyncFollowsFsync(t *testing.T) {
	var syncs atomic.Int32
	prev := syncNewSegment
	syncNewSegment = func(f *os.File) error { syncs.Add(1); return prev(f) }
	defer func() { syncNewSegment = prev }()
	for _, prealloc := range []bool{true, false} {
		for _, off := range []bool{true, false} {
			syncs.Store(0)
			w, err := NewWriter(Config{WALDir: t.TempDir(), SegmentSize: 1 << 20, Preallocate: prealloc, FsyncDisabled: off})
			if err != nil {
				t.Fatal(err)
			}
			appendThroughSegment(t, w, 1<<20, 2)
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			if got := syncs.Load(); (got == 0) != off {
				t.Errorf("Preallocate %v, FsyncDisabled %v: %d syncs of new segments", prealloc, off, got)
			}
		}
	}
}
