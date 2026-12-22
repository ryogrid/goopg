package postmaster

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/access/transam/multixact"
	"github.com/goopg/goopg/internal/initdb"
	"github.com/goopg/goopg/internal/libpq/client"
	"github.com/goopg/goopg/internal/testutil/pgcluster"
	"github.com/goopg/goopg/internal/utils/activity"
	"github.com/goopg/goopg/internal/utils/misc"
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
//	\plan QUERY     the query's plan without Output and other details
//	\ext QUERY | v  the query with the extended protocol and parameters
//	\where COND     the rows of ft it selects, and what of it is sent
//	\dml QUERY      the \plan of a statement, the statement, and \changes
//	\changes ...    what the remote tables have that they did not at the start,
//	                to which they return (saved.changes and saved.reset there)
//	\copy ... | l   a COPY, with its input lines, in a session of its own
//	\cancel QUERY   cancels it while the remote server sleeps
//	\fetch QUERY    waits until s2 has got the FETCH that the query leaves behind

const fdwScanFile = "testdata/postgres_fdw_scan.txt"

// fdwScanDiffers lists the steps whose output is not PostgreSQL's. The rows are
// the same but where the reason says so.
var fdwScanDiffers = differs(map[string][]string{
	"the values differ on local tables too: IntervalStyle has no effect": {
		`SELECT f4, f8, ba, d, tiz, ts, tsz, iv, da, tza, tr FROM types WHERE id = 1`,
	},
	"EXPLAIN writes the filter or the join differently for local tables too": {
		`EXPLAIN SELECT * FROM ft1 WHERE c2 = 5 AND isodd(c1)`,
		`\sql SELECT * FROM few, ft1 WHERE few.b = ft1.c1 AND isodd(ft1.c2 + few.a)`,
		`\sql SELECT * FROM few f, few g, ft1 WHERE f.b = ft1.c1 AND g.a = ft1.c2`,
		`\sql SELECT * FROM keyed k, ft1 WHERE k.b = 5 AND ft1.c2 = k.b AND k.a = ft1.c1`,
		`\sql SELECT * FROM small WHERE isodd(a)`, `\sql SELECT b FROM small WHERE isodd(a) AND a > 1`, `\sql SELECT b FROM small WHERE random() > 2 AND a = 1`,
		`\sql SELECT * FROM ft1 WHERE c1 = c2 AND isodd(c1) AND c2 = 5`, `\sql SELECT * FROM ft1 ORDER BY c3 COLLATE "C"`,
		`\sql SELECT * FROM ft1 WHERE isodd(c1) ORDER BY c1`, `\sql SELECT * FROM (SELECT * FROM ft1 ORDER BY c1 OFFSET 0) x WHERE isodd(c2)`,
		`\sql SELECT * FROM small WHERE b = current_user`, `\sql SELECT * FROM colls WHERE a = 'a' AND b < 'x' COLLATE "C"`,
		`\sql SELECT * FROM types WHERE e = 'ok'`, `\sql SELECT * FROM types WHERE p = ROW(1, 'x')::pair`,
		`\sql SELECT s.b FROM small s, loc l WHERE s.a = l.a FOR UPDATE OF l`, `\sql SELECT s.b FROM small s, loc l WHERE s.a = l.a FOR SHARE OF s`,
		`EXPLAIN (VERBOSE, COSTS OFF, FORMAT JSON) SELECT * FROM small WHERE a = 1`,
	},
	"DISTINCT and window functions sort what is sorted": {
		`\sql SELECT DISTINCT c1 FROM ft1 ORDER BY c1`, `\sql SELECT c2, row_number() OVER (ORDER BY c1) FROM ft1`,
	},
	"another join method, and the column b of both": {
		`SELECT v.a, w.b FROM vsmall v, vsmall w WHERE v.a = w.a ORDER BY 1`,
		`SELECT v.a, i.b FROM vsmall v, vinv i WHERE v.a = i.a ORDER BY 1`,
	},
	"permissions are checked when a scan starts, not before all of them": {
		`SELECT v.a FROM vsmall v, small s WHERE v.a = s.a`,
	},
	"an order by an expression that a view computes stays here": {
		`SELECT * FROM vexpr WHERE k > 1 ORDER BY k`, `SELECT l.a, e.t FROM loc l JOIN vexpr e ON l.a = e.k ORDER BY 1`,
	},
	"a view with security_barrier is planned by itself": {`SELECT b FROM vbar WHERE a = 2`},
	"goopg also plans the subquery by itself, and asks for its costs": {
		`\sql SELECT * FROM few WHERE EXISTS (SELECT 1 FROM ft1 WHERE few.b = ft1.c1)`,
		`\sql SELECT * FROM few WHERE NOT EXISTS (SELECT 1 FROM ft1 WHERE few.b = ft1.c1)`,
		`SELECT few.a FROM few WHERE NOT EXISTS (SELECT 1 FROM ft1 WHERE few.b = ft1.c1)`,
	},
	"goopg has no Memoize above a foreign scan": {
		`EXPLAIN (ANALYZE, COSTS OFF, TIMING OFF, SUMMARY OFF, BUFFERS OFF) SELECT * FROM few, ft1 WHERE few.b = ft1.c1`,
	},
	"a generic plan is made, with estimates, for each execution": {`EXECUTE re(6)`},
	"conditions that contradict each other are sent":             {`\sql SELECT * FROM ft1 WHERE c1 = 1 AND c1 = 2`},
	"a scan that a false condition prevents is not started": {
		`SELECT * FROM small WHERE now() < '1990-01-01'`,
	},
	"a condition on a NULL parameter is not found to be false while planning": {
		`EXECUTE p(NULL)`, `\ext SELECT * FROM small WHERE a = $1::int | NULL`,
	},
	"goopg runs a subquery again with other cursors, or not at all for a value it had": {
		`SELECT o.a, (SELECT count(*) FROM few, ft1 WHERE few.b = ft1.c1 AND ft1.c2 > o.a * 3) FROM few o`,
		`SELECT o.a, (SELECT count(*) FROM few, ft1 WHERE few.b = ft1.c1 AND isodd(ft1.c2 + o.a)) FROM few o`,
		`SELECT l.a, (SELECT b FROM small2 s WHERE s.a = l.a) FROM loc l`,
		`SELECT l.a, (SELECT count(*) FROM (SELECT * FROM small2 s OFFSET 0) x WHERE x.a > 1 OR l.a IS NULL) FROM loc l`,
		`SELECT l.a, x.b FROM loc l, LATERAL (SELECT b FROM small2 s WHERE s.a >= l.a ORDER BY a LIMIT 1) x`,
		`SELECT l.a, x.b FROM loc l LEFT JOIN LATERAL (SELECT b FROM small2 s WHERE s.a = l.a OFFSET 0) x ON true`,
	},
	"another join order": {`SELECT l.a FROM loc l WHERE EXISTS (SELECT 1 FROM small2 s WHERE s.a = l.a)`},
	"a cursor's plan is closed at its end, and FETCH ABSOLUTE does not go back from there, which is so for local tables too": {
		`FETCH ALL FROM a`, `CLOSE a`, `FETCH ABSOLUTE 2 FROM a`, `FETCH NEXT FROM a`, `COMMIT`,
	},
	"a foreign table has no other system columns": {`SELECT xmin IS NULL, a FROM small WHERE a = 1`},
})

var fdwQualsDiffer = differs(map[string][]string{
	"goopg does not accept the expression, on local tables either": {
		`\where trim(t) = 'foo'`, `\where ia = ARRAY[1, 2]`, `\where ia = ARRAY[c1, 2]`,
		`\where make_interval(days => c1) = iv`, `\where (d, d) OVERLAPS (d, d)`, `\where jsonb_typeof(jb) = 'object'`,
		`\where host(ip) = 'x'`, `\where f_ext(1) = c1`,
	},
	"another error, or none, on local tables too": {
		`\where to_number(t, '999') = 1`, `\where to_date(t, 'YYYY') = d`, `\where pt = pt`,
	},
	"checked here, with the same rows: the constant is not understood while planning": {
		`\where c1 = '0x1F'`, `\where ia = '{{1,2},{3,4}}'`, `\where iv = interval '1' day`, `\where m = '12.34'`, `\where r && int4range(1, 5)`,
		`\where f_strict_ext(c1, NULL) = 1`, `\where f_over_ext('a') = c1`, `\where pi() > f8`,
	},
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

var fdwPlanLineRE = regexp.MustCompile(`^= *(?:->)? *((?:Remote SQL|Batch Size|Filter|Sort Key|Join Filter|Hash Cond|Merge Cond|One-Time Filter): .*|(?:->)? *(?:Sort|LockRows|Limit|Merge Join|Hash Join|Nested Loop.*|(?:Foreign (?:Scan|Update|Delete)|Insert|Update|Delete) on .*))$`)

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

var remoteAnyStatementRE = regexp.MustCompile(`^seq_(\w+)\|(LOG:  statement: |LOG:  execute (?:<unnamed>|pgsql_fdw_prep_\d+): |DETAIL:  Parameters: )(.*)$`)

func runFdwScript(t *testing.T, l *fdwLocal, remote *pgcluster.Cluster, script string) []fdwStep {
	src, err := os.ReadFile(script)
	if err != nil {
		t.Fatal(err)
	}
	log := &remoteLog{path: filepath.Join(filepath.Dir(remote.DataDir()), "pg.log")}
	log.statements(t)
	var out []fdwStep
	section := ""
	var todo []string
	for _, step := range strings.Split(strings.TrimSpace(string(src)), "\n") {
		if stmt, ok := strings.CutPrefix(step, `\dml `); ok {
			// Apart, so that a listed difference of one hides nothing of the others.
			todo = append(todo, `\plan `+stmt, stmt, `\changes `+stmt)
		} else {
			todo = append(todo, step)
		}
	}
	for _, step := range todo {
		if strings.HasPrefix(step, "#") {
			section = step
			continue
		}
		var reply string
		cmd, arg, _ := strings.Cut(step, " ")
		switch cmd {
		case `\sql`:
			reply = planLines(l.runAll("EXPLAIN (VERBOSE, COSTS OFF) "+arg, nil, false))
		case `\plan`:
			reply = regexp.MustCompile(`(?m)^= *(?:Output|Buffers|Disabled): .*\n`).ReplaceAllString(l.runAll("EXPLAIN (VERBOSE, COSTS OFF) "+arg, nil, false)+"\n", "")
			reply = strings.TrimSuffix(reply, "\n")
		case `\ext`:
			sql, params, has := strings.Cut(arg, " | ")
			var vals []string
			if has {
				vals = strings.Split(params, " | ")
			}
			reply = l.runAll(sql, vals, true)
		case `\where`:
			sql := "SELECT c1, c2 FROM ft WHERE " + arg
			plan := l.runAll("EXPLAIN (VERBOSE, COSTS OFF) "+sql, nil, false)
			_, where, _ := strings.Cut(regexp.MustCompile(`(?m)^= *Remote SQL: .*$`).FindString(plan), " WHERE ")
			if !strings.Contains(plan, "Foreign Scan on") {
				where = "no scan"
			}
			if strings.Contains(plan, "Filter: ") {
				where += " local"
			}
			reply = strings.TrimSpace(where) + "\n" + strings.ReplaceAll(l.runAll(sql, nil, false), "\n", " ")
			log.statements(t)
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
		case `\fetch`:
			reply = l.runAll(arg, nil, false)
			waitRemote(t, remote, "SELECT count(*) FROM pg_stat_activity WHERE application_name = 'seq_s2' AND query LIKE 'FETCH %'", "1")
		case `\remote`:
			remote.Exec(t, arg)
			log.statements(t)
		case `\copy`:
			reply = l.copyFrom(arg)
		case `\changes`:
			var err error
			if reply, err = remote.PSQLCombined("-X", "-q", "-At", "-c", "SELECT saved.changes()", "-c", "SELECT saved.reset()"); err != nil {
				t.Fatal(reply)
			}
			reply = strings.TrimSpace(reply)
		default:
			reply = l.runAll(step, nil, false)
		}
		if out := strings.Split(reply, "\n"); len(out) > 12 && cmd != `\sql` && cmd != `\plan` && cmd != `\changes` {
			reply = strings.Join(append(out[:6], fmt.Sprintf("(%d lines)", len(out)), out[len(out)-1]), "\n")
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
		text := regexp.MustCompile(`\b`+strconv.Itoa(remote.Port())+`\b`).ReplaceAllString(strings.Join(lines, "\n"), "PORT")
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
	compareFdwStepsAs(t, got, file, differs, func(s string) string { return s })
}

// compareFdwStepsAs compares what same makes of the replies.
func compareFdwStepsAs(t *testing.T, got []fdwStep, file string, differs map[string]string, same func(string) string) {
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
		if same(g.reply) == same(w.reply) {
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

// startFdwCluster runs goopg on a data directory of its own, so with the system
// catalogs in it, and with postgres_fdw set up.
func startFdwCluster(t *testing.T) (addr string) {
	t.Helper()
	dir := t.TempDir()
	if err := initdb.Init(initdb.Options{DataDir: dir, NoSync: true}); err != nil {
		t.Fatal(err)
	}
	rt, err := initdb.Open(initdb.OpenOptions{DataDir: dir, PoolSlots: 512})
	if err != nil {
		t.Fatal(err)
	}
	srv := New(Config{
		Address: "127.0.0.1:0", Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		AcceptDeadline: 25 * time.Millisecond, HandshakeTimeout: 2 * time.Second,
		Catalog: rt.Catalog, Pool: rt.Pool, TxnMgr: rt.TxnMgr, Checkpointer: rt.Checkpointer, WAL: rt.WAL, VM: rt.VM,
		Registry: misc.BuildDefaultRegistry(), Activity: activity.NewActivityRegistry(20), MultiXact: multixact.NewStore(),
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Run(ctx) }()
	<-srv.Ready()
	t.Cleanup(func() {
		cancel()
		<-done
		_ = rt.Close()
	})
	addr = srv.Addr().String()
	l := connectLocal(t, addr)
	createPostgresFdw(l)
	l.conn.Close()
	return addr
}

const fdwFixtures = "../contrib/postgresfdw/testdata/"

// TestPostgresFdwQuals runs every condition of the deparser's fixtures.
func TestPostgresFdwQuals(t *testing.T) {
	read := func(name string) string {
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	schema := read(fdwFixtures + "schema.sql")
	remote := startRemote(t, localInstallBin(t))
	remote.Exec(t, `CREATE SCHEMA "S 1"; `+strings.NewReplacer("CREATE TABLE ft (", `CREATE TABLE "S 1"."T 1" (`,
		"CREATE TABLE fs (", `CREATE TABLE "S 1"."T 2" (`, " opt int,", ` "Remote Col" int,`).Replace(schema)+read("testdata/postgres_fdw_quals_data.sql"))

	oracle := os.Getenv("GOOPG_PGFDW_ORACLE")
	addr := ""
	if oracle != "" {
		addr = startFdwOracle(t, oracle)
	} else {
		addr = startFdwCluster(t)
	}
	l := connectLocal(t, addr)
	createServer(l, remote.Port(), "s1", ", extensions 'plpgsql'", false)
	schema = strings.NewReplacer("CREATE TABLE ", "CREATE FOREIGN TABLE ", " opt int,", " opt int OPTIONS (column_name 'Remote Col'),",
		"w int);", "w int) SERVER s1 OPTIONS (schema_name 'S 1', table_name 'T 2');",
		"\n);", "\n) SERVER s1 OPTIONS (schema_name 'S 1', table_name 'T 1');").Replace(schema)
	for _, stmt := range strings.SplitAfter(regexp.MustCompile(`(?m)^--.*\n`).ReplaceAllString(schema, ""), ";\n") {
		if strings.TrimSpace(stmt) != "" {
			l.must(stmt)
		}
	}
	if oracle != "" {
		l.must("ALTER EXTENSION plpgsql ADD OPERATOR === (int, int)", `DO $$ DECLARE f regprocedure; BEGIN
			FOR f IN SELECT oid FROM pg_proc WHERE proname LIKE '%\_ext' LOOP EXECUTE 'ALTER EXTENSION plpgsql ADD FUNCTION ' || f; END LOOP; END $$`)
	} else {
		// goopg's ALTER EXTENSION ADD does nothing.
		member := "INSERT INTO pg_depend SELECT %d::oid, oid, 0, 3079::oid, (SELECT oid FROM pg_extension WHERE extname = 'plpgsql'), 0, 'e' FROM %s WHERE %s"
		l.must(fmt.Sprintf(member, 1255, "pg_proc", `proname LIKE '%\_ext'`), fmt.Sprintf(member, 2617, "pg_operator", "oprname = '==='"))
	}
	l.must("SET timezone = 'America/New_York'")

	script := filepath.Join(t.TempDir(), "quals.sql")
	var b strings.Builder
	for _, line := range strings.Split(read(fdwFixtures+"quals.txt"), "\n") {
		if line != "" && line[0] != '#' && !strings.HasPrefix(line, "random()") {
			fmt.Fprintln(&b, `\where`, line)
		}
	}
	if err := os.WriteFile(script, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	steps := runFdwScript(t, l, remote, script)
	const file = "testdata/postgres_fdw_quals.txt"
	if oracle != "" {
		if err := os.WriteFile(file, []byte(formatFdwSteps(steps)), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	compareFdwSteps(t, steps, file, fdwQualsDiffer)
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
		addr = startFdwCluster(t)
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
