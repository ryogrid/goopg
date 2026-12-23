package postmaster

import (
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/libpq/client"
)

const fdwAsyncFile = "testdata/postgres_fdw_async.txt"

// fdwAsyncDiffers is like fdwScanDiffers.
var fdwAsyncDiffers = differs(map[string][]string{
	"each partition is analyzed in the transaction of the statement": {
		`ANALYZE async_pt`,
	},
	"foreign partitions are not joined one by one": {
		`\plan INSERT INTO join_tbl SELECT * FROM async_pt t1, async_pt t2 WHERE t1.a = t2.a AND t1.b = t2.b AND t1.b % 100 = 0`,
		`INSERT INTO join_tbl SELECT * FROM async_pt t1, async_pt t2 WHERE t1.a = t2.a AND t1.b = t2.b AND t1.b % 100 = 0`,
		`\plan INSERT INTO join_tbl SELECT t1.a, t1.b, 'AAA' || t1.c, t2.a, t2.b, 'AAA' || t2.c FROM async_pt t1, async_pt t2 WHERE t1.a = t2.a AND t1.b = t2.b AND t1.b % 100 = 0`,
		`INSERT INTO join_tbl SELECT t1.a, t1.b, 'AAA' || t1.c, t2.a, t2.b, 'AAA' || t2.c FROM async_pt t1, async_pt t2 WHERE t1.a = t2.a AND t1.b = t2.b AND t1.b % 100 = 0`,
	},
	"a rescan replays the rows that were kept, where PostgreSQL reads them again": {
		`INSERT INTO join_tbl SELECT * FROM async_p1 t1, async_pt t2 WHERE t1.a = t2.a AND t1.b = t2.b AND t1.b % 100 = 0`,
	},
	"partitions are not pruned by <, neither while planning nor at the start": {
		`\plan SELECT * FROM async_pt WHERE a < 3000`,
		`\plan SELECT * FROM async_pt WHERE a < 2000`,
		`\plan EXECUTE async_pt_query (3000, 505)`,
		`\plan EXECUTE async_pt_query (2000, 505)`,
		`EXECUTE async_pt_query (2000, 505)`,
		`\plan SELECT * FROM local_tbl t1 LEFT JOIN (SELECT *, (SELECT count(*) FROM async_pt WHERE a < 3000) FROM async_pt WHERE a < 3000) t2 ON t1.a = t2.a`,
		`SELECT * FROM local_tbl t1 LEFT JOIN (SELECT *, (SELECT count(*) FROM async_pt WHERE a < 3000) FROM async_pt WHERE a < 3000) t2 ON t1.a = t2.a`,
	},
	"a join has no parameterized path into an append": {
		`\plan SELECT * FROM local_tbl, async_pt WHERE local_tbl.a = async_pt.a AND local_tbl.c = 'bar'`,
		`SELECT * FROM local_tbl, async_pt WHERE local_tbl.a = async_pt.a AND local_tbl.c = 'bar'`,
	},
	"a scan below an append reads all columns": {
		`SELECT l.a, x.b, x.c FROM local_tbl l, LATERAL (SELECT * FROM async_p1 WHERE a >= l.a AND b < 510 UNION ALL SELECT * FROM async_p2 WHERE a = l.a) x ORDER BY 1, 2`,
		`SELECT count(*) FROM (SELECT * FROM async_pt t1 WHERE leq(t1.b, 505) LIMIT 1) x`,
		`SELECT count(*) FROM (SELECT * FROM async_pt LIMIT 250) x`,
		`SELECT sum(a) FROM (SELECT * FROM async_p1 UNION ALL SELECT * FROM laterr) x`,
		`\ext SELECT sum(a) FROM (SELECT * FROM async_p1 UNION ALL SELECT * FROM laterr) x`,
		`\plan SELECT a FROM base_tbl WHERE (a, random() > 0) IN (SELECT a, random() > 0 FROM foreign_tbl)`,
	},
	"a one-time filter is above the append, for local tables too": {
		`\plan SELECT * FROM async_pt WHERE CURRENT_USER = SESSION_USER`,
		`\plan SELECT * FROM ((SELECT * FROM async_p1 WHERE b < 10) UNION ALL (SELECT * FROM async_p2 WHERE b < 10)) s WHERE CURRENT_USER = SESSION_USER`,
	},
	"cursors are numbered when a scan is opened, which a local member's is after the first requests": {
		`WITH x AS MATERIALIZED (SELECT * FROM async_p1 WHERE b < 10) SELECT a FROM x UNION ALL SELECT a FROM async_p1 WHERE b < 10`,
	},
	"an order is not pushed into an append": {
		`\plan SELECT count(*) FROM async_pt t1, (SELECT DISTINCT b FROM async_pt) t2 WHERE t1.b = t2.b`,
		`SELECT count(*) FROM async_pt t1, (SELECT DISTINCT b FROM async_pt) t2 WHERE t1.b = t2.b`,
		`\plan SELECT * FROM async_pt ORDER BY a`,
		`SELECT a, c FROM async_pt WHERE b < 10 ORDER BY a`,
		`SELECT * FROM async_pt WHERE b = 505 ORDER BY a`,
	},
	"constants and subqueries are written differently, for local tables too": {
		`\plan SELECT a FROM async_p1 UNION ALL SELECT a FROM (SELECT a, random() AS r FROM async_p2) x WHERE r < 2`,
	},
	"another plan for the aggregate": {
		`\plan SELECT a FROM async_p1 UNION ALL SELECT max(a) FROM async_p2 HAVING random() < 2`,
		`\plan SELECT a FROM async_p1 UNION ALL SELECT max(a) FROM async_p2 GROUP BY b`,
	},
	"a subquery runs again with other cursors": {
		`SELECT a, (SELECT max(a) FROM async_p1 WHERE b < x.b) FROM async_pt x WHERE b < 20 AND a < 3000 ORDER BY a`,
		`SELECT l.x, (SELECT f.a + l.x FROM (SELECT a FROM async_p1 WHERE b >= l.x UNION ALL SELECT a FROM async_p1 WHERE b >= l.x) f LIMIT 1) FROM (VALUES (5), (10), (995)) l(x)`,
		`SELECT l.x, (SELECT f.a + l.x FROM (SELECT a FROM async_p1 UNION ALL SELECT a FROM async_p1) f LIMIT 1) FROM (VALUES (5), (10), (995)) l(x)`,
		`SELECT l.x, (SELECT f.a + l.x FROM (SELECT a FROM async_p1 UNION ALL SELECT a FROM async_p1) f OFFSET 150 LIMIT 1) FROM (VALUES (5), (10), (995)) l(x)`,
		`SELECT l.x, (SELECT f.a + l.x FROM (SELECT a FROM async_p1 WHERE b >= l.x UNION ALL SELECT a FROM nap WHERE b < l.x) f LIMIT 1) FROM (VALUES (5), (10)) l(x)`,
		`SELECT l.x, (SELECT f.a + l.x FROM (SELECT a FROM async_p1 UNION ALL SELECT a FROM nap) f LIMIT 1) FROM (VALUES (5), (10)) l(x)`,
		`SELECT a, (SELECT count(*) FROM nap WHERE nap.b < x.b) FROM (SELECT a, b FROM async_p1 WHERE b < 5 UNION ALL SELECT a, b FROM nap) x ORDER BY a DESC`,
		`SELECT a FROM base_tbl WHERE (a, random() > 0) IN (SELECT a, random() > 0 FROM foreign_tbl)`,
	},
	"a nested append is opened after the first requests, which completes those on its connections": {
		`INSERT INTO insert_tbl (SELECT * FROM async_pt WHERE b < 10 UNION ALL SELECT * FROM async_p1 WHERE a < 1010)`,
	},
	"WITH has another plan, and a command in it runs first": {
		`\plan WITH t AS (UPDATE remote_tbl SET c = c || c RETURNING *) INSERT INTO join_tbl SELECT * FROM async_pt LEFT JOIN t ON (async_pt.a = t.a AND async_pt.b = t.b) WHERE leq(async_pt.b, 505)`,
		`WITH t AS (UPDATE remote_tbl SET c = c || c RETURNING *) INSERT INTO join_tbl SELECT * FROM async_pt LEFT JOIN t ON (async_pt.a = t.a AND async_pt.b = t.b) WHERE leq(async_pt.b, 505)`,
	},
	"a FOR loop reads all rows before the first turn": {
		`DO $$ DECLARE r record; n int := 0; BEGIN FOR r IN SELECT * FROM async_pt LOOP n := n + 1; IF n > 150 THEN EXIT; END IF; END LOOP; RAISE NOTICE '%', n; END $$`,
	},
	"the foreign members of a target are read one after the other": {
		`\plan UPDATE async_pt SET c = 'x' WHERE leq(b, 505)`,
	},
})

// startFdwAsync connects to goopg, or to the oracle if one is given, with the
// servers s1 and s2 for the same remote server.
func startFdwAsync(t *testing.T, oracle string) (*fdwLocal, func(script string) []fdwStep) {
	remote := startRemote(t, localInstallBin(t))
	setup, err := os.ReadFile("testdata/postgres_fdw_async_remote.sql")
	if err != nil {
		t.Fatal(err)
	}
	remote.Exec(t, string(setup))
	addr := ""
	if oracle != "" {
		addr = startFdwOracle(t, oracle)
	} else {
		addr = startFdwCluster(t)
	}
	l := connectLocal(t, addr)
	l.conn.SetNoticeHandler(func(f *client.Fields) { l.notices = append(l.notices, fieldsText(f)) })
	for _, name := range []string{"s1", "s2"} {
		createServer(l, remote.Port(), name, ", async_capable 'true'", false)
	}
	return l, func(script string) []fdwStep { return runFdwScript(t, l, remote, script) }
}

// TestPostgresFdwAsync runs the part "test asynchronous execution" of the test
// of postgres_fdw, and more; see TestPostgresFdwScan for how to record it.
func TestPostgresFdwAsync(t *testing.T) {
	oracle := os.Getenv("GOOPG_PGFDW_ORACLE")
	_, run := startFdwAsync(t, oracle)
	steps := run("testdata/postgres_fdw_async.sql")
	if oracle != "" {
		if err := os.WriteFile(fdwAsyncFile, []byte(formatFdwSteps(steps)), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	compareFdwStepsAs(t, steps, fdwAsyncFile, fdwAsyncDiffers, asRecorded)
}

var (
	fdwRemoteLineRE = regexp.MustCompile(`^(s\d): `)
	fdwTimesRE      = regexp.MustCompile(`^\((\d+) times\)$`)
)

// asRecorded leaves out the parentheses that goopg has around a function call as
// a filter, for local tables too.
func asRecorded(reply string) string {
	return byServer(regexp.MustCompile(`(?m)(Filter: )\((leq\([^()]*\))\)$`).ReplaceAllString(reply, "$1$2"))
}

// byServer sorts what the remote servers got by server, since the order between
// connections is a matter of chance. So is how far one gets until another fails,
// and so is the order of the rows of an asynchronous Append that are inserted.
func byServer(reply string) string {
	var lines []string
	for _, l := range strings.Split(reply, "\n") {
		if m := fdwTimesRE.FindStringSubmatch(l); m != nil {
			n, _ := strconv.Atoi(m[1])
			for range n - 1 {
				lines = append(lines, lines[len(lines)-1])
			}
			continue
		}
		lines = append(lines, l)
	}
	key := func(s string) string {
		if m := fdwRemoteLineRE.FindStringSubmatch(s); m != nil {
			return m[1]
		}
		return ""
	}
	slices.SortStableFunc(lines, func(a, b string) int { return strings.Compare(key(a), key(b)) })
	insert := func(s string) bool { return strings.Contains(s, ": INSERT INTO ") }
	for i := 0; i < len(lines); i++ {
		if n := slices.IndexFunc(lines[i:], func(s string) bool { return !insert(s) }); n > 0 {
			slices.Sort(lines[i : i+n])
			i += n
		}
	}
	if strings.HasPrefix(reply, "ERROR") {
		lines = slices.CompactFunc(lines, func(a, b string) bool { return a == b && strings.Contains(a, ": FETCH ") })
	}
	return strings.Join(lines, "\n")
}

// TestPostgresFdwAsyncOverlap shows that the remote servers work at the same
// time, and that they do not when the feature is off.
func TestPostgresFdwAsyncOverlap(t *testing.T) {
	l, _ := startFdwAsync(t, "")
	l.must("CREATE FOREIGN TABLE slow1 (a int, b int, c text) SERVER s1",
		"CREATE FOREIGN TABLE slow2 (a int, b int, c text) SERVER s2",
		"SELECT count(*) FROM (SELECT * FROM slow1 LIMIT 0) x") // connect
	for _, c := range []struct {
		setting  string
		min, max time.Duration
	}{{"on", 2 * time.Second, 3900 * time.Millisecond}, {"off", 4 * time.Second, time.Minute}} {
		l.must("SET enable_async_append = " + c.setting)
		start := time.Now()
		if got := l.runAll("SELECT sum(a) FROM (SELECT a FROM slow1 UNION ALL SELECT a FROM slow2) x", nil, false); got != "= 3" {
			t.Errorf("%s: %s", c.setting, got)
		}
		if d := time.Since(start); d < c.min || d > c.max {
			t.Errorf("enable_async_append = %s took %v", c.setting, d)
		}
	}
}
