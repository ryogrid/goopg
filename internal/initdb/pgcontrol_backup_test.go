package initdb

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/goopg/goopg/internal/access/transam/control"
)

// TestBackupControlImageOfStandby: the copied files can have pages of records
// that were being replayed, up to the point in pg_control.
func TestBackupControlImageOfStandby(t *testing.T) {
	for _, c := range []struct {
		replayed, point, want uint64
		wantTLI               uint32
	}{
		{0, 5000, 0, 0}, // a primary
		{6000, 5000, 6000, 2}, // the standby changed its timeline during the backup
		{4000, 5000, 5000, 2},
	} {
		dir := freshDataDir(t)
		if err := control.UpdateControlFile(dir, func(cd *control.ControlFileData) {
			cd.MinRecoveryPoint, cd.MinRecoveryPointTLI = c.point, 2
		}); err != nil {
			t.Fatal(err)
		}
		image, err := BackupControlImage(dir, 1001, 1001, 1, c.replayed)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, pgControlFile), image, 0o600); err != nil {
			t.Fatal(err)
		}
		cd, err := control.ReadControlFile(dir)
		if err != nil {
			t.Fatal(err)
		}
		if cd.MinRecoveryPoint != c.want || cd.MinRecoveryPointTLI != c.wantTLI {
			t.Errorf("%+v: point %d on timeline %d", c, cd.MinRecoveryPoint, cd.MinRecoveryPointTLI)
		}
	}
}

// TestTimelineIDAfterPromotion: until its first checkpoint only the minimum
// recovery point of a promoted server names the new timeline.
func TestTimelineIDAfterPromotion(t *testing.T) {
	dir := freshDataDir(t)
	if err := control.UpdateControlFile(dir, func(cd *control.ControlFileData) {
		cd.CheckPointCopyThisTLI, cd.MinRecoveryPoint, cd.MinRecoveryPointTLI = 1, 5000, 2
	}); err != nil {
		t.Fatal(err)
	}
	if err := CreateStandbySignal(dir); err != nil {
		t.Fatal(err)
	}
	if tli, err := LoadOrCreateTimelineID(dir); err != nil || tli != 1 {
		t.Errorf("in recovery: %d, %v", tli, err)
	}
	if err := RemoveStandbySignal(dir); err != nil {
		t.Fatal(err)
	}
	if tli, err := LoadOrCreateTimelineID(dir); err != nil || tli != 2 {
		t.Errorf("promoted: %d, %v", tli, err)
	}
}
