package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_ColumnGrantAllowsSelect pins column privileges: with no table
// privilege, GRANT SELECT (x) lets the role read x and nothing else
// (ExecCheckOneRelPerms falls back to the column ACLs). M0150-0008 found the
// granted column refused; owner work fixed it. PG 18.3 reports a column it
// may not read as "permission denied for table t".
func TestPort_ColumnGrantAllowsSelect(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	p := tapnode.NewGoopg(t, repo, "primary")
	p.Start()
	p.SafePSQL("postgres", "CREATE TABLE t (x int, y int); INSERT INTO t VALUES (1, 2); CREATE ROLE r LOGIN; GRANT SELECT (x) ON t TO r")
	out, stderr, exit := p.PSQLConnstr("host="+p.Host()+" port="+p.Port()+" dbname=postgres user=r", "SELECT x FROM t", true)
	if exit != 0 || strings.TrimSpace(out) != "1" {
		t.Errorf("SELECT x as r: out %q stderr %q exit %d, want 1", out, stderr, exit)
	}
	_, stderr, exit = p.PSQLConnstr("host="+p.Host()+" port="+p.Port()+" dbname=postgres user=r", "SELECT y FROM t", true)
	if exit == 0 || !strings.Contains(stderr, "permission denied for table t") {
		t.Errorf("SELECT y as r: stderr %q exit %d, want PG's permission denied for table t", stderr, exit)
	}
}
