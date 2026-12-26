package postmaster

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/libpq"
)

// TestSubPlanKeepsHashTable: a hash join in a correlated subquery builds its table
// once if the hashed side and its keys do not depend on the outer row (ExecReScanHashJoin),
// and for each outer row if it does.
func TestSubPlanKeepsHashTable(t *testing.T) {
	addr, _, stop := startCopyExecServer(t)
	defer stop()
	conn := dialAndCompleteDB(t, addr, "postgres")
	defer conn.Close()
	run := func(q string) (rows []string) {
		t.Helper()
		writeFrontendFrame(t, conn, libpq.MsgQuery, append([]byte(q), 0))
		frames := readUntilReady(t, conn)
		if _, e := commandCompleteTag(t, frames); e != "" {
			t.Fatal(q, e)
		}
		for _, f := range frames {
			if f.Type == libpq.MsgDataRow {
				rows = append(rows, string(f.Payload[6:]))
			}
		}
		return rows
	}
	for _, q := range []string{
		"create table o (a int)", "insert into o values (1), (2), (3)",
		"create table p (a int, b int)", "insert into p select i % 4, i from generate_series(1, 400) i",
		"create table h (b int, c int)", "insert into h values (1, 1), (2, 2), (5, 1), (6, 3), (7, 3)",
		"set enable_nestloop = off", "set enable_mergejoin = off",
	} {
		run(q)
	}
	for _, c := range []struct{ cond, want, loops string }{
		{"p.a = o.a", "2 2 1", "loops=1)"},
		{"h.c = o.a", "2 1 2", "loops=3)"},
		{"h.c - o.a + 1 = p.a", "4 1 0", "loops=3)"}, // the key reads the outer row
	} {
		q := "select (select count(*) from p join h on p.b = h.b where " + c.cond + ") from o order by a"
		if got := strings.Join(run(q), " "); got != c.want {
			t.Errorf("%s: %s, want %s", q, got, c.want)
		}
		plan := run("explain (analyze, costs off, timing off, summary off, buffers off) " + q)
		for i, l := range plan {
			if strings.Contains(l, "->  Hash (") && !strings.Contains(l, c.loops) {
				t.Errorf("want %s for the table of\n%s\nline %d", c.loops, strings.Join(plan, "\n"), i+1)
			}
		}
		if !strings.Contains(strings.Join(plan, "\n"), "->  Hash (") {
			t.Errorf("no hash join:\n%s", strings.Join(plan, "\n"))
		}
	}
}
