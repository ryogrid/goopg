package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_CatalogUpdateOnNewPage: an UPDATE of a catalog row whose new version
// starts a page of the catalog ended a PostgreSQL standby with "WAL contains
// references to invalid pages".
func TestPort_CatalogUpdateOnNewPage(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	primary := tapnode.NewGoopg(t, repo, "primary")
	primary.Start()
	pg := tapnode.InitFromBackupPG(t, repo, "pg_standby", primary, primary.Backup("bkp"), true)
	pg.Start()
	// Each GRANT adds a version of a wide row, a few of which fill a page.
	primary.SafePSQL("postgres", "CREATE ROLE r; CREATE FUNCTION f() RETURNS text LANGUAGE sql AS 'SELECT ''"+strings.Repeat("x", 1500)+"''';"+
		strings.Repeat("GRANT EXECUTE ON FUNCTION f() TO r; REVOKE EXECUTE ON FUNCTION f() FROM r;", 20))
	lsn := primary.SafePSQL("postgres", "SELECT pg_current_wal_lsn()")
	if !primary.PollQueryUntil("postgres", "SELECT count(*) = 1 FROM pg_stat_replication WHERE state = 'streaming' AND '"+lsn+"'::pg_lsn <= replay_lsn", "t") {
		t.Fatalf("the PostgreSQL standby did not replay %s", lsn)
	}
	if got := pg.SafePSQL("postgres", "SELECT length(f())"); got != "1500" {
		t.Errorf("on the standby: %s", got)
	}
}
