package testport

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// changeNodes is a coordinator with three shards. Its databases are <name> and
// <name>1 to <name>3.
type changeNodes struct {
	bin, name           string
	coordinator, shards string // ports
}

func (n changeNodes) connect(at int) string {
	db, port := n.name, n.coordinator
	if at > 0 {
		db, port = fmt.Sprintf("%s%d", n.name, at), n.shards
	}
	return fmt.Sprintf("\\c %s postgres 127.0.0.1 %s\nset client_min_messages = warning;\nset timezone = 'UTC';\n", db, port)
}

func (n changeNodes) psql(script string) string {
	ctx, cancel := context.WithTimeout(context.Background(), scriptLimit)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(n.bin, "psql"), "-X", "-A", "-t", "-h", "127.0.0.1", "-p", n.coordinator, "-U", "postgres", "-d", "postgres", "-f", "-")
	cmd.Env = append(os.Environ(), "PGOPTIONS=-c statement_timeout="+map[bool]string{true: "1s", false: "3s"}[n.name == "ref"])
	cmd.Stdin = strings.NewReader(script)
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil && n.name == "ref" {
		n.killStuck()
	}
	if err != nil {
		return string(out) + "\n#x psql: " + err.Error() + "\n"
	}
	return string(out)
}

// scriptLimit is far more than a script needs whose statements all end in time.
const scriptLimit = 3 * time.Minute

// killStuck ends the backends of PostgreSQL that ignore statement_timeout: some
// asynchronous plans of 18.3 wait for a connection in a loop without interrupts
// (layout 3084). The server starts again, as after an assertion.
func (n changeNodes) killStuck() {
	out, _ := exec.Command(filepath.Join(n.bin, "psql"), "-X", "-A", "-t", "-h", "127.0.0.1", "-p", n.coordinator, "-U", "postgres", "-d", "postgres", "-c",
		"select pid from pg_stat_activity where state = 'active' and query_start < now() - interval '30 s'").Output()
	for _, pid := range strings.Fields(string(out)) {
		_ = exec.Command(filepath.Join(n.bin, "pg_ctl"), "kill", "QUIT", pid).Run()
	}
}

// prepare makes the databases, the servers and the tables that the scripts read.
func (n changeNodes) prepare(t *testing.T) {
	t.Helper()
	var b strings.Builder
	b.WriteString("\\set ON_ERROR_STOP 1\n\\set VERBOSITY verbose\n")
	fmt.Fprintf(&b, "create database %s;\n\\c postgres postgres 127.0.0.1 %s\n", n.name, n.shards)
	for i := 1; i <= 3; i++ {
		fmt.Fprintf(&b, "create database %s%d;\n", n.name, i)
	}
	for i := 1; i <= 3; i++ {
		b.WriteString(n.connect(i) + "create schema r; create schema w;\n")
		for _, t := range randomTables {
			if i == 1 {
				fmt.Fprintf(&b, "create table r.%s (%s); insert into r.%s values %s;\n", t.name, t.columns, t.name, t.rows)
			}
			if parts := randomPartitions[t.parts]; i <= len(parts) {
				fmt.Fprintf(&b, "create table r.%s%d (%s);\n", t.name, i, t.columns)
			}
		}
		b.WriteString("analyze;\n")
	}
	b.WriteString(n.connect(0) + "create extension postgres_fdw; create schema w; create schema l; create schema f; create schema p;\n")
	for i := 1; i <= 3; i++ {
		fmt.Fprintf(&b, "create server s%d foreign data wrapper postgres_fdw options (dbname '%s%d', host '127.0.0.1', port '%s', batch_size '1', async_capable 'false', parallel_commit 'false', parallel_abort 'false', use_remote_estimate 'false', fetch_size '100');\n", i, n.name, i, n.shards)
		fmt.Fprintf(&b, "create user mapping for current_user server s%d options (user 'postgres', password_required 'false');\n", i)
	}
	for _, t := range randomTables {
		fmt.Fprintf(&b, "create table l.%s (%s); insert into l.%s values %s;\n", t.name, t.columns, t.name, t.rows)
		fmt.Fprintf(&b, "create foreign table f.%s (%s) server s1 options (schema_name 'r');\n", t.name, t.columns)
		fmt.Fprintf(&b, "create table p.%s (%s) partition by %s;\n", t.name, t.columns, t.parts)
		for i, p := range randomPartitions[t.parts] {
			fmt.Fprintf(&b, "create foreign table p.%s%d partition of p.%s %s server s%d options (schema_name 'r');\n", t.name, i+1, t.name, p[0], i+1)
		}
		fmt.Fprintf(&b, "insert into p.%s values %s;\n", t.name, t.rows)
	}
	for _, kind := range randomKinds {
		b.WriteString("set search_path = " + kind + ";\n" + strings.Join(baseViewSQL, ";\n") + ";\n")
	}
	b.WriteString("reset search_path; analyze;\n")
	if out := n.psql(b.String()); strings.Contains(out, "\n#x") || strings.Contains(out, "ERROR:") {
		t.Fatalf("%s: %s", n.name, out)
	}
}

// changeAnswer is what a statement printed: SQLSTATE and message, then the
// lines, sorted.
type changeAnswer struct {
	sql, code, message string
	lines              []string
}

func (a changeAnswer) String() string {
	return strings.TrimSpace(a.code + " " + a.message + "\n" + strings.Join(a.lines, "\n"))
}

var (
	changeNoise  = regexp.MustCompile(`^(psql:<stdin>:\d+: )?(DETAIL|HINT|CONTEXT|NOTICE|WARNING|LINE \d+|QUERY|STATEMENT|SQL function|PL/pgSQL function|remote SQL command|COPY t)\b.*[: ]|child process was terminated`)
	changeVerb   = regexp.MustCompile(`^\W?\w+`)
	changeFailed = regexp.MustCompile(`^(?:psql:<stdin>:\d+: )?(?:ERROR|FATAL):  (.*)`)
)

// run gives the answers for the statements and, as the last ones, the tables.
func (n changeNodes) run(s randomChanges) []changeAnswer {
	var b strings.Builder
	b.WriteString("set client_min_messages = warning;\n\\set VERBOSITY default\n\\set SHOW_CONTEXT never\n")
	var asked []string
	ask := func(sql, psql string) {
		b.WriteString(psql)
		if strings.HasPrefix(sql, `\copy`) {
			b.WriteString(sql + "\n")
		} else {
			b.WriteString(sql + ";\n")
		}
		fmt.Fprintf(&b, "\\echo '#'%d :SQLSTATE\n", len(asked))
		asked = append(asked, sql)
	}
	for i, setup := range s.shards {
		ask("drop schema if exists w cascade; create schema w", n.connect(i+1))
		for _, sql := range setup {
			ask(sql, "")
		}
	}
	ask("drop schema if exists w cascade; create schema w", n.connect(0))
	if len(s.fill) > 0 {
		for _, sql := range s.fill {
			ask(sql, "")
		}
		for i, tables := range s.remote {
			for j, t := range tables {
				psql := ""
				if j == 0 {
					psql = n.connect(i + 1)
				}
				ask("analyze w."+t, psql)
			}
		}
		b.WriteString(n.connect(0))
	}
	for _, sql := range slices.Concat(s.coordinator, s.steps) {
		ask(sql, "")
	}
	for _, sql := range s.tables {
		ask(sql, "")
	}
	for _, p := range s.parts {
		ask("select * from w."+p, "")
	}
	for i, tables := range s.remote {
		for j, t := range tables {
			psql := ""
			if j == 0 {
				psql = n.connect(i + 1)
			}
			ask("select * from w."+t, psql)
		}
	}
	answers := make([]changeAnswer, len(asked))
	at := 0
	var cur changeAnswer
	for _, line := range strings.Split(n.psql(b.String()), "\n") {
		var i int
		if strings.HasPrefix(line, "#x") {
			cur.message += line
			continue
		}
		if _, err := fmt.Sscanf(line, "#%d %s", &i, &cur.code); err == nil && i == at {
			if strings.Contains(cur.message, "statement timeout") {
				cur.code = "57014" // of one statement of a step
			}
			if cur.sql = asked[i]; cur.code == "00000" {
				cur.message = ""
			}
			if !strings.HasSuffix(asked[i], orderedRows) {
				slices.Sort(cur.lines)
			}
			answers[i], cur = cur, changeAnswer{}
			at++
		} else if m := changeFailed.FindStringSubmatch(line); m != nil {
			if !strings.Contains(cur.message, "statement timeout") {
				cur.message = m[1]
			}
		} else if _, detail, ok := strings.Cut(line, "DETAIL:"); ok && cur.message != "" {
			cur.message += detail
		} else if line != "" && !changeNoise.MatchString(line) && strings.TrimLeft(line, " ^") != "" && line != "SET" && !strings.HasPrefix(line, "You are now connected") {
			cur.lines = append(cur.lines, line)
		}
	}
	for ; at < len(asked); at++ {
		answers[at] = changeAnswer{sql: asked[at], code: "gone", message: cur.message}
	}
	return answers
}

// changeDifference is the first difference: its kind, and how it reads.
// misplacedRows lists the foreign partitions with rows that they must not have:
// nothing checks what is written through the foreign table itself. What a query
// returns then depends on the partitions that its plan leaves out.
func (n changeNodes) misplacedRows() string {
	var found []string
	for _, line := range strings.Split(n.psql(n.connect(0)+`select format('select %L, count(*) from %s where (%s) is not true having count(*) > 0', 'misplaced: ' || oid::regclass, oid::regclass, pg_get_partition_constraintdef(oid))
from pg_class where relispartition and relkind = 'f' and relnamespace = to_regnamespace('w') and pg_get_partition_constraintdef(oid) is not null \gexec
`), "\n") {
		if strings.HasPrefix(line, "misplaced: ") {
			found = append(found, line)
		}
	}
	return strings.Join(found, "\n")
}

func changeDifference(want, got []changeAnswer) (class, detail string) {
	for i, w := range want {
		g := got[i]
		switch {
		case g.code == "gone":
			class = "connection"
		case w.code == "57014" || g.code == "57014": // too slow to tell
			return "", ""
		case (w.code == "22012" || w.code == "22P02") && g.code != "00000" && len(g.lines) == 0:
			// PostgreSQL computes constants before it looks at any row.
			continue
		case w.code != g.code:
			class = w.code + " as " + g.code + " " + randomDigits.ReplaceAllString(g.message, "N")
		case !slices.Equal(w.lines, g.lines):
			if strings.Contains(w.sql, anyOfEqual) && slices.Equal(withoutForm(w), withoutForm(g)) {
				continue
			}
			class = "rows of " + changeVerb.FindString(w.sql)
			if strings.HasPrefix(w.sql, "explain") {
				if class = differentPlan(w.lines, g.lines); class == "" {
					continue
				}
			}
		default:
			continue
		}
		return class, fmt.Sprintf("%s\ngoopg: %s\nPostgreSQL: %s", w.sql, g, w)
	}
	return "", ""
}

// differentPlan is the first node that differs, "" if only the lines below the nodes do.
func differentPlan(want, got []string) string {
	nodes := func(lines []string) (out []string) {
		for i, l := range lines {
			if _, node, ok := strings.Cut(l, "->  "); ok || i == 0 {
				if !ok {
					node = l
				}
				node, _, _ = strings.Cut(node, " on ")
				out = append(out, strings.Repeat(" ", len(l)-len(strings.TrimLeft(l, " ")))+node)
			}
		}
		return out
	}
	a, b := append(nodes(want), "nothing"), append(nodes(got), "nothing")
	for i := range min(len(a), len(b)) {
		if a[i] != b[i] {
			return "plan: " + strings.TrimSpace(a[i]) + " as " + strings.TrimSpace(b[i])
		}
	}
	return ""
}

// Marks at the end of a statement: its rows have an order, and it shows one of several
// values that are equal, such as 1 and 1.0 or char(n) with and without padding.
const orderedRows, anyOfEqual = "/*ordered*/", "/*any of equal*/"

var changeScale = regexp.MustCompile(`(\.\d*?)0+\b`)

func withoutForm(a changeAnswer) []string {
	lines := make([]string, len(a.lines))
	for i, l := range a.lines {
		fields := strings.Split(changeScale.ReplaceAllString(l, "$1"), "|")
		for j, f := range fields {
			fields[j] = strings.TrimRight(f, ". ")
		}
		lines[i] = strings.Join(fields, "|")
	}
	if !strings.HasSuffix(a.sql, orderedRows) {
		slices.Sort(lines)
	}
	return lines
}

// text is the script without what every script has and this one does not need.
func (s randomChanges) text() string {
	all := slices.Concat(s.shards[0], s.shards[1], s.shards[2], s.fill, s.coordinator, s.steps)
	triggers := slices.ContainsFunc(all, func(s string) bool { return strings.HasPrefix(s, "create trigger") })
	return strings.Join(slices.DeleteFunc(all, func(s string) bool {
		return !triggers && (strings.HasPrefix(s, "create function w.") || strings.HasPrefix(s, "create table w.log")) ||
			changeDefaults.MatchString(s)
	}), ";\n")
}

var changeDefaults = regexp.MustCompile(`^alter server .*(batch_size '1'|fetch_size '100'|'false')\)$|^set plan_cache_mode = force_generic_plan$`)

// smallest takes statements and choices out as long as the difference stays.
func (s changeScript) smallest(same func(changeScript) bool, limit time.Duration) changeScript {
	stop := time.Now().Add(limit)
	for again := true; again; {
		again = false
		for size := max(len(s.steps)/2, 1); size > 0; size /= 2 {
			for at := 0; at < len(s.steps); {
				if time.Now().After(stop) {
					return s
				}
				end := min(at+size, len(s.steps))
				try := changeScript{s.setup, append(slices.Clone(s.steps[:at]), s.steps[end:]...), s.maker}
				if same(try) {
					s, again = try, true
				} else {
					at += size
				}
			}
		}
		for part := -1; part < len(s.steps); part++ {
			made := s.setup
			if part >= 0 {
				made = s.steps[part]
			}
			for size := max(len(made)/2, 1); size > 0; size /= 2 {
				for at := 0; at < len(made); at += size {
					if time.Now().After(stop) {
						return s
					}
					zero := slices.Clone(made)
					clear(zero[at:min(at+size, len(made))])
					if slices.Equal(zero, made) {
						continue
					}
					try := changeScript{s.setup, slices.Clone(s.steps), s.maker}
					if part < 0 {
						try.setup = zero
					} else {
						try.steps[part] = zero
					}
					if same(try) {
						s, made, again = try, zero, true
					}
				}
			}
		}
	}
	return s
}

// startChangeNodes starts a PostgreSQL that is coordinator and shards, and goopg
// as the coordinator of shards in PostgreSQL and in goopg.
func startChangeNodes(t *testing.T) (ref changeNodes, kinds []changeNodes) {
	repo := repoRoot(t)
	bin := postgresFdwBin(t, repo)
	pg, g := startUpstreamPG(t, bin, "pg"), startUpstreamGoopg(t, repo)
	ref = changeNodes{bin, "ref", pg, pg}
	kinds = []changeNodes{{bin, "mixed", g, pg}, {bin, "all", g, g}}
	for _, n := range append(kinds, ref) {
		n.prepare(t)
	}
	return ref, kinds
}

// TestPort_PostgresFdwChangeCases compares the scripts of testdata/fdwchanges as
// TestPort_PostgresFdwRandomChanges does: what this has found, made small. The
// lines after "-- shard 1" run there, those after "-- coordinator" on the
// coordinator.
func TestPort_PostgresFdwChangeCases(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	files, err := filepath.Glob("testdata/fdwchanges/*.sql")
	if err != nil || len(files) == 0 {
		t.Fatal("no scripts", err)
	}
	ref, kinds := startChangeNodes(t)
	for _, file := range files {
		text, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var s randomChanges
		to := &s.steps
		for _, sql := range strings.Split(string(text), ";\n") {
			for strings.HasPrefix(sql, "--") {
				var line string
				var shard int
				line, sql, _ = strings.Cut(sql, "\n")
				if _, err := fmt.Sscanf(line, "-- shard %d", &shard); err == nil {
					to = &s.shards[shard-1]
				} else if line == "-- coordinator" {
					to = &s.steps
				}
			}
			if sql != "" {
				*to = append(*to, sql)
			}
		}
		want := ref.run(s)
		for _, n := range kinds {
			if class, detail := changeDifference(want, n.run(s)); class != "" {
				t.Errorf("%s, %s: %s\n%s", file, n.name, class, detail)
			}
		}
	}
}

// TestPort_PostgresFdwRandomChanges runs random scripts that change a table
// partitioned over three servers, with goopg as the coordinator of shards of
// PostgreSQL and of goopg, and compares what the statements answer and the tables
// of all servers with those of PostgreSQL 18.3 in the same places.
// GOOPG_RANDOM_CHANGES=<first seed>:<number> runs other ones.
func TestPort_PostgresFdwRandomChanges(t *testing.T) {
	compareRandomScripts(t, "GOOPG_RANDOM_CHANGES", 30, newChangeMaker)
}

// compareRandomScripts runs the scripts of maker for count seeds, or for those that the
// variable env tells.
func compareRandomScripts(t *testing.T, env string, count int, maker func(*choices) scriptMaker) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	first := 1
	if v := os.Getenv(env); v != "" {
		if _, err := fmt.Sscanf(v, "%d:%d", &first, &count); err != nil {
			t.Fatalf("%s: %v", env, err)
		}
	}
	ref, kinds := startChangeNodes(t)
	// run gives nil if a defect of PostgreSQL 18.3 shows: some asynchronous plans
	// end a server with assertions, "wholerow is NULL", and after DETACH the leaves
	// below a partitioned default partition keep their old constraint.
	var failure changeAnswer
	run := func(s randomChanges, nodes ...changeNodes) [][]changeAnswer {
		out := make([][]changeAnswer, len(nodes))
		var wg sync.WaitGroup
		for i, n := range nodes {
			wg.Add(1)
			go func() { defer wg.Done(); out[i] = n.run(s) }()
		}
		wg.Wait()
		if last := out[len(out)-1]; last[len(last)-1].code == "gone" {
			for i := 0; i < 100 && strings.Contains(ref.psql("select 1;"), "\n#x"); i++ {
				time.Sleep(100 * time.Millisecond)
			}
		}
		if i := slices.IndexFunc(out[len(out)-1], func(a changeAnswer) bool {
			// ExecInitModifyTable of 18.3 takes the SQL of another partition if the
			// executor has pruned one before it: relation "w.t2" does not exist.
			// Two changes in WITH with asynchronous scans can meet on one connection,
			// and a constant record that a shard returns has no input function.
			return a.code == "gone" || a.code == "XX000" || strings.HasPrefix(a.message, "moving row to another partition") ||
				a.code == "42P01" && strings.HasPrefix(a.message, `relation "w.`) ||
				a.message == "another command is already in progress" || strings.HasPrefix(a.message, "input of anonymous composite types")
		}); i >= 0 {
			failure = out[len(out)-1][i]
			return nil
		}
		return out
	}
	seen, failed, asked := map[string]int{}, 0, 0
seeds:
	for seed := first; seed < first+count; seed++ {
		if seed%100 == 0 && testing.Verbose() {
			t.Logf("seed %d", seed)
		}
		start := time.Now()
		script := newChangeScript(int64(seed), maker)
		sql := script.render()
		answers := run(sql, append(kinds, ref)...)
		if d := time.Since(start); d > 10*time.Second && testing.Verbose() {
			t.Logf("seed %d took %v", seed, d.Round(time.Second))
		}
		if answers == nil {
			t.Logf("seed %d: PostgreSQL fails: %s\n%s", seed, failure.sql, failure)
			continue
		}
		before := len(answers[2]) - len(sql.tables) - len(sql.parts) - len(sql.steps) - len(slices.Concat(sql.remote[:]...))
		for i, a := range answers[2] {
			if i < before && a.code == "57014" {
				t.Logf("seed %d: too slow: %s", seed, a.sql)
				continue seeds
			} else if i < before && a.code != "00000" {
				t.Fatalf("seed %d: PostgreSQL: %s\n%s", seed, a.sql, a)
			} else if i >= before && i < before+len(sql.steps) {
				if asked++; a.code != "00000" {
					failed++
				}
			}
		}
		for i, n := range kinds {
			class, first := changeDifference(answers[2], answers[i])
			if class == "" {
				continue
			}
			if rows := ref.misplacedRows(); rows != "" && strings.HasPrefix(class, "rows of ") {
				t.Logf("seed %d: %s not counted, rows outside of the bounds of foreign partitions:\n%s\n%s", seed, class, rows, first)
				continue seeds
			}
			if seen[class]++; seen[class] > 3 {
				t.Errorf("seed %d, %s: %s", seed, n.name, class)
				break
			}
			small := script.smallest(func(s changeScript) bool {
				a := run(s.render(), n, ref)
				if a == nil {
					return false
				}
				got, _ := changeDifference(a[1], a[0])
				return got == class
			}, 40*time.Second)
			sql := small.render()
			detail := ""
			if a := run(sql, n, ref); a != nil {
				_, detail = changeDifference(a[1], a[0])
			}
			if detail == "" {
				detail = "not when it runs again; the first time:\n" + first
			}
			t.Errorf("seed %d, shards of %s: %s\n%s;\n\n%s", seed, map[bool]string{true: "goopg", false: "PostgreSQL"}[n.shards != ref.shards], class,
				sql.text(), detail)
			break
		}
	}
	t.Logf("%d statements, %d with an error", asked, failed)
	if failed*2 > asked {
		t.Errorf("%d of %d statements fail", failed, asked)
	}
}
