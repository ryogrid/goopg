package testport

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/cluster"
	"github.com/goopg/goopg/internal/testutil/pgcluster"
)

// TestPort_PostgresFdwUpstream runs the regression script of
// contrib/postgres_fdw, statement by statement and without leaving any out.
//
//   - loopback: goopg is also the remote server, as in the original test; the
//     answers are compared with the original expected output.
//   - remote: PostgreSQL is the remote server. Statements on the tables below
//     the foreign tables run on both servers (see forRemote). No expected
//     output exists for that, so PostgreSQL runs the same as the local server
//     and its answers are what is expected.
//
// The answers that differ are listed in testdata/fdwupstream/*.diff, each with
// its reasons (fdwUpstreamReasons) and the exact difference. A difference that
// is new, has changed or has gone fails the test. For the entries whose only
// reason is "order" the rows must be the same, in any order. After a look at the changes,
// GOOPG_FDW_UPSTREAM_UPDATE=1 rewrites the lists; new entries get the reason
// "?", which the test does not accept.
func TestPort_PostgresFdwUpstream(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	bin := postgresFdwBin(t, repo)
	contrib := filepath.Join(repo, "postgres/contrib/postgres_fdw")
	script, err := os.ReadFile(filepath.Join(contrib, "sql/postgres_fdw.sql"))
	if err != nil {
		t.Fatal(err)
	}
	expected, err := os.ReadFile(filepath.Join(contrib, "expected/postgres_fdw.out"))
	if err != nil {
		t.Fatal(err)
	}
	steps := splitFdwScript(string(script))
	want, err := splitFdwExpected(string(script), string(expected), steps)
	if err != nil {
		t.Fatal(err)
	}
	// The servers of the script have no host, and the user mappings no user.
	t.Setenv("PGHOST", "127.0.0.1")
	t.Setenv("PGUSER", "postgres")

	t.Run("loopback", func(t *testing.T) {
		port, log := startUpstreamGoopgLog(t, repo)
		s := openFdwPsql(t, bin, port)
		got := make([]string, len(steps))
		for i, st := range steps {
			got[i] = s.run(st.sql)
			waitForClose(st.sql)
			if strings.Contains(st.sql, "closed IS NOT false") && !strings.Contains(got[i], "| t      |") {
				text, _ := os.ReadFile(log)
				for _, line := range strings.Split(string(text), "\n") {
					if strings.Contains(line, "fdw_conn_check") {
						t.Log(line)
					}
				}
				t.Log("the terminated connection is not closed at", time.Now())
			}
		}
		compareFdwUpstream(t, "testdata/fdwupstream/loopback.diff", steps, want, got)
	})
	t.Run("remote", func(t *testing.T) {
		run := func(local string) []string {
			remote := startUpstreamPG(t, bin, "remote")
			l, r := openFdwPsql(t, bin, local), openFdwPsql(t, bin, remote, "lock_timeout=3s")
			remoteOnly := fdwLocalNames(steps)
			got := make([]string, len(steps))
			for i, st := range steps {
				if remoteOnly.forRemote(st.sql) {
					if reply := r.run(st.sql); reply != "" {
						got[i] = "remote server:\n" + reply + "\n"
					}
				}
				got[i] += l.run(strings.ReplaceAll(st.sql, "current_setting('port')", "'"+remote+"'"))
				got[i] = strings.ReplaceAll(got[i], remote, "PORT")
				waitForClose(st.sql)
			}
			return got
		}
		want := run(startUpstreamPG(t, bin, "local"))
		got := run(startUpstreamGoopg(t, repo))
		compareFdwUpstream(t, "testdata/fdwupstream/remote.diff", steps, want, got)
	})
}

func startUpstreamGoopg(t *testing.T, repo string) string {
	port, _ := startUpstreamGoopgLog(t, repo)
	return port
}

func startUpstreamGoopgLog(t *testing.T, repo string) (port, log string) {
	t.Helper()
	c, err := cluster.New("fdwupstream", cluster.Options{RepoRoot: repo, DataDir: filepath.Join(t.TempDir(), "goopg"),
		InitArgs: []string{"-c", "max_prepared_transactions=2", "-c", "autovacuum=off"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Init(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Kill() })
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	_, port, err = net.SplitHostPort(c.ListenAddr())
	if err != nil {
		t.Fatal(err)
	}
	return port, c.LogPath()
}

func startUpstreamPG(t *testing.T, bin, name string) string {
	t.Helper()
	c, err := pgcluster.New(name, pgcluster.Options{BinDir: bin, User: "postgres", DataDir: filepath.Join(t.TempDir(), name),
		ExtraConf: []string{"autovacuum = off", "unix_socket_directories = ''", "max_prepared_transactions = 2", "wal_level = replica"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Kill() })
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	return strconv.Itoa(c.Port())
}

// fdwPsql is a psql session that is given one statement at a time.
type fdwPsql struct {
	t     *testing.T
	in    io.Writer
	lines chan string
	steps int
}

const fdwUpstreamDB = "contrib_regression"

// openFdwPsql makes the database as pg_regress does and connects to it.
func openFdwPsql(t *testing.T, bin, port string, options ...string) *fdwPsql {
	t.Helper()
	psql := []string{filepath.Join(bin, "psql"), "-X", "-q", "-h", "127.0.0.1", "-p", port, "-U", "postgres"}
	setup := []string{"-v", "ON_ERROR_STOP=1", "-d", "postgres", "-c", "CREATE DATABASE " + fdwUpstreamDB + " TEMPLATE template0"}
	for _, set := range []string{"lc_messages TO 'C'", "lc_monetary TO 'C'", "lc_numeric TO 'C'", "lc_time TO 'C'",
		"bytea_output TO 'hex'", "timezone_abbreviations TO 'Default'"} {
		setup = append(setup, "-c", "ALTER DATABASE "+fdwUpstreamDB+" SET "+set)
	}
	if out, err := exec.Command(psql[0], append(psql[1:len(psql):len(psql)], setup...)...).CombinedOutput(); err != nil {
		t.Fatalf("create the database: %v\n%s", err, out)
	}
	return attachFdwPsql(t, bin, port, fdwUpstreamDB, options...)
}

// attachFdwPsql is openFdwPsql for a database that exists.
func attachFdwPsql(t *testing.T, bin, port, db string, options ...string) *fdwPsql {
	t.Helper()
	psql := []string{filepath.Join(bin, "psql"), "-X", "-q", "-h", "127.0.0.1", "-p", port, "-U", "postgres"}
	// Line buffering keeps the results and the messages in order.
	cmd := exec.Command("stdbuf", append(append([]string{"-oL"}, psql...), "-v", "HIDE_TABLEAM=on", "-v", "HIDE_TOAST_COMPRESSION=on", "-d", db)...)
	opts := "-c intervalstyle=postgres_verbose"
	for _, o := range options {
		opts += " -c " + o
	}
	cmd.Env = append(os.Environ(), "PGTZ=America/Los_Angeles", "PGDATESTYLE=Postgres, MDY", "PGOPTIONS="+opts, "LC_ALL=C")
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout, cmd.Stderr = w, w
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	w.Close()
	p := &fdwPsql{t: t, in: in, lines: make(chan string, 1024)}
	go func() {
		defer close(p.lines)
		br := bufio.NewReader(r)
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				return
			}
			p.lines <- strings.TrimSuffix(line, "\n")
		}
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = r.Close()
	})
	return p
}

// run returns what psql writes for one step of the script.
func (p *fdwPsql) run(sql string) string {
	p.t.Helper()
	p.steps++
	mark := fmt.Sprintf("@@@@ %d", p.steps)
	if _, err := io.WriteString(p.in, sql+"\n\\echo '"+mark+"'\n"); err != nil {
		p.t.Fatalf("psql: %v at\n%s", err, sql)
	}
	var reply []string
	limit := time.After(3 * time.Minute)
	for {
		select {
		case line, ok := <-p.lines:
			if !ok {
				p.t.Fatalf("psql ended at\n%s\n%s", sql, strings.Join(reply, "\n"))
			}
			if line == mark {
				return trimFdwReply(reply)
			}
			reply = append(reply, line)
		case <-limit:
			p.t.Fatalf("no answer after 3 minutes to\n%s\n%s", sql, strings.Join(reply, "\n"))
		}
	}
}

func trimFdwReply(lines []string) string {
	return strings.Trim(strings.Join(lines, "\n"), "\n")
}

type fdwUpstreamStep struct {
	line int // where the statement starts in the script
	last int
	sql  string
}

var (
	fdwDollarRE = regexp.MustCompile(`^\$[A-Za-z_]*\$`)
	fdwCopyRE   = regexp.MustCompile(`(?i)^copy .* from stdin`)
)

// splitFdwScript divides the script at the lines that end with a semicolon. A
// COPY has its data with it.
func splitFdwScript(script string) []fdwUpstreamStep {
	var steps []fdwUpstreamStep
	var cur []string
	quote, start, data := "", 0, false
	for i, line := range strings.Split(script, "\n") {
		done := false
		if len(cur) == 0 {
			if s := strings.TrimSpace(line); s == "" || strings.HasPrefix(s, "--") {
				continue
			}
			start = i + 1
			done = strings.HasPrefix(line, `\`)
		}
		cur = append(cur, line)
		if data {
			done = line == `\.`
		} else if !done {
			for rest := line; rest != ""; {
				switch {
				case quote != "":
					_, after, ok := strings.Cut(rest, quote)
					if rest = after; ok {
						quote = ""
					}
					continue
				case strings.HasPrefix(rest, "--"):
					rest = ""
					continue
				case rest[0] == '\'' || rest[0] == '"':
					quote = rest[:1]
				case fdwDollarRE.MatchString(rest):
					quote = fdwDollarRE.FindString(rest)
					rest = rest[len(quote)-1:]
				case rest[0] == ';':
					done = true
				case rest[0] != ' ' && rest[0] != '\t':
					done = false
				}
				rest = rest[1:]
			}
			done = done && quote == ""
			data = done && fdwCopyRE.MatchString(cur[0])
			done = done && !data
		}
		if done {
			steps = append(steps, fdwUpstreamStep{start, i + 1, strings.Join(cur, "\n")})
			cur, data = nil, false
		}
	}
	if cur != nil {
		steps = append(steps, fdwUpstreamStep{start, -1, strings.Join(cur, "\n")})
	}
	return steps
}

// splitFdwExpected finds the answer to every step in the original output, where
// psql has repeated the lines of the script, but not the data of a COPY.
func splitFdwExpected(script, expected string, steps []fdwUpstreamStep) ([]string, error) {
	sql, out := strings.Split(script, "\n"), strings.Split(strings.TrimRight(expected, "\n"), "\n")
	stepAt := map[int]int{}
	data := map[int]bool{}
	for i, st := range steps {
		last := st.last
		if fdwCopyRE.MatchString(st.sql) {
			last = st.line + strings.Count(st.sql, "\n")
			first := true
			for n := st.line; n <= last; n++ {
				data[n] = !first
				first = false
			}
			last = st.line
		}
		stepAt[last] = i
	}
	var want = make([][]string, len(steps))
	at, pos := -1, 0
	for n := 1; n <= len(sql); n++ {
		line := sql[n-1]
		if data[n] || strings.TrimSpace(line) == "" {
			continue
		}
		// What comes before the repeated line belongs to the last statement.
		for ; pos < len(out) && out[pos] != line; pos++ {
			if at < 0 {
				return nil, fmt.Errorf("expected output line %d is before any statement: %s", pos+1, out[pos])
			}
			want[at] = append(want[at], out[pos])
		}
		if pos == len(out) {
			return nil, fmt.Errorf("line %d of the script is not in the expected output: %s", n, line)
		}
		pos++
		if i, ok := stepAt[n]; ok {
			at = i
		}
	}
	want[at] = append(want[at], out[pos:]...)
	replies := make([]string, len(steps))
	for i := range want {
		replies[i] = trimFdwReply(want[i])
	}
	return replies, nil
}

// fdwNames are the relations of the script that only the local server has.
type fdwNames struct{ re *regexp.Regexp }

var (
	fdwLocalNameRE = regexp.MustCompile(`(?i)\bcreate (?:foreign table|(?:or replace )?view|materialized view|server) (?:if not exists )?([\w.]+)`)
	fdwBothRE      = regexp.MustCompile(`(?is)^\s*(create|alter|drop|insert|update|delete|truncate|analyze|vacuum|copy|grant|revoke|select|table|reindex|do)\b`)
	fdwLocalOnlyRE = regexp.MustCompile(`(?i)\b(server|foreign|user mapping|postgres_fdw_\w*connect\w*|pg_stat_get_activity|pg_backend_pid|nextval|current_user)\b|\bfrom pg_|information_schema`)
)

func fdwLocalNames(steps []fdwUpstreamStep) fdwNames {
	names := []string{}
	for _, st := range steps {
		for _, m := range fdwLocalNameRE.FindAllStringSubmatch(st.sql, -1) {
			// A name of one letter is mostly a column.
			if n := regexp.QuoteMeta(strings.ToLower(m[1])); len(n) > 1 && !slices.Contains(names, n) {
				names = append(names, n)
			}
		}
	}
	return fdwNames{regexp.MustCompile(`(?i)\b(` + strings.Join(names, "|") + `)\b`)}
}

// forRemote reports whether the remote server runs the statement as well: the
// definitions of types, functions, roles and plain tables, the changes of plain
// tables, and the queries that look at them. Transactions, settings and
// everything about foreign tables is for the local server alone.
func (f fdwNames) forRemote(sql string) bool {
	if strings.Contains(sql, "pg_terminate_backend") {
		return true
	}
	if strings.HasPrefix(sql, `\set `) {
		return true
	}
	return fdwBothRE.MatchString(sql) && !fdwLocalOnlyRE.MatchString(sql) && !f.re.MatchString(sql)
}

// waitForClose gives the kernel time to deliver the end of a terminated backend's
// connection: under load its loopback queue can lag behind the end of the process,
// which is what pg_terminate_backend waits for. The poll of the next statement, the
// same as PostgreSQL's, then finds the connection open.
func waitForClose(sql string) {
	if strings.Contains(sql, "pg_terminate_backend") {
		time.Sleep(500 * time.Millisecond)
	}
}

// compareFdwUpstream checks the differences against the list in file.
func compareFdwUpstream(t *testing.T, file string, steps []fdwUpstreamStep, want, got []string) {
	t.Helper()
	listed, order, err := readFdwDiffs(file)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	listed, order = renumberFdwDiffs(listed, order, steps)
	update := os.Getenv("GOOPG_FDW_UPSTREAM_UPDATE") != ""
	var b strings.Builder
	statements, lines := 0, 0
	for i, st := range steps {
		have, isListed := listed[st.line]
		delete(listed, st.line)
		if have.reasons == "order" && !update {
			// The order can change from run to run, so none is listed.
			if strings.Contains(strings.ToLower(st.sql), "order by") {
				t.Errorf("line %d asks for an order:\n%s", st.line, st.sql)
			}
			if !sameFdwLines(want[i], got[i]) {
				t.Errorf("line %d differs in more than the order of the rows:\n%s\n%s", st.line, st.sql, strings.Join(fdwLineDiff(want[i], got[i]), "\n"))
			}
			continue
		}
		if got[i] == want[i] {
			if isListed && !update {
				t.Errorf("line %d is listed as different (%s) but it is not:\n%s", st.line, have.reasons, st.sql)
			}
			continue
		}
		statements++
		diff := fdwLineDiff(want[i], got[i])
		for _, l := range diff {
			if l[0] != ' ' {
				lines++
			}
		}
		text := strings.Join(diff, "\n")
		if update {
			if have.reasons == "" {
				have.reasons = "?"
			}
			if have.reasons == "order" && sameFdwLines(want[i], got[i]) {
				fmt.Fprintf(&b, "#### %d %s\n%s\n", st.line, have.reasons, fdwListedSQL(st.sql))
				continue
			}
			fmt.Fprintf(&b, "#### %d %s\n%s\n%s\n", st.line, have.reasons, fdwListedSQL(st.sql), text)
			continue
		}
		switch {
		case !isListed:
			t.Errorf("line %d is not listed as different:\n%s\n%s", st.line, st.sql, text)
		case have.diff != text:
			t.Errorf("line %d differs in another way than listed:\n%s\n--- now\n%s\n--- listed\n%s", st.line, st.sql, text, have.diff)
		}
		for _, r := range strings.Split(have.reasons, ",") {
			if isListed && fdwUpstreamReasons[r] == "" {
				t.Errorf("line %d: no such reason: %q", st.line, r)
			}
		}
	}
	t.Logf("%d of %d statements differ, in %d lines", statements, len(steps), lines)
	if update {
		if err := os.WriteFile(file, []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	for _, line := range order {
		if _, left := listed[line]; left {
			t.Errorf("listed as different but no statement starts there: line %d", line)
		}
	}
}

func sameFdwLines(a, b string) bool {
	x, y := strings.Split(a, "\n"), strings.Split(b, "\n")
	slices.Sort(x)
	slices.Sort(y)
	return slices.Equal(x, y)
}

type fdwListedDiff struct{ reasons, sql, diff string }

func fdwListedSQL(sql string) string { return "# " + strings.ReplaceAll(sql, "\n", "\n# ") }

// readFdwDiffs reads a list: "#### line reasons", the statement as a comment,
// and the difference.
func readFdwDiffs(file string) (map[int]fdwListedDiff, []int, error) {
	text, err := os.ReadFile(file)
	listed := map[int]fdwListedDiff{}
	if err != nil {
		return listed, nil, err
	}
	var order []int
	for _, part := range strings.Split("\n"+strings.TrimSuffix(string(text), "\n"), "\n#### ")[1:] {
		head, body, _ := strings.Cut(part, "\n")
		num, reasons, _ := strings.Cut(head, " ")
		n, err := strconv.Atoi(num)
		if err != nil {
			return listed, nil, fmt.Errorf("%s: %q: %w", file, head, err)
		}
		diff := strings.Split(body, "\n")
		var sql []string
		for len(diff) > 0 && strings.HasPrefix(diff[0], "# ") {
			sql = append(sql, diff[0][2:])
			diff = diff[1:]
		}
		listed[n] = fdwListedDiff{reasons, strings.Join(sql, "\n"), strings.Join(diff, "\n")}
		order = append(order, n)
	}
	return listed, order, nil
}

// renumberFdwDiffs moves the entries to the lines where their statements are
// now, so that a script can grow. The nth of the same statements stays that.
func renumberFdwDiffs(listed map[int]fdwListedDiff, order []int, steps []fdwUpstreamStep) (map[int]fdwListedDiff, []int) {
	at := map[string][]int{}
	for _, st := range steps {
		at[st.sql] = append(at[st.sql], st.line)
	}
	taken := map[int]bool{}
	place := func(sql string, line int) int {
		best := -1
		for _, l := range at[sql] {
			if l == line {
				return l
			}
		}
		for _, l := range at[sql] {
			if !taken[l] && (best < 0 || max(l-line, line-l) < max(best-line, line-best)) {
				best = l
			}
		}
		return best
	}
	moved, lines := map[int]fdwListedDiff{}, []int{}
	for _, line := range order {
		if to := place(listed[line].sql, line); to >= 0 && !taken[to] {
			taken[to] = true
			moved[to], lines = listed[line], append(lines, to)
			continue
		}
		moved[-line], lines = listed[line], append(lines, -line)
	}
	return moved, lines
}

// fdwLineDiff is a line diff with all common lines.
func fdwLineDiff(want, got string) []string {
	a, b := strings.Split(want, "\n"), strings.Split(got, "\n")
	common := make([][]int, len(a)+1)
	for i := range common {
		common[i] = make([]int, len(b)+1)
	}
	for i := len(a) - 1; i >= 0; i-- {
		for j := len(b) - 1; j >= 0; j-- {
			if a[i] == b[j] {
				common[i][j] = common[i+1][j+1] + 1
			} else {
				common[i][j] = max(common[i+1][j], common[i][j+1])
			}
		}
	}
	var out []string
	for i, j := 0, 0; i < len(a) || j < len(b); {
		switch {
		case i < len(a) && j < len(b) && a[i] == b[j]:
			out = append(out, " "+a[i])
			i++
			j++
		case j == len(b) || i < len(a) && common[i+1][j] >= common[i][j+1]:
			out = append(out, "-"+a[i])
			i++
		default:
			out = append(out, "+"+b[j])
			j++
		}
	}
	return out
}

// fdwUpstreamReasons are the reasons that the lists name.
var fdwUpstreamReasons = map[string]string{
	// Answers other than plans.
	"order":      "the same rows in another order, for which the query does not ask",
	"textsearch": "goopg has no text search functions, so to_tsvector is an error or cannot be sent",
	"opclass":    "goopg cannot sort by an operator of a user-defined operator class (0A000)",
	"wholerow":   "goopg fetches a whole row as its columns, so the error names the column",
	"typeschema": "goopg's parse analysis knows a type by its name only and cannot print its schema",
	"typecase":   "goopg folds the name of a type to lower case",
	"cteorder":   "goopg runs a data-modifying WITH to its end before the main statement",
	"activity":   "goopg has no pg_stat_get_activity() in FROM",

	// Lines of plans that say the same in another way.
	"output":  "goopg's nodes pass on the rows of their inputs, so Output lists those columns and not PostgreSQL's target list, with its order, expressions, whole rows and row marks",
	"names":   "goopg names a column of a subquery or an inherited table, a parameter or an implicit cast differently in a condition or key",
	"rtindex": "the numbers in r1 and s1 follow goopg's range table",
	"catalog": "goopg shows a scan of a system catalog that it makes up in memory as Result",
	"result":  "goopg puts a Result or its target list above an Append and not into the members",

	// Remote SQL.
	"columns":     "goopg fetches the columns in the order of the tables, sometimes one that is computed or not needed, and a whole row as its columns",
	"equivalence": "goopg writes a join clause with another column that is equal, or one more that follows from the others",
	"rowmark":     "goopg does not fetch the ctid of tables that are neither changed nor locked",
	"custom":      "goopg plans a prepared statement for its values each time",

	// Plans of another shape with the same result.
	"join":          "goopg chooses another join order or method, or joins a subquery, semijoin or cross join locally",
	"sort":          "goopg sorts elsewhere: it does not push the order of a join of subqueries or with HAVING, sends a sort key more, or takes the order of a scan where PostgreSQL sorts",
	"param":         "goopg has no parameter of an outer relation in a foreign join or below an outer join, and so no Memoize there",
	"group":         "goopg's costs prefer sorted grouping where PostgreSQL's prefer hashing, or the other way",
	"aggregate":     "goopg does not push ordered-set and VARIADIC aggregates or expressions over aggregates; it pushes the parts",
	"limit":         "goopg does not push LIMIT over this semijoin",
	"lock":          "goopg locks the rows of a local table below the join",
	"epq":           "goopg has no local join plan below a foreign join for rechecks in UPDATE and DELETE, nor where the foreign join answers the whole locking query (design 06 §7)",
	"subquery":      "goopg shows no Subquery Scan here, or does not pull up a subquery below an outer join",
	"dmljoin":       "goopg does not send a DELETE whose USING has an outer join as one statement",
	"cte":           "goopg shows a data-modifying WITH as a node of its own",
	"inherit":       "goopg plans an UPDATE or DELETE of an inheritance tree for every member, and PostgreSQL one join with an Append",
	"partitionwise": "goopg has no partitionwise aggregation",

	// Partitioned tables (TestPort_PostgresFdwSharding).
	"single":    "goopg plans the only partition that is left like a plain foreign table, so it also sends the LIMIT or the aggregate; PostgreSQL's upper relations belong to the parent",
	"prune":     "goopg prunes with a function of constants when the execution starts, and does not prune a generic UPDATE",
	"initplan":  "goopg shows an InitPlan at the first node that uses it, and sends max() where PostgreSQL reads the last row in order",
	"async":     "goopg's scans below an UPDATE or DELETE are not asynchronous",
	"estimate":  "goopg as the remote server estimates other costs with use_remote_estimate, so PostgreSQL chooses another plan",
	"traffic":   "the same statements arrive at the shard in another order",
}
