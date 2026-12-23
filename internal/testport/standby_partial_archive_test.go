package testport

import (
	"fmt"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestE2E_StandbyRetriesPartialArchiveFile: archive_command is often a plain
// cp, so a standby can fetch a segment that is only partly in the archive. It
// tries again (RestoreArchivedFile, StandbyMode and a file that is too short),
// it does not stop restoring.
func TestE2E_StandbyRetriesPartialArchiveFile(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping archive restore E2E in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	primary := tapnode.NewGoopg(t, repo, "primary")
	primary.EnableArchiving()
	dst := primary.ArchiveDir() + "/%f"
	primary.AppendConf(fmt.Sprintf(`archive_command = 'head -c 1000000 "%%p" > "%s" && sleep 1 && cp "%%p" "%s"'`, dst, dst))
	primary.Start()
	bkp := primary.Backup("b")
	standby := tapnode.InitFromBackupGoopg(t, repo, "standby", primary, bkp, false)
	standby.EnableRestoring(primary, true)
	standby.AppendConf("wal_retrieve_retry_interval = '100ms'")
	standby.AppendConf("log_min_messages = debug1")
	standby.Start()

	primary.SafePSQL("postgres", "CREATE TABLE t AS SELECT generate_series(1,500) AS a")
	lsn := primary.SafePSQL("postgres", "SELECT pg_current_wal_lsn()")
	primary.SafePSQL("postgres", "SELECT pg_switch_wal()")
	if !standby.PollQueryUntil("postgres", fmt.Sprintf("SELECT '%s'::pg_lsn <= pg_last_wal_replay_lsn()", lsn), "t") {
		t.Error("standby did not replay the archived segment")
	}
	if !strings.Contains(standby.LogFrom(0), "has wrong size: 1000000 instead of 16777216") {
		t.Error("the standby never fetched the partial file, so this shows nothing")
	}
}
