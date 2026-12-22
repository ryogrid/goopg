package postmaster

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/libpq/client"
	"github.com/goopg/goopg/internal/testutil/pgcluster"
)

// SELECT through postgres_fdw against a real PostgreSQL. The statements of
// testdata/postgres_fdw_scan.sql run on goopg; the replies, and what the remote
// server logs, are compared with those of PostgreSQL with the original
// postgres_fdw, which this writes:
//
//	GOOPG_PGFDW_ORACLE=$(scripts/pgfdw-oracle.sh bindir) go test ./internal/postmaster -run TestPostgresFdwScan
//
// GOOPG_PGFDW_GOT=FILE keeps what goopg replied.
//
// A line of the script is a statement, a "# section", or a command:
//
//	\sql QUERY      the Remote SQL and Filter lines of the query's plan
//	\ext QUERY | v  the query with the extended protocol and parameters
//	\cancel QUERY   cancels it while the remote server sleeps

const fdwScanFile = "testdata/postgres_fdw_scan.txt"

// fdwScanDiffers lists the steps whose output is not PostgreSQL's. The rows are
// the same but where the reason says so.
var fdwScanDiffers = differs(map[string][]string{
	"aggregates and LIMIT are not pushed down": {
		`SELECT count(*) FROM small`, `SELECT * FROM small LIMIT 1`, `SELECT * FROM small LIMIT 0`, `\sql SELECT count(*) FROM small`,
		`SELECT * FROM small2 LIMIT 2`, `SELECT * FROM small2 LIMIT 3`, `SELECT count(*) FROM ft1`, `SELECT count(*), sum(c1) FROM ft1`,
		`SELECT count(*) FROM types WHERE tsz = '29.02.2020 21:34:56.5' AND iv = 'P1Y2M-3DT4H5M6.7S'`, `SELECT * FROM diverr LIMIT 1`,
		`SELECT g, (SELECT s.b FROM small s WHERE s.a = g LIMIT 1) FROM generate_series(1, 3) g`,
	},
	"the row locks are checked again here, without effect": {
		`\sql SELECT * FROM small WHERE a = 1 FOR UPDATE`, `\sql SELECT b FROM small WHERE a = 1 FOR UPDATE`,
	},
	"the values differ on local tables too: float8 * int is 0 for NULL, and IntervalStyle has no effect": {
		`SELECT id, pg_typeof(iv), i8 + 1, f8 * 2, n + 1, length(vc), c || '|', d + 1, ts + iv, tsz, ia[1], ta[2], (p).b, dom + 1, e > 'sad', r4 @> 2, jb -> 'b' -> 1 FROM types WHERE id < 3`,
		`SELECT f4, f8, ba, d, tiz, ts, tsz, iv, da, tza, tr FROM types WHERE id = 1`,
	},
	"EXPLAIN writes the filter or the join differently for local tables too": {
		`\sql SELECT * FROM small WHERE isodd(a)`, `\sql SELECT b FROM small WHERE isodd(a) AND a > 1`, `\sql SELECT b FROM small WHERE random() > 2 AND a = 1`,
		`\sql SELECT * FROM small WHERE b = current_user`, `\sql SELECT * FROM colls WHERE a = 'a' AND b < 'x' COLLATE "C"`,
		`\sql SELECT * FROM types WHERE e = 'ok'`, `\sql SELECT * FROM types WHERE p = ROW(1, 'x')::pair`,
		`\sql SELECT b FROM small WHERE a = (SELECT max(a) FROM loc WHERE a < 3)`,
		`\sql SELECT s.b FROM small s, loc l WHERE s.a = l.a FOR UPDATE OF l`, `\sql SELECT s.b FROM small s, loc l WHERE s.a = l.a FOR SHARE OF s`,
		`EXPLAIN (VERBOSE, COSTS OFF, FORMAT JSON) SELECT * FROM small WHERE a = 1`,
	},
	"a scan that a false condition prevents is not started": {
		`SELECT * FROM small WHERE now() < '1990-01-01'`,
	},
	"a condition on a NULL parameter is not found to be false while planning": {
		`EXECUTE p(NULL)`, `\ext SELECT * FROM small WHERE a = $1::int | NULL`,
	},
	"goopg runs a subquery again with other cursors, or not at all for a value it had, and ends it after the statement": {
		`SELECT l.a, (SELECT b FROM small2 s WHERE s.a = l.a) FROM loc l`,
		`SELECT l.a, (SELECT count(*) FROM (SELECT * FROM small2 s OFFSET 0) x WHERE x.a > 1 OR l.a IS NULL) FROM loc l`,
		`SELECT l.a, x.b FROM loc l, LATERAL (SELECT b FROM small2 s WHERE s.a >= l.a ORDER BY a LIMIT 1) x`,
		`SELECT l.a, x.b FROM loc l LEFT JOIN LATERAL (SELECT b FROM small2 s WHERE s.a = l.a OFFSET 0) x ON true`,
		`SELECT l.a FROM loc l WHERE l.a NOT IN (SELECT a FROM small2 s WHERE s.a IS NOT NULL)`,
	},
	"another join order": {`SELECT l.a FROM loc l WHERE EXISTS (SELECT 1 FROM small2 s WHERE s.a = l.a)`},
	"a cursor's plan is closed at its end, and FETCH ABSOLUTE does not go back from there, which is so for local tables too": {
		`FETCH ALL FROM a`, `CLOSE a`, `DECLARE a SCROLL CURSOR FOR SELECT * FROM small2 ORDER BY a`, `FETCH 3 FROM a`,
		`FETCH ABSOLUTE 2 FROM a`, `FETCH NEXT FROM a`, `COMMIT`,
	},
	"a foreign table has no other system columns": {`SELECT xmin IS NULL, a FROM small WHERE a = 1`},
})

func differs(byReason map[string][]string) map[string]string {
	m := map[string]string{}
	for why, steps := range byReason {
		for _, s := range steps {
			m[s] = why
		}
	}
	return m
}

type fdwStep struct{ section, step, reply string }

func (l *fdwLocal) reply(res *client.Result, err error) string {
	l.t.Helper()
	if err != nil {
		l.t.Fatal(err)
	}
	out := slices.Clone(l.notices)
	switch {
	case res == nil:
		l.t.Fatalf("no result: %s", l.conn.ErrorMessage())
	case res.Err != nil:
		s := res.Err.SeverityNonLocalized + " " + res.Err.SQLState + " " + res.Err.Message
		for _, f := range [][2]string{{"DETAIL", res.Err.Detail}, {"HINT", res.Err.Hint}, {"CONTEXT", res.Err.Context}} {
			if f[1] != "" {
				s += "\n    " + f[0] + " " + f[1]
			}
		}
		out = append(out, s)
	case res.Status == client.FatalError:
		l.t.Fatal(res.ErrMsg)
	case res.Status == client.TuplesOK:
		for r := range res.NumRows() {
			var cells []string
			for _, c := range res.Row(r) {
				if c == nil {
					cells = append(cells, "NULL")
				} else {
					cells = append(cells, strings.ReplaceAll(string(c), strings.Repeat("w", 9000), "w*9000"))
				}
			}
			out = append(out, "= "+strings.Join(cells, "|"))
		}
		if len(out) > 12 {
			out = append(out[:6], fmt.Sprintf("(%d rows)", len(out)), out[len(out)-1])
		}
	}
	return strings.Join(out, "\n")
}

func (l *fdwLocal) runAll(sql string, params []string, extended bool) string {
	l.t.Helper()
	l.notices = nil
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if !extended {
		return l.reply(l.conn.Exec(ctx, sql))
	}
	var vals []*string
	for _, p := range params {
		if p == "NULL" {
			vals = append(vals, nil)
		} else {
			vals = append(vals, &p)
		}
	}
	if err := l.conn.SendQueryParams(sql, nil, vals); err != nil {
		l.t.Fatal(err)
	}
	return l.reply(l.conn.GetResultLast(ctx))
}

var fdwPlanLineRE = regexp.MustCompile(`^= *(?:->)? *((?:Remote SQL|Filter|Sort Key|Join Filter|Hash Cond|Merge Cond|One-Time Filter): .*|(?:->)? *(?:Sort|LockRows|Limit|Merge Join|Hash Join|Nested Loop.*|Foreign Scan on .*))$`)

func planLines(explain string) string {
	var out []string
	for _, line := range strings.Split(explain, "\n") {
		if m := fdwPlanLineRE.FindStringSubmatch(line); m != nil {
			out = append(out, m[1])
		} else if !strings.HasPrefix(line, "=") {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

// remoteStatements reads the commands that arrive at a remote server, with
// their parameters.
func (r *remoteLog) statements(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile(r.path)
	if err != nil {
		t.Fatal(err)
	}
	b = b[:strings.LastIndexByte(string(b), '\n')+1]
	var out []string
	ours := false
	for _, line := range strings.Split(string(b[r.pos:]), "\n") {
		if strings.HasPrefix(line, "\t") {
			if ours {
				out[len(out)-1] += " " + strings.TrimSpace(line)
			}
			continue
		}
		ours = false
		m := remoteAnyStatementRE.FindStringSubmatch(line)
		if m == nil || strings.HasPrefix(m[3], "SET ") {
			continue
		}
		if m[2] == "DETAIL:  Parameters: " {
			out[len(out)-1] += " [" + m[3] + "]"
			continue
		}
		out, ours = append(out, m[1]+": "+m[3]), true
	}
	r.pos = len(b)
	return out
}

var remoteAnyStatementRE = regexp.MustCompile(`^seq_(\w+)\|(LOG:  statement: |LOG:  execute <unnamed>: |DETAIL:  Parameters: )(.*)$`)

func runFdwScript(t *testing.T, l *fdwLocal, remote *pgcluster.Cluster, script string) []fdwStep {
	src, err := os.ReadFile(script)
	if err != nil {
		t.Fatal(err)
	}
	log := &remoteLog{path: filepath.Join(filepath.Dir(remote.DataDir()), "pg.log")}
	log.statements(t)
	var out []fdwStep
	section := ""
	for _, step := range strings.Split(strings.TrimSpace(string(src)), "\n") {
		if strings.HasPrefix(step, "#") {
			section = step
			continue
		}
		var reply string
		cmd, arg, _ := strings.Cut(step, " ")
		switch cmd {
		case `\sql`:
			reply = planLines(l.runAll("EXPLAIN (VERBOSE, COSTS OFF) "+arg, nil, false))
		case `\ext`:
			sql, params, has := strings.Cut(arg, " | ")
			var vals []string
			if has {
				vals = strings.Split(params, " | ")
			}
			reply = l.runAll(sql, vals, true)
		case `\cancel`:
			done := make(chan struct{})
			go func() {
				defer close(done)
				waitRemote(t, remote, "SELECT count(*) FROM pg_stat_activity WHERE application_name LIKE 'seq%' AND wait_event = 'PgSleep'", "1")
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				if err := l.conn.Cancel(ctx); err != nil {
					t.Error(err)
				}
			}()
			reply = l.runAll(arg, nil, false)
			<-done
			waitRemote(t, remote, "SELECT count(*) FROM pg_stat_activity WHERE wait_event = 'PgSleep'", "0")
		default:
			reply = l.runAll(step, nil, false)
		}
		lines := log.statements(t)
		if reply != "" {
			lines = append(strings.Split(reply, "\n"), lines...)
		}
		// A long scan is the same command over and over.
		for i := 0; i < len(lines); i++ {
			n := 1
			for i+n < len(lines) && lines[i+n] == lines[i] {
				n++
			}
			if n > 2 {
				lines = slices.Replace(lines, i+1, i+n, fmt.Sprintf("(%d times)", n))
			}
		}
		text := strings.ReplaceAll(strings.Join(lines, "\n"), strconv.Itoa(remote.Port()), "PORT")
		out = append(out, fdwStep{section, step, text})
	}
	return out
}

func formatFdwSteps(steps []fdwStep) string {
	var b strings.Builder
	section := ""
	for _, s := range steps {
		if s.section != section {
			section = s.section
			fmt.Fprintf(&b, "%s\n", section)
		}
		fmt.Fprintf(&b, "%s\n", s.step)
		if s.reply != "" {
			fmt.Fprintf(&b, "  %s\n", strings.ReplaceAll(s.reply, "\n", "\n  "))
		}
	}
	return b.String()
}

func parseFdwSteps(text string) []fdwStep {
	var out []fdwStep
	section := ""
	for _, line := range strings.Split(strings.TrimSuffix(text, "\n"), "\n") {
		if rest, ok := strings.CutPrefix(line, "  "); ok {
			s := &out[len(out)-1]
			if s.reply != "" {
				s.reply += "\n"
			}
			s.reply += rest
		} else if strings.HasPrefix(line, "#") {
			section = line
		} else {
			out = append(out, fdwStep{section: section, step: line})
		}
	}
	return out
}

// compareFdwSteps reports the steps that differ from the recorded ones without
// being listed, and the other way round.
func compareFdwSteps(t *testing.T, got []fdwStep, file string, differs map[string]string) {
	t.Helper()
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	want := parseFdwSteps(string(b))
	got = parseFdwSteps(formatFdwSteps(got))
	if dst := os.Getenv("GOOPG_PGFDW_GOT"); dst != "" {
		_ = os.WriteFile(dst, []byte(formatFdwSteps(got)), 0o644)
	}
	if len(got) != len(want) {
		t.Fatalf("%d steps, %d recorded: run the script on PostgreSQL again", len(got), len(want))
	}
	found := map[string]bool{}
	for i, w := range want {
		g := got[i]
		if g.step != w.step {
			t.Fatalf("step %q, recorded %q", g.step, w.step)
		}
		if g.reply == w.reply {
			continue
		}
		found[w.step] = true
		if differs[w.step] == "" {
			t.Errorf("%s: %s\n got %s\nwant %s", w.section, w.step, strings.ReplaceAll(g.reply, "\n", "\n     "), strings.ReplaceAll(w.reply, "\n", "\n     "))
		}
	}
	for s := range differs {
		if !found[s] {
			t.Errorf("listed as different but it is not: %s", s)
		}
	}
}

func TestPostgresFdwScan(t *testing.T) {
	oracle := os.Getenv("GOOPG_PGFDW_ORACLE")
	remote := startRemote(t, localInstallBin(t))
	setup, err := os.ReadFile("testdata/postgres_fdw_scan_remote.sql")
	if err != nil {
		t.Fatal(err)
	}
	remote.Exec(t, string(setup))
	addr := ""
	if oracle != "" {
		addr = startFdwOracle(t, oracle)
	} else {
		addr, _ = startFdwServer(t, nil)
	}
	l := connectLocal(t, addr)
	createServer(l, remote.Port(), "s1", "", false)
	l.must("SET timezone = 'UTC'")
	steps := runFdwScript(t, l, remote, "testdata/postgres_fdw_scan.sql")
	if oracle != "" {
		if err := os.WriteFile(fdwScanFile, []byte(formatFdwSteps(steps)), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	compareFdwSteps(t, steps, fdwScanFile, fdwScanDiffers)
}
