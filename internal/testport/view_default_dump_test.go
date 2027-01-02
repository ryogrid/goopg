package testport

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_ViewDefaultDump: a view's column default (ALTER VIEW ... ALTER
// COLUMN ... SET DEFAULT) is a pg_attrdef row, as in PG, so pg_dump emits
// `ALTER TABLE ONLY <view> ALTER COLUMN ... SET DEFAULT` (002_pg_dump "ALTER
// VIEW test_view SET DEFAULT"), also after a restart. M0110-0001u.
func TestPort_ViewDefaultDump(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "viewdefaultdump")
	n.Start()
	n.SafePSQL("postgres", "create schema dump_test; create table dump_test.test_table (col1 int, col2 text); "+
		"create view dump_test.test_view with (check_option = 'local', security_barrier = true) as select col1 from dump_test.test_table; "+
		"alter view dump_test.test_view alter column col1 set default 1")
	check := func(when string) {
		if got := n.SafePSQL("postgres", "select adnum, pg_get_expr(adbin, adrelid) from pg_attrdef where adrelid = 'dump_test.test_view'::regclass"); got != "1|1" {
			t.Errorf("%s: pg_attrdef %q", when, got)
		}
		out, err := exec.Command(filepath.Join(tapnode.BinDir(repo), "pg_dump"), "--restrict-key=x",
			"-h", n.Host(), "-p", n.Port(), "-U", n.User(), "postgres").CombinedOutput()
		if err != nil {
			t.Fatalf("%s: pg_dump: %v\n%s", when, err, out)
		}
		if !strings.Contains(string(out), "\nALTER TABLE ONLY dump_test.test_view ALTER COLUMN col1 SET DEFAULT 1;\n") {
			t.Errorf("%s: pg_dump lacks the view default:\n%s", when, out)
		}
	}
	check("after ALTER VIEW")
	n.Restart()
	check("after a restart")
}
