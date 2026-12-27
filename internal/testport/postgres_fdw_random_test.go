package testport

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lib/pq"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

type randomTable struct{ name, columns, rows, parts string }

// randomTableSet is what a test of random statements works on.
type randomTableSet struct {
	before    []string // on both servers, for the tables
	path      string   // more of search_path
	tables    []randomTable
	views     []string
	statement func(*choices) (stmts, settings []string)
}

// The tables of TestPort_PostgresFdwRandomQueries: with NULLs and duplicates.
// Only id is unique.
var randomTables = []randomTable{
	{"a", "id int, k int, v int, s text",
		"(1,0,1,'a'),(2,1,null,'b'),(3,1,2,null),(4,2,2,'c'),(5,null,3,'a'),(6,3,null,null),(7,3,3,'ab'),(8,4,0,''),(9,null,null,'b'),(10,2,2,'c')",
		"list (k)"},
	{"b", "id int, k int, w int, s text",
		"(1,1,4,'a'),(2,1,4,'a'),(3,2,null,'b'),(4,null,1,null),(5,4,0,'c'),(6,5,2,'ab'),(7,2,3,'x'),(12,0,null,'')",
		"list (k)"},
	{"c", "id int, k int, v int",
		"(1,1,1),(2,null,2),(3,3,null),(4,3,1),(5,1,5),(11,0,0)",
		"range (id)"},
	{"d", "k int, n numeric, s text",
		"(1,1,'a'),(1,1,'a'),(2,null,'b'),(null,2,null),(3,3,'c'),(3,0,'c')",
		"list (k)"},
}

// randomPartitions are the bounds of a partition and which rows it has.
var randomPartitions = map[string][][2]string{
	"list (k)":   {{"for values in (0, 1)", "k in (0, 1)"}, {"for values in (2, 3)", "k in (2, 3)"}, {"default", "k is null or k > 3"}},
	"list (m)":   {{"for values in ('zz', 'mm')", "m in ('zz'::mood, 'mm'::mood)"}, {"for values in ('aa', null)", "m is null or m = 'aa'::mood"}, {"default", "m = 'b c'::mood"}},
	"range (id)": {{"for values from (minvalue) to (4)", "id < 4"}, {"for values from (4) to (maxvalue)", "id >= 4"}},
}

// randomKinds are the schemas of goopg: local tables, foreign tables, and
// partitioned tables whose partitions are foreign tables. The foreign tables are
// those of the reference server, whose schema l has the tables of the reference.
var randomKinds = []string{"l", "f", "p"}

// randomParallel are the settings for schema q of the random queries, which has
// partitioned tables of goopg itself: they make parallel plans as cheap as possible.
var randomParallel = []string{"set local parallel_setup_cost = 0", "set local parallel_tuple_cost = 0", "set local min_parallel_table_scan_size = 0",
	"set local min_parallel_index_scan_size = 0", "set local max_parallel_workers_per_gather = 2"}

func randomKindSettings(kind string, settings []string) []string {
	if kind == "q" {
		return slices.Concat(randomParallel, settings)
	}
	return settings
}

// randomSetup has the statements for the reference server ref and for goopg, g,
// which can be the same.
func randomSetup(ref, g *tapnode.Node, set randomTableSet) (onRef, onGoopg []string) {
	onRef = []string{"create schema l", "create schema r"}
	onGoopg = []string{"create extension postgres_fdw",
		fmt.Sprintf("create server remote foreign data wrapper postgres_fdw options (dbname 'postgres', host '%s', port '%s')", ref.Host(), ref.Port()),
		fmt.Sprintf("create user mapping for current_user server remote options (user '%s', password_required 'false')", ref.User()),
		"create schema f", "create schema p", "create schema q"}
	onRef = append(slices.Clone(set.before), onRef...)
	local := []*[]string{&onRef}
	if ref != g {
		onGoopg = append(slices.Clone(set.before), append(onGoopg, "create schema l")...)
		local = append(local, &onGoopg)
	}
	for _, t := range set.tables {
		for _, l := range local {
			*l = append(*l, "create table l."+t.name+" ("+t.columns+")", "insert into l."+t.name+" values "+t.rows, "analyze l."+t.name)
		}
		onGoopg = append(onGoopg,
			"create foreign table f."+t.name+" ("+t.columns+") server remote options (schema_name 'l', table_name '"+t.name+"', use_remote_estimate 'true')",
			"create table p."+t.name+" ("+t.columns+") partition by "+t.parts,
			"create table q."+t.name+" ("+t.columns+") partition by "+t.parts)
		for i, p := range randomPartitions[t.parts] {
			part := fmt.Sprintf("%s%d", t.name, i+1)
			onRef = append(onRef, fmt.Sprintf("create table r.%s as select * from l.%s where %s", part, t.name, p[1]), "analyze r."+part)
			onGoopg = append(onGoopg, fmt.Sprintf("create foreign table p.%s partition of p.%s %s server remote options (schema_name 'r', table_name '%s')", part, t.name, p[0], part),
				fmt.Sprintf("create table q.%s partition of q.%s %s", part, t.name, p[0]))
		}
		onGoopg = append(onGoopg, "insert into q."+t.name+" values "+t.rows, "analyze q."+t.name)
	}
	views := func(schema string) []string {
		return append([]string{"set search_path = " + schema + set.path}, set.views...)
	}
	onRef = append(onRef, views("l")...)
	for _, kind := range append(slices.Clone(randomKinds), "q") {
		if kind == "l" && ref == g {
			continue
		}
		onGoopg = append(onGoopg, views(kind)...)
	}
	return append(onRef, "reset search_path"), append(onGoopg, "reset search_path")
}

// randomAnswer has the rows of each statement, sorted, or the SQLSTATE of the
// error.
type randomAnswer struct {
	rows, code, message string
}

func randomRun(conn *sql.Conn, schema string, stmts, settings []string) (a randomAnswer, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	if _, err := conn.ExecContext(ctx, "begin"); err != nil {
		return a, err
	}
	defer func() {
		if _, e := conn.ExecContext(ctx, "rollback"); e != nil && err == nil {
			err = e
		}
	}()
	fail := func(e error) (randomAnswer, error) {
		var pe *pq.Error
		if errors.As(e, &pe) {
			return randomAnswer{code: string(pe.Code), message: pe.Message}, nil
		}
		return a, e
	}
	for _, s := range append([]string{"set local search_path = " + schema, "set local statement_timeout = '20s'", "set local timezone = 'America/New_York'"}, settings...) {
		if _, err := conn.ExecContext(ctx, s); err != nil {
			return fail(err)
		}
	}
	var out strings.Builder
	for _, s := range stmts {
		rows, err := conn.QueryContext(ctx, s)
		if err != nil {
			return fail(err)
		}
		var lines []string
		cols, _ := rows.Columns()
		for rows.Next() {
			vals := make([]any, len(cols))
			for i := range vals {
				vals[i] = new(any)
			}
			if err := rows.Scan(vals...); err != nil {
				rows.Close()
				return a, err
			}
			line := make([]string, len(vals))
			for i, v := range vals {
				switch x := (*v.(*any)).(type) {
				case nil:
					line[i] = "NULL"
				case []byte:
					line[i] = string(x)
				default:
					line[i] = fmt.Sprint(x)
				}
			}
			lines = append(lines, strings.Join(line, "|"))
		}
		if err := rows.Err(); err != nil {
			return fail(err)
		}
		slices.Sort(lines)
		fmt.Fprintf(&out, "%s\n(%d rows)\n", strings.Join(lines, "\n"), len(lines))
	}
	return randomAnswer{rows: out.String()}, nil
}

// randomRunner compares statements.
type randomRunner struct {
	randomTableSet
	t      *testing.T
	gDB    *sql.DB
	ref, g *sql.Conn
	name   string // of the reference
}

var randomDigits = regexp.MustCompile(`"[^"]*"|[0-9]+`)

// difference says how the answer for one kind of tables is not that of the
// reference: "" if they agree or if the reference refuses the statement as well.
func (r *randomRunner) difference(kind string, stmts, settings []string) (class, detail string) {
	want, err := randomRun(r.ref, "l"+r.path, stmts, nil)
	if err != nil {
		r.t.Fatalf("%s: %v\n%s", r.name, err, strings.Join(stmts, ";\n"))
	}
	got, err := randomRun(r.g, kind+r.path, stmts, randomKindSettings(kind, settings))
	if err != nil {
		r.g.Close()
		if r.g, err = r.gDB.Conn(context.Background()); err != nil {
			r.t.Fatalf("goopg is gone: %v\n%s", err, strings.Join(stmts, ";\n"))
		}
		return "connection", "the connection was closed"
	}
	switch {
	case want.code == "57014": // too slow to tell
		return "", ""
	case got.code != "" && want.code == "":
		return "error " + got.code + " " + randomDigits.ReplaceAllString(got.message, "N"), "ERROR: " + got.code + " " + got.message
	case got.code == "" && want.code != "":
		return "accepted " + want.code, r.name + ": " + want.code + " " + want.message
	case want.rows != got.rows:
		return "rows", "goopg:\n" + got.rows + r.name + ":\n" + want.rows
	}
	return "", ""
}

// plan is goopg's plan of the last statement, or "".
func (r *randomRunner) plan(kind string, stmts, settings []string) string {
	ctx := context.Background()
	defer r.g.ExecContext(ctx, "rollback")
	for _, s := range slices.Concat([]string{"begin", "set local search_path = " + kind + r.path}, randomKindSettings(kind, settings), stmts[:len(stmts)-1]) {
		if _, err := r.g.ExecContext(ctx, s); err != nil {
			return ""
		}
	}
	rows, err := r.g.QueryContext(ctx, "explain (verbose, costs off) "+stmts[len(stmts)-1])
	if err != nil {
		return ""
	}
	defer rows.Close()
	out, line := "", ""
	for rows.Next() && rows.Scan(&line) == nil {
		out += line + "\n"
	}
	return out
}

var (
	remoteUpdate    = regexp.MustCompile(`Remote SQL: UPDATE `)
	remoteParamScan = regexp.MustCompile(`Remote SQL: SELECT .*\$\d.* FOR UPDATE`)
)

// readsOwnUpdate reports whether a statement updates foreign tables that the inner
// side of a nested loop reads with a parameter. Each scan is a new cursor on the
// remote server, which sees the rows that the statement has updated already, so a
// row can come twice. The original postgres_fdw returns the same rows with that
// plan; local tables do not.
func (r *randomRunner) readsOwnUpdate(kind string, stmts, settings []string) bool {
	for i := range stmts {
		plan := r.plan(kind, stmts[:i+1], settings)
		if remoteUpdate.MatchString(plan) && remoteParamScan.MatchString(plan) {
			return true
		}
	}
	return false
}

// smallest takes parts out of a statement as long as the difference stays.
func (r *randomRunner) smallest(kind, class string, made []int) []int {
	stop := time.Now().Add(30 * time.Second)
	try := func(replay []int) ([]int, bool) {
		c := &choices{replay: replay}
		stmts, settings := r.statement(c)
		if len(c.made) > len(made) && !slices.Contains(replay, 0) {
			return nil, false
		}
		got, _ := r.difference(kind, stmts, settings)
		return c.made, got == class
	}
	for again := true; again && time.Now().Before(stop); {
		again = false
		for size := max(len(made)/2, 1); size > 0; size /= 2 {
			for at := 0; at < len(made) && time.Now().Before(stop); {
				end := min(at+size, len(made))
				cut := append(slices.Clone(made[:at]), made[end:]...)
				zero := slices.Clone(made)
				clear(zero[at:end])
				if m, ok := try(cut); ok && (len(m) < len(made)) {
					made, again = m, true
				} else if m, ok := try(zero); ok && len(m) <= len(made) && !slices.Equal(m, made) {
					made, again = m, true
				} else {
					at += size
				}
			}
		}
	}
	return made
}

// randomSeed is a seed with the GOOPG_RANDOM_LATERAL that it is for.
type randomSeed struct{ seed, lateral int }

// foundSeeds are outside the usual range and have found a defect.
var foundSeeds = []randomSeed{
	{1011, 45},   // GROUP BY with an expression of a constant output of a subquery
	{133466, 15}, // IN with an output of a subquery below other joins
	{143327, 15}, // IN with a window function below an outer join
}

// TestPort_PostgresFdwRandomQueries runs random statements over the same small
// tables as local tables, foreign tables and partitioned tables with foreign
// partitions of goopg, and compares the rows with those of PostgreSQL 18.3 on
// local tables, or of goopg if there is no PostgreSQL.
// GOOPG_RANDOM_QUERIES=<first seed>:<number> runs other ones.
func TestPort_PostgresFdwRandomQueries(t *testing.T) {
	runRandomStatements(t, randomTableSet{tables: randomTables, views: baseViewSQL, statement: randomStatement}, "GOOPG_RANDOM_QUERIES", 300, foundSeeds)
}

// runRandomStatements runs count statements of set, or those that the variable names.
func runRandomStatements(t *testing.T, set randomTableSet, variable string, count int, found []randomSeed) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	first := 1
	if v := os.Getenv(variable); v != "" {
		if _, err := fmt.Sscanf(v, "%d:%d", &first, &count); err != nil {
			t.Fatalf("%s: %v", variable, err)
		}
	}
	repo := repoRoot(t)
	g := tapnode.NewGoopg(t, repo, "goopg", "--encoding=UTF8", "--locale=C")
	g.Start()
	r, ref := &randomRunner{randomTableSet: set, t: t, name: "goopg, local tables"}, g
	if _, err := os.Stat(filepath.Join(tapnode.BinDir(repo), "postgres")); err == nil {
		ref, r.name = tapnode.NewPG(t, repo, "pg", "--encoding=UTF8", "--locale=C"), "PostgreSQL"
		ref.Start()
	}
	onRef, onGoopg := randomSetup(ref, g, set)
	open := func(n *tapnode.Node, setup []string) (*sql.DB, *sql.Conn) {
		db, err := sql.Open("postgres", n.ConnStr()+" dbname=postgres sslmode=disable")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		conn, err := db.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range setup {
			if _, err := conn.ExecContext(context.Background(), s); err != nil {
				t.Fatalf("%s: %s: %v", n.Name(), s, err)
			}
		}
		return db, conn
	}
	refDB, refConn := open(ref, onRef)
	r.ref = refConn
	r.gDB, r.g = open(g, onGoopg)

	refused, same := 0, map[string]int{}
	seeds := make([]randomSeed, 0, count)
	for seed := first; seed < first+count; seed++ {
		seeds = append(seeds, randomSeed{seed, lateralItems})
	}
	if os.Getenv(variable) == "" {
		seeds = append(seeds, found...)
	}
	defer func(n int) { lateralItems = n }(lateralItems)
	for _, s := range seeds {
		seed := s.seed
		lateralItems = s.lateral
		c := &choices{rng: rand.New(rand.NewSource(int64(seed)))}
		stmts, settings := r.statement(c)
		want, err := randomRun(r.ref, "l"+r.path, stmts, nil)
		if err != nil {
			// A build of PostgreSQL with assertions crashes on some statements.
			t.Logf("seed %d: %s ends the connection: %v\n%s", seed, r.name, err, strings.Join(stmts, ";\n"))
			r.ref.Close()
			for end := time.Now().Add(time.Minute); ; time.Sleep(200 * time.Millisecond) {
				if r.ref, err = refDB.Conn(context.Background()); err == nil {
					break
				} else if time.Now().After(end) {
					t.Fatalf("%s does not come back: %v", r.name, err)
				}
			}
			refused++
			continue
		}
		if want.code != "" {
			refused++
			t.Logf("seed %d: %s refuses: %s %s\n%s", seed, r.name, want.code, want.message, strings.Join(stmts, ";\n"))
			continue
		}
		for _, kind := range append(slices.Clone(randomKinds), "q") {
			class, _ := r.difference(kind, stmts, settings)
			if class == "" {
				continue
			}
			if class == "rows" && r.readsOwnUpdate(kind, stmts, settings) {
				t.Logf("seed %d, tables of %s: not compared, the UPDATE scans the remote table again for each outer row", seed, kind)
				continue
			}
			if same[class]++; class != "rows" && same[class] > 3 || same[class] > 25 {
				t.Errorf("seed %d, tables of %s: %s", seed, kind, class)
				break
			}
			stmts, settings := r.statement(&choices{replay: r.smallest(kind, class, c.made)})
			_, detail := r.difference(kind, stmts, settings)
			t.Errorf("seed %d, tables of %s: %s\n%s;\n%s%s", seed, kind, class, strings.Join(append(settings, stmts...), ";\n"), detail, r.plan(kind, stmts, settings))
			break // the other kinds likely have the same defect
		}
	}
	if refused*5 > count {
		t.Errorf("%s refuses %d of %d statements", r.name, refused, count)
	}
}
