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
	"cursors are numbered when a scan is opened, which one that is pruned at run time never is": {
		`SELECT * FROM local_tbl, async_pt WHERE local_tbl.a = async_pt.a AND local_tbl.c = 'bar'`,
	},
	"a scan below an append reads all columns": {
		`SELECT l.a, x.b, x.c FROM local_tbl l, LATERAL (SELECT * FROM async_p1 WHERE a >= l.a AND b < 510 UNION ALL SELECT * FROM async_p2 WHERE a = l.a) x ORDER BY 1, 2`,
	},
	"cursors are numbered when a scan is opened, which that of an InitPlan is at its first use": {
		`SELECT * FROM local_tbl t1 LEFT JOIN (SELECT *, (SELECT count(*) FROM async_pt WHERE a < 3000) FROM async_pt WHERE a < 3000) t2 ON t1.a = t2.a`,
	},
	"cursors are numbered when a scan is opened, which a local member's is after the first requests": {
		`WITH x AS MATERIALIZED (SELECT * FROM async_p1 WHERE b < 10) SELECT a FROM x UNION ALL SELECT a FROM async_p1 WHERE b < 10`,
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
		`SELECT a, (SELECT count(*) FROM nap WHERE nap.b < x.b) FROM (SELECT a, b FROM async_p1 WHERE b < 5 UNION ALL SELECT a, b FROM nap) x ORDER BY a DESC`,
		`SELECT a FROM base_tbl WHERE (a, random() > 0) IN (SELECT a, random() > 0 FROM foreign_tbl)`,
	},
	"a nested append is opened after the first requests, which completes those on its connections": {
		`INSERT INTO insert_tbl (SELECT * FROM async_pt WHERE b < 10 UNION ALL SELECT * FROM async_p1 WHERE a < 1010)`,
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
	var arrived func(i int, reply string) bool
	if oracle == "" {
		arrived = fdwArrived(t, fdwAsyncFile, fdwAsyncDiffers, asRecorded)
	}
	return l, func(script string) []fdwStep { return runFdwScriptUntil(t, l, remote, script, arrived) }
}

// fdwArrived tells runFdwScriptUntil that the remote servers have what is recorded
// for the step, or, where another reply is expected, that nothing came for a while.
func fdwArrived(t *testing.T, file string, differs map[string]string, same func(string) string) func(i int, reply string) bool {
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	want := parseFdwSteps(string(b))
	last, before, since := -1, "", time.Time{}
	return func(i int, reply string) bool {
		if i >= len(want) {
			return true
		}
		// As it is written and read again.
		got := parseFdwSteps(formatFdwSteps([]fdwStep{{step: want[i].step, reply: reply}}))[0].reply
		if same(got) == same(want[i].reply) {
			return true
		}
		if i != last || reply != before {
			last, before, since = i, reply, time.Now()
		}
		return differs[want[i].step] != "" && time.Since(since) > 200*time.Millisecond
	}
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
// a filter, for local tables too, the line about the storage of a Materialize
// node, which goopg does not have, when a server gets a CLOSE, which goopg does
// not wait for (TestPort_PostgresFdwRoundTrips counts them), and the numbers of
// prepared statements, which depend on the connection that answers first.
func asRecorded(reply string) string {
	reply = regexp.MustCompile(`(?m)^.*  Storage: Memory  Maximum Storage: .*\n`).ReplaceAllString(reply, "")
	reply = regexp.MustCompile(`pgsql_fdw_prep_\d+`).ReplaceAllString(reply, "pgsql_fdw_prep")
	reply = regexp.MustCompile(`(?m)^s\d: CLOSE c\d+(\n\(\d+ times\))?\n?`).ReplaceAllString(reply, "")
	reply = strings.TrimSuffix(reply, "\n")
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
		// goopg sends the first FETCH before it knows that the DECLARE has failed.
		lines = slices.DeleteFunc(lines, func(s string) bool {
			srv, cur, ok := strings.Cut(s, ": FETCH 100 FROM ")
			return ok && strings.Contains(reply, "DECLARE") && !strings.Contains(reply, srv+": DECLARE "+cur+" ")
		})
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
