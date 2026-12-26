package activity

import (
	"testing"
	"time"

	"github.com/goopg/goopg/internal/port/runtimeshim"
)

// TestTimesFollowWallClock: the times are right after the host's clock was set.
func TestTimesFollowWallClock(t *testing.T) {
	r := NewActivityRegistry(1)
	r.wallOffset.Add(-int64(100 * time.Second)) // the clock was set forward since
	started := runtimeshim.Nanotime()
	r.Snapshot()
	first := r.monoToWall(started)
	if d := time.Since(time.Unix(0, first)); d < -time.Second || d > 10*time.Second {
		t.Errorf("a start of now is %v ago", d)
	}
	r.followClock(first+1000, started)
	if got := r.monoToWall(started); got != first {
		t.Errorf("the time moved by %d ns between two snapshots", got-first)
	}
}
