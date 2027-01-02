package testport

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_TableAMDump: 002_pg_dump's table access method objects dump as
// PG 18.3 dumps them. CREATE MATERIALIZED VIEW ... USING records relam
// (it was parsed and dropped), and a partition depends AUTO on its parent in
// pg_depend, so pg_dump creates a partitioned parent before its partitions.
// Also after a restart. M0110-0001w.
func TestPort_TableAMDump(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "tableamdump")
	n.Start()
	n.SafePSQL("postgres", `create schema dump_test;
CREATE ACCESS METHOD regress_table_am TYPE TABLE HANDLER heap_tableam_handler;
CREATE MATERIALIZED VIEW dump_test.regress_pg_dump_matview_am_0 USING heap AS SELECT 1;
CREATE MATERIALIZED VIEW dump_test.regress_pg_dump_matview_am_1 USING regress_table_am AS SELECT count(*) FROM pg_class;
CREATE TABLE dump_test.regress_pg_dump_table_am_parent (id int) PARTITION BY LIST (id);
ALTER TABLE dump_test.regress_pg_dump_table_am_parent SET ACCESS METHOD regress_table_am;
CREATE TABLE dump_test.regress_pg_dump_table_am_child_1 PARTITION OF dump_test.regress_pg_dump_table_am_parent FOR VALUES IN (1);`)
	check := func(when string) {
		const q = "select string_agg(relname || ' ' || am.amname, ', ' order by relname) from pg_class c join pg_am am on am.oid = c.relam where relname like 'regress_pg_dump%'"
		const want = "regress_pg_dump_matview_am_0 heap, regress_pg_dump_matview_am_1 regress_table_am, " +
			"regress_pg_dump_table_am_child_1 regress_table_am, regress_pg_dump_table_am_parent regress_table_am"
		if got := n.SafePSQL("postgres", q); got != want {
			t.Errorf("%s: relam %q", when, got)
		}
		if got := n.SafePSQL("postgres", "select deptype from pg_depend where objid = 'dump_test.regress_pg_dump_table_am_child_1'::regclass and refobjid = 'dump_test.regress_pg_dump_table_am_parent'::regclass"); got != "a" {
			t.Errorf("%s: partition dependency %q", when, got)
		}
		out, err := exec.Command(filepath.Join(tapnode.BinDir(repo), "pg_dump"), "--restrict-key=x",
			"-h", n.Host(), "-p", n.Port(), "-U", n.User(), "postgres").CombinedOutput()
		if err != nil {
			t.Fatalf("%s: pg_dump: %v\n%s", when, err, out)
		}
		dump := string(out)
		if !strings.Contains(dump, "SET default_table_access_method = regress_table_am;\n\n--\n-- Name: regress_pg_dump_matview_am_1;") {
			t.Errorf("%s: the matview is not dumped with its access method:\n%s", when, dump)
		}
		parent := strings.Index(dump, "CREATE TABLE dump_test.regress_pg_dump_table_am_parent (")
		child := strings.Index(dump, "CREATE TABLE dump_test.regress_pg_dump_table_am_child_1 (")
		if parent < 0 || child < parent {
			t.Errorf("%s: parent at %d, partition at %d", when, parent, child)
		}
	}
	check("after CREATE")
	n.Restart()
	check("after a restart")
}
