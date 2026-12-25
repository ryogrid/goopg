package testport

import (
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// hotNodes are goopg and, if its binaries are there, PostgreSQL, so that what the
// tests expect is also what PostgreSQL does.
func hotNodes(t *testing.T) []*tapnode.Node {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	g := tapnode.NewGoopg(t, repo, "goopg")
	g.Start()
	g.SafePSQL("postgres", "CREATE EXTENSION amcheck")
	nodes := []*tapnode.Node{g}
	if _, err := os.Stat(filepath.Join(tapnode.BinDir(repo), "postgres")); err == nil {
		p := tapnode.NewPG(t, repo, "pg")
		p.Start()
		nodes = append(nodes, p)
	}
	return nodes
}

var hotScans = []struct{ name, set string }{
	{"seq", "SET enable_seqscan = on; SET enable_indexscan = off; SET enable_indexonlyscan = off; SET enable_bitmapscan = off;"},
	{"index", "SET enable_seqscan = off; SET enable_indexscan = on; SET enable_indexonlyscan = off; SET enable_bitmapscan = off;"},
	{"bitmap", "SET enable_seqscan = off; SET enable_indexscan = off; SET enable_indexonlyscan = off; SET enable_bitmapscan = on;"},
	{"index-only", "SET enable_seqscan = off; SET enable_indexscan = on; SET enable_indexonlyscan = on; SET enable_bitmapscan = off;"},
}

// checkHotIndex compares what each kind of scan finds for the conditions.
func checkHotIndex(t *testing.T, n *tapnode.Node, run func(string) string, what, column string, conds ...string) {
	t.Helper()
	for _, cond := range conds {
		var want string
		for _, s := range hotScans {
			got := run(s.set + fmt.Sprintf(`SELECT count(*), sum(hashtext(h::text)) FROM h WHERE %s; SELECT string_agg(k::text, ',') FROM (SELECT %s AS k FROM h WHERE %s ORDER BY 1) s;`, cond, column, cond))
			if s.name == "seq" {
				want = got
			} else if got != want {
				t.Errorf("%s, %s: %s scan WHERE %s\n got %s\nwant %s", n.Name(), what, s.name, cond, got, want)
			}
		}
	}
}

// amcheckHotIndexes runs amcheck with heapallindexed.
func amcheckHotIndexes(t *testing.T, n *tapnode.Node, what string) {
	t.Helper()
	if n.Flavor() != tapnode.Goopg {
		return
	}
	names := n.SafePSQL("postgres", "SELECT indexrelid::regclass FROM pg_index WHERE indrelid = 'h'::regclass AND indisvalid ORDER BY 1")
	for _, name := range strings.Fields(names) {
		if out, err := n.PSQL("postgres", fmt.Sprintf("SELECT bt_index_check('%s', true)", name)); err != nil {
			t.Errorf("%s: amcheck of %s: %v %s", what, name, err, out)
		}
	}
}

// TestPort_IndexBuildHotChains builds indexes over rows whose current version is a
// heap-only tuple. Its line pointer is given to another row later, so that the
// entry has to name the root of the chain.
func TestPort_IndexBuildHotChains(t *testing.T) {
	nodes := hotNodes(t)
	for _, c := range []struct{ name, build, column, cond string }{
		{"plain", "CREATE INDEX hi ON h (id)", "id", "id BETWEEN 1 AND 20"},
		{"unique", "CREATE UNIQUE INDEX hi ON h (id)", "id", "id BETWEEN 1 AND 20"},
		{"two columns", "CREATE INDEX hi ON h (id, w)", "id", "id BETWEEN 1 AND 20"},
		{"include", "CREATE INDEX hi ON h (id) INCLUDE (w)", "id", "id BETWEEN 1 AND 20"},
		{"expression", "CREATE INDEX hi ON h ((id + 1))", "id + 1", "id + 1 BETWEEN 2 AND 21"},
		{"partial", "CREATE INDEX hi ON h (id) WHERE id < 30", "id", "id < 21"},
		{"hash", "CREATE INDEX hi ON h USING hash (id)", "id", "id = 3"},
		{"null", "CREATE INDEX hi ON h (n)", "n", "n IS NULL"},
		{"concurrently", "CREATE INDEX CONCURRENTLY hi ON h (id)", "id", "id BETWEEN 1 AND 20"},
		{"primary key", "ALTER TABLE h ADD PRIMARY KEY (id)", "id", "id BETWEEN 1 AND 20"},
		{"unique constraint", "ALTER TABLE h ADD UNIQUE (id)", "id", "id BETWEEN 1 AND 20"},
		{"reindex", "CREATE INDEX hi ON h (id); UPDATE h SET v = 5 WHERE id < 21; UPDATE h SET v = 6 WHERE id < 21; REINDEX INDEX hi", "id", "id BETWEEN 1 AND 20"},
		{"reindex table", "CREATE INDEX hi ON h (id); UPDATE h SET v = 5 WHERE id < 21; REINDEX TABLE h", "id", "id BETWEEN 1 AND 20"},
		{"reindex concurrently", "CREATE INDEX hi ON h (id); UPDATE h SET v = 5 WHERE id < 21; REINDEX INDEX CONCURRENTLY hi", "id", "id BETWEEN 1 AND 20"},
		{"reindex table concurrently", "CREATE INDEX hi ON h (id); UPDATE h SET v = 5 WHERE id < 21; REINDEX TABLE CONCURRENTLY h", "id", "id BETWEEN 1 AND 20"},
		{"type change", "CREATE INDEX hi ON h (id); UPDATE h SET v = 5 WHERE id < 21; ALTER TABLE h ALTER COLUMN w TYPE varchar", "id", "id BETWEEN 1 AND 20"},
	} {
		for _, n := range nodes {
			do := func(sql string) string { return n.SafePSQL("postgres", sql) }
			do(`DROP TABLE IF EXISTS h; CREATE TABLE h (id int, v int, w text, n int);
				INSERT INTO h SELECT i, 0, 'w' || i, CASE WHEN i > 20 THEN i END FROM generate_series(1, 50) i;
				UPDATE h SET v = 1 WHERE id <= 20`)
			// One statement at a time: CONCURRENTLY refuses to run with others.
			for _, sql := range strings.Split(c.build, "; ") {
				do(sql)
			}
			for _, sql := range []string{"UPDATE h SET v = 2 WHERE id <= 20", "UPDATE h SET v = 3 WHERE id <= 20", "VACUUM h",
				"INSERT INTO h SELECT 1000 + i, 7, 'x', i FROM generate_series(1, 40) i"} {
				do(sql)
			}
			checkHotIndex(t, n, do, c.name, c.column, c.cond)
			amcheckHotIndexes(t, n, c.name)
		}
	}
}

// TestPort_IndexBuildOldSnapshot: a transaction whose snapshot is older than the
// build of an index finds its rows, too. If the index lacks versions of a HOT
// chain, that transaction does not use it (pg_index.indcheckxmin).
func TestPort_IndexBuildOldSnapshot(t *testing.T) {
	const plan = "EXPLAIN (COSTS OFF) SELECT * FROM h WHERE id = 3;"
	for _, n := range hotNodes(t) {
		do := func(sql string) string { return n.SafePSQL("postgres", sql) }
		do("CREATE TABLE other (a int)")
		for _, c := range []struct {
			name, change, build string
			broken              bool
		}{
			{"create", "UPDATE h SET id = id + 100, v = 9 WHERE id < 6; DELETE FROM h WHERE id = 7", "CREATE INDEX hn ON h (id)", true},
			{"reindex", "UPDATE h SET v = 9, k = k + 100 WHERE id < 6; DELETE FROM h WHERE id = 7", "REINDEX INDEX hi", false},
			{"reindex moved", "UPDATE h SET id = id + 100 WHERE id < 6; DELETE FROM h WHERE id = 7", "REINDEX TABLE h", false},
			{"reindex concurrently", "UPDATE h SET id = id + 100 WHERE id < 6; DELETE FROM h WHERE id = 7", "REINDEX INDEX CONCURRENTLY hi", false},
		} {
			if c.name == "reindex concurrently" && n.Flavor() != tapnode.Goopg {
				continue // it waits for the old snapshot
			}
			do(`DROP TABLE IF EXISTS h; CREATE TABLE h (id int, v int, k int);
				INSERT INTO h SELECT i, 0, i FROM generate_series(1, 50) i; CREATE INDEX hk ON h (k)`)
			if !c.broken {
				do("CREATE INDEX hi ON h (id)")
			}
			old := n.BackgroundPSQL("postgres", true)
			old.QuerySafe("BEGIN ISOLATION LEVEL REPEATABLE READ; SELECT count(*) FROM other;")
			do(c.change)
			do(c.build)
			if got := do("SELECT bool_or(indcheckxmin) FROM pg_index WHERE indrelid = 'h'::regclass"); got != map[bool]string{true: "t", false: "f"}[c.broken] {
				t.Errorf("%s, %s: indcheckxmin %s", n.Name(), c.name, got)
			}
			checkHotIndex(t, n, func(sql string) string { return old.QuerySafe(sql) }, c.name, "id", "id < 10", "k < 10")
			off := "SET enable_seqscan = off; SET enable_bitmapscan = off;"
			if got := old.QuerySafe(off + plan); strings.Contains(got, "Index Scan") == c.broken {
				t.Errorf("%s, %s: plan of the old transaction\n%s", n.Name(), c.name, got)
			}
			if got := do(off + plan); !strings.Contains(got, "Index Scan") && n.Flavor() == tapnode.Goopg {
				t.Errorf("%s, %s: plan of a new transaction\n%s", n.Name(), c.name, got)
			}
			// Plans are shared by the sessions.
			young := n.BackgroundPSQL("postgres", true)
			young.QuerySafe(off)
			const shared = "SELECT id, k FROM h WHERE id = 3;"
			for i := 0; i < 4; i++ {
				young.QuerySafe(shared)
			}
			if got := old.QuerySafe(shared); got != "3|3" {
				t.Errorf("%s, %s: the old transaction has %q with the statement of a new one", n.Name(), c.name, got)
			}
			if err := young.Quit(); err != nil {
				t.Error(err)
			}
			old.QuerySafe("COMMIT;")
			if got := old.QuerySafe(plan); !strings.Contains(got, "Index Scan") {
				t.Errorf("%s, %s: plan after the old transaction\n%s", n.Name(), c.name, got)
			}
			if err := old.Quit(); err != nil {
				t.Error(err)
			}
			checkHotIndex(t, n, do, c.name, "id", "id < 10", "id > 100", "k < 10")
			amcheckHotIndexes(t, n, c.name)
		}
	}
}

// TestPort_IndexBuildRandom changes a table at random, with rollbacks and
// savepoints, builds indexes in between and compares each with the heap.
// GOOPG_INDEX_BUILD_SEEDS=<number> runs more seeds than the usual ones.
func TestPort_IndexBuildRandom(t *testing.T) {
	seeds := 12
	if v := os.Getenv("GOOPG_INDEX_BUILD_SEEDS"); v != "" {
		if _, err := fmt.Sscan(v, &seeds); err != nil {
			t.Fatal(err)
		}
	}
	n := hotNodes(t)[0]
	do := func(sql string) string { return n.SafePSQL("postgres", sql) }
	do("CREATE TABLE other (a int)")
	builds := []string{"CREATE INDEX %s ON h (a)", "CREATE INDEX %s ON h (a) WITH (deduplicate_items = off)", "CREATE INDEX %s ON h (b)", "CREATE UNIQUE INDEX %s ON h (id)", "CREATE INDEX %s ON h (a, b)",
		"CREATE INDEX %s ON h ((a + b))", "CREATE INDEX %s ON h (a) WHERE b < 5", "CREATE INDEX %s ON h USING hash (b)", "CREATE INDEX CONCURRENTLY %s ON h (b, a)"}
	for seed := 1; seed <= seeds; seed++ {
		rnd := rand.New(rand.NewSource(int64(seed)))
		var log []string
		run := func(sql string) string { log = append(log, sql); return do(sql) }
		change := func() string {
			lo := rnd.Intn(60)
			where := fmt.Sprintf(" WHERE id BETWEEN %d AND %d", lo, lo+rnd.Intn(20))
			switch rnd.Intn(8) {
			case 0:
				return "DELETE FROM h" + where
			case 1:
				return fmt.Sprintf("INSERT INTO h SELECT g, %d, g %% 10, 0 FROM generate_series(1, 60) g WHERE NOT EXISTS (SELECT FROM h WHERE id = g)", rnd.Intn(20))
			case 2:
				return fmt.Sprintf("UPDATE h SET a = %d", rnd.Intn(20)) + where
			case 3:
				return fmt.Sprintf("UPDATE h SET b = %d", rnd.Intn(10)) + where
			case 4:
				return "SELECT count(*) FROM (SELECT FROM h" + where + " FOR UPDATE) s"
			}
			return "UPDATE h SET c = c + 1" + where
		}
		run("DROP TABLE IF EXISTS h; CREATE TABLE h (id int, a int, b int, c int); INSERT INTO h SELECT g, g % 20, g % 10, 0 FROM generate_series(1, 60) g")
		var old *tapnode.BackgroundPSQL
		const rows = "SELECT count(*), md5(string_agg(h::text, ' ' ORDER BY h::text)) FROM h;"
		seen := "" // by the old snapshot
		made := 0
		for step := 0; step < 60 && !t.Failed(); step++ {
			switch k := rnd.Intn(12); {
			case k < 6:
				sql := "BEGIN;"
				for i := rnd.Intn(4); i >= 0; i-- {
					switch rnd.Intn(4) {
					case 0:
						sql += "SAVEPOINT s; " + change() + "; ROLLBACK TO s;"
					case 1:
						sql += "SAVEPOINT s; " + change() + "; RELEASE s;"
					default:
						sql += change() + ";"
					}
				}
				run(sql + []string{"COMMIT", "COMMIT", "ROLLBACK"}[rnd.Intn(3)])
			case k == 6:
				run("VACUUM h")
			case k == 7 && old == nil:
				old = n.BackgroundPSQL("postgres", true)
				old.QuerySafe("BEGIN ISOLATION LEVEL REPEATABLE READ; SELECT count(*) FROM other;")
				seen = do(rows)
				log = append(log, "-- old snapshot")
			case k == 8:
				sql := []string{"REINDEX TABLE h", "REINDEX TABLE CONCURRENTLY h", "VACUUM FULL h", "CLUSTER h USING "}[rnd.Intn(4)]
				if strings.HasPrefix(sql, "CLUSTER") {
					idx := do("SELECT relname FROM pg_index JOIN pg_class c ON c.oid = indexrelid JOIN pg_am a ON a.oid = relam WHERE indrelid = 'h'::regclass AND indpred IS NULL AND amname = 'btree' AND pg_get_indexdef(indexrelid) !~ 'hash' ORDER BY 1 LIMIT 1")
					if idx == "" {
						continue
					}
					sql += idx
				}
				run(sql)
			case k == 9 && made > 2:
				run(fmt.Sprintf("DROP INDEX IF EXISTS h%d", rnd.Intn(made)))
			default:
				b := rnd.Intn(len(builds))
				if strings.Contains(builds[b], "CONCURRENTLY") && old != nil {
					continue // it waits for the old snapshot
				}
				made++
				sql := fmt.Sprintf(builds[b], fmt.Sprintf("h%d", made-1))
				if rnd.Intn(3) == 0 && !strings.Contains(sql, "CONCURRENTLY") {
					sql = "BEGIN; " + change() + "; " + sql + "; " + change() + "; COMMIT"
				}
				run(sql)
			}
			if step%5 != 4 {
				continue
			}
			conds := []string{"a < 7", "b BETWEEN 2 AND 4", "b = 6", "id < 25", "a + b BETWEEN 5 AND 12", "a > 9 AND b < 5"}
			checkHotIndex(t, n, do, fmt.Sprintf("seed %d step %d", seed, step), "id", conds...)
			if old != nil {
				checkHotIndex(t, n, func(sql string) string { return old.QuerySafe(sql) }, fmt.Sprintf("seed %d step %d, old snapshot", seed, step), "id", conds...)
				if got := old.QuerySafe(rows); got != seen {
					t.Errorf("seed %d step %d: the old snapshot has %s, before %s", seed, step, got, seen)
				}
				old.QuerySafe("COMMIT;")
				_ = old.Quit()
				old = nil
				log = append(log, "-- end of the old snapshot")
			}
			amcheckHotIndexes(t, n, fmt.Sprintf("seed %d step %d", seed, step))
		}
		if seed%3 == 0 {
			n.Crash()
			n.Start()
			amcheckHotIndexes(t, n, fmt.Sprintf("seed %d, crash", seed))
		}
		run("REINDEX TABLE h")
		amcheckHotIndexes(t, n, fmt.Sprintf("seed %d, REINDEX", seed))
		if t.Failed() {
			t.Fatalf("statements of seed %d:\n%s", seed, strings.Join(log, ";\n"))
		}
	}
}

// TestPort_IndexBuildDuplicateExpression: the message about duplicate keys is made
// from the row, not from the root of its HOT chain.
func TestPort_IndexBuildDuplicateExpression(t *testing.T) {
	for _, n := range hotNodes(t) {
		n.SafePSQL("postgres", "CREATE TABLE h (id int, v int); INSERT INTO h VALUES (1, 1), (2, 2)")
		n.SafePSQL("postgres", "UPDATE h SET v = 7")
		n.SafePSQL("postgres", "VACUUM h")
		_, err := n.PSQL("postgres", "CREATE UNIQUE INDEX hi ON h ((v + 1))")
		if want := "Key ((v + 1))=(8) is duplicated."; err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", n.Name(), err, want)
		}
	}
}

// TestPort_IndexInsertIntoPostingList: rows that take the freed places of others
// split the posting lists around them, and redo does the same.
func TestPort_IndexInsertIntoPostingList(t *testing.T) {
	for _, n := range hotNodes(t) {
		do := func(sql string) string { return n.SafePSQL("postgres", sql) }
		do("CREATE TABLE h (id int, a int, b text) WITH (autovacuum_enabled = off); INSERT INTO h SELECT g, g % 7, 't' || g % 3 FROM generate_series(1, 6000) g")
		do("CREATE INDEX ha ON h (a); CREATE INDEX hb ON h (b); CREATE INDEX hab ON h (a, b)")
		do("DELETE FROM h WHERE id % 5 = 0")
		do("VACUUM h")
		do("CHECKPOINT")
		start, segment := do("SELECT pg_current_wal_lsn()"), do("SELECT pg_walfile_name(pg_current_wal_lsn())")
		do("INSERT INTO h SELECT g, g % 7, 't' || g % 3 FROM generate_series(5, 1500, 5) g")
		do("INSERT INTO h SELECT g, g % 7, 't' || g % 3 FROM generate_series(1505, 6000, 5) g")
		end := do("SELECT pg_current_wal_insert_lsn()")
		check := func(what string) {
			checkHotIndex(t, n, do, what, "id", "a = 3", "b = 't1'", "a = 2 AND b = 't0'", "a > 4")
			amcheckHotIndexes(t, n, what)
		}
		check("insert")
		n.Crash()
		n.Start()
		check("crash")
		waldump := clientToolBin(t, "pg_waldump")
		if waldump == "" {
			continue
		}
		out, err := exec.Command(waldump, "-s", start, "-e", end, "-r", "Btree", filepath.Join(n.DataDir(), "pg_wal", segment)).CombinedOutput()
		if err != nil || !strings.Contains(string(out), "INSERT_POST") {
			t.Errorf("%s: no INSERT_POST in the WAL: %v\n%.2000s", n.Name(), err, out)
		}
	}
}
