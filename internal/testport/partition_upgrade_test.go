package testport

import (
	"archive/tar"
	"compress/bzip2"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// oldPartitions unpacks testdata/partition_old_binary.tar.bz2, the data directory
// that the goopg of commit 79d9d5008 left after partition_old_binary.sql, without
// the WAL segments before the last checkpoint.
func oldPartitions(t *testing.T) string {
	t.Helper()
	f, err := os.Open("testdata/partition_old_binary.tar.bz2")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	dir := filepath.Join(t.TempDir(), "old")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for r := tar.NewReader(bzip2.NewReader(f)); ; {
		h, err := r.Next()
		if err == io.EOF {
			return dir
		}
		if err != nil {
			t.Fatal(err)
		}
		name := filepath.Join(dir, h.Name)
		switch h.Typeflag {
		case tar.TypeDir:
			err = os.Mkdir(name, 0o700)
		case tar.TypeLink: // equal contents, not one file
			var data []byte
			if data, err = os.ReadFile(filepath.Join(dir, h.Linkname)); err == nil {
				err = os.WriteFile(name, data, 0o600)
			}
		default:
			var data []byte
			if data, err = io.ReadAll(r); err == nil {
				err = os.WriteFile(name, data, 0o600)
			}
		}
		if err != nil {
			t.Fatal(err)
		}
	}
}

// buildGoopg returns the path of a goopg binary.
func buildGoopg(t *testing.T, repo string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "goopg")
	cmd := exec.Command("go", "build", "-o", bin, "./cmd/goopg")
	cmd.Dir = repo
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	return bin
}

func checkPartitions(t *testing.T, bin, dir string, wantExit int, options ...string) string {
	t.Helper()
	out, err := exec.Command(bin, append([]string{"check-partitions", "-D", dir}, options...)...).CombinedOutput()
	exit := 0
	if e := (*exec.ExitError)(nil); errors.As(err, &e) {
		exit = e.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	if exit != wantExit {
		t.Fatalf("check-partitions %v: exit %d, not %d\n%s", options, exit, wantExit, out)
	}
	return string(out)
}

const oldOverlap = `postgres: public.ov: partitions "ov_1" and "ov_2" overlap
postgres: public.ln: the bound of partition "ln_1" cannot be read: a value was not stored: FOR VALUES IN (1, )
`

// TestPort_PartitionsOfOldBinary: a data directory whose bounds are in the form
// of older versions, with the rows these put into wrong partitions.
func TestPort_PartitionsOfOldBinary(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	bin, dir := buildGoopg(t, repo), oldPartitions(t)
	n := tapnode.OpenGoopg(t, repo, "old", dir)
	query := func(sql, want string) {
		t.Helper()
		if got := n.SafePSQL("postgres", sql); got != want {
			t.Errorf("%s\ngot:\n%s\nwant:\n%s", sql, got, want)
		}
	}
	placement := func(table string) string {
		return n.SafePSQL("postgres", fmt.Sprintf("SELECT tableoid::regclass, t.* FROM %s t ORDER BY t::text, 1", table))
	}
	const hashRows = "INSERT INTO h SELECT i, 't'||i FROM generate_series(1,20) i; INSERT INTO hh SELECT i, 'v'||i FROM generate_series(1,100) i;"
	// each row of h and hh is there twice, both times in the same partition
	// (an old version put the rows of hh1 into hh0)
	const splitPairs = `SELECT count(*) FROM (SELECT a FROM h GROUP BY a HAVING count(*) <> 2 OR count(DISTINCT tableoid) <> 1) s
UNION ALL SELECT count(*) FROM (SELECT a FROM hh1 GROUP BY a HAVING count(*) <> 2) s
UNION ALL SELECT count(*) FROM hh;`

	n.Start()
	// Every row is found, wherever it is.
	query("SELECT v FROM num WHERE k = 1.5", "b")
	query("SELECT count(*) FROM dt WHERE d BETWEEN '2024-02-01' AND '2024-02-10'", "10")
	query("SELECT count(*) FROM hh WHERE a = 77 AND t = 'v77'", "1")
	query("SELECT z, b FROM rn ORDER BY 1, 2", "1|x\n11|y\n|x\n|y")
	query("SELECT * FROM ic", "1|x|2")
	// Hash tables keep the old function, so that equal rows stay together.
	n.SafePSQL("postgres", hashRows)
	query(splitPairs[:strings.Index(splitPairs, "\nUNION")], "0")
	n.SafePSQL("postgres", "DELETE FROM h WHERE ctid IN (SELECT max(ctid) FROM h1 GROUP BY a) AND tableoid = 'h1'::regclass;"+
		"DELETE FROM h WHERE ctid IN (SELECT max(ctid) FROM h0 GROUP BY a) AND tableoid = 'h0'::regclass; TRUNCATE hh;"+
		"INSERT INTO hh SELECT i, 'v'||i FROM generate_series(1,100) i;")
	// scans says how many partitions each condition scans, and that pruning
	// changes no result.
	scans := func(want map[string]int) {
		t.Helper()
		for from, n1 := range want {
			rows := fmt.Sprintf("SELECT count(*), md5(string_agg(t::text, ',' ORDER BY t::text)) FROM %s", from)
			if got, all := n.SafePSQL("postgres", rows), n.SafePSQL("postgres", "SET enable_partition_pruning = off; "+rows); got != all {
				t.Errorf("%s: %s with pruning, %s without", from, got, all)
			}
			if plan := n.SafePSQL("postgres", "EXPLAIN (COSTS OFF) SELECT * FROM "+from); strings.Count(plan, " on ") != n1 {
				t.Errorf("%s: not %d partitions in\n%s", from, n1, plan)
			}
		}
	}
	scans(map[string]int{
		"dt t WHERE d = '2024-02-05'":                        3,
		"dt t WHERE d < '2024-01-20' OR d IS NULL":           3,
		"num t WHERE k = 1.5":                                3,
		"num t WHERE k > 2.5":                                3,
		"rn t WHERE z = 11":                                  2,
		"sub t WHERE a = 1 AND b = 1":                        2,
		"h t WHERE a = 7 AND b = 't7'":                       2,
		"hh t WHERE a = 77 AND t = 'v77'":                    3,
		"ov t WHERE d BETWEEN '2024-02-01' AND '2024-02-28'": 2,
	})
	for _, sql := range []string{"INSERT INTO ov VALUES (1, '2024-01-20')", "INSERT INTO ln VALUES (1)"} {
		if _, err := n.PSQL("postgres", sql); err == nil {
			t.Errorf("%s: no error", sql)
		}
	}
	log := n.LogFrom(0)
	if !strings.Contains(log, `made by an older version`) || strings.Count(log, "unusable partition bounds") != 2 {
		t.Errorf("no warnings about the old partitions in the log:\n%s", log)
	}
	n.Stop("fast")

	out := checkPartitions(t, bin, dir, 1)
	for _, want := range []string{oldOverlap[:strings.Index(oldOverlap, "\n")], "postgres: public.dt_d: 46 rows belong into other partitions\n",
		"postgres: public.num_d: 5 rows belong into other partitions\n", "postgres: public.ic: the catalog has old names",
		"postgres: public.dt: PostgreSQL does not see the rows of its child tables; --convert corrects it\n",
		"other: pg_depend: PostgreSQL would not find all of its rows through an index; --convert corrects it\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in\n%s", want, out)
		}
	}
	if strings.Contains(out, "moved") || strings.Contains(out, "converted\n") {
		t.Errorf("changed something:\n%s", out)
	}
	out = checkPartitions(t, bin, dir, 1, "--move", "--convert")
	for _, want := range []string{oldOverlap[:strings.Index(oldOverlap, "\n")], "postgres: public.dt: moved 46 rows out of public.dt_d, converted\n", "other: public.\"Od d\": converted\n",
		"postgres: public.h: converted\n", "postgres: public.dt: noted for PostgreSQL that it has child tables\n",
		"other: pg_depend: built its indexes anew\n", "2 partitioned tables have problems"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in\n%s", want, out)
		}
	}
	// What it could not convert lacks what PostgreSQL needs too.
	out = regexp.MustCompile(`(?m)^postgres: public\.(ov|ln)(_\d)?: .*; --convert corrects it\n`).ReplaceAllString(checkPartitions(t, bin, dir, 1), "")
	if out != oldOverlap+"2 partitioned tables have problems\n" {
		t.Errorf("after the repair:\n%s", out)
	}

	n.Start()
	query("SELECT tableoid::regclass, count(*), sum(id), sum(dbl) FROM dt GROUP BY 1 ORDER BY 1", "dt_1|17|153|306\ndt_2|29|928|1856\ndt_d|15|810|1620")
	query("SELECT tableoid::regclass, v FROM num ORDER BY k", "num_1|a\nnum_1|b\nnum_1|c\nnum_2|d\nnum_2|e")
	scans(map[string]int{
		"dt t WHERE d = '2024-02-05'":                        1,
		"dt t WHERE d < '2024-01-20' OR d IS NULL":           2,
		"num t WHERE k = 1.5":                                1,
		"num t WHERE k > 2.5":                                2,
		"rn t WHERE z = 11":                                  1,
		"sub t WHERE a = 1 AND b = 1":                        1,
		"h t WHERE a = 7 AND b = 't7'":                       1,
		"hh t WHERE a = 77 AND t = 'v77'":                    1,
		"ov t WHERE d BETWEEN '2024-02-01' AND '2024-02-28'": 2,
	})
	// Neither foreign keys nor triggers saw the moves.
	query("SELECT * FROM num_fk ORDER BY 1", "1.50\n2.70")
	query("SELECT count(*) FROM pg_class WHERE relispartition AND relpartbound::text !~ '^{' AND relname !~ '^(ov|ln)_'", "0")
	n.SafePSQL("postgres", hashRows)
	query(splitPairs, "0\n0\n200")
	query("SELECT count(*) FROM hh WHERE a = 77 AND t = 'v77'", "2")
	// The way out of what cannot be repaired.
	n.SafePSQL("postgres", "ALTER TABLE ov DETACH PARTITION ov_2; ALTER TABLE ln DETACH PARTITION ln_1; ALTER TABLE ln ATTACH PARTITION ln_1 FOR VALUES IN (1, NULL)")
	hh := placement("hh")
	n.Stop("fast")
	checkPartitions(t, bin, dir, 0, "--convert")

	// PostgreSQL has the same hash function.
	n.Start()
	if got := placement("hh"); got != hh {
		t.Errorf("hh changed")
	}
	// PostgreSQL looks for partitions and children only where the catalog says
	// that there are any. It cannot read en: goopg stores the labels of enums.
	counts := func(n *tapnode.Node) string {
		return n.SafePSQL("postgres", n.SafePSQL("postgres", `SELECT string_agg(format('SELECT %L, count(*) FROM %s', oid::regclass, oid::regclass), ' UNION ALL ' ORDER BY oid)
FROM pg_class WHERE oid >= 16384 AND relname <> 'en' AND (relkind = 'p' OR oid IN (SELECT inhparent FROM pg_inherits)) AND relkind IN ('r', 'p')`))
	}
	want := counts(n)
	n.Stop("fast")
	back := tapnode.ColdStartPG(t, n, "back")
	if got := counts(back); got != want || !strings.Contains(want, "ip|") {
		t.Errorf("PostgreSQL's counts:\n%s\ngoopg's:\n%s", got, want)
	}
	if got := back.SafePSQL("postgres", "SELECT count(*) FROM pg_class c WHERE relkind IN ('I', 'p') AND NOT relhassubclass"); got != "0" {
		t.Errorf("%s partitioned tables or indexes without relhassubclass", got)
	}
	for _, db := range []string{"postgres", "other"} {
		if got := catalogIndexMisses(back, db); got != "" {
			t.Errorf("%s: rows not found through their index: %s", db, got)
		}
	}
}

// TestPort_InheritanceForPostgres: PostgreSQL finds the children in a data
// directory of goopg.
func TestPort_InheritanceForPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "inherit")
	n.Start()
	for _, db := range []string{"postgres", "other"} {
		if db == "other" {
			n.SafePSQL("postgres", "CREATE DATABASE other")
		}
		n.SafePSQL(db, `CREATE TABLE p (a int); CREATE TABLE c1 () INHERITS (p); CREATE TABLE c11 () INHERITS (c1); INSERT INTO c11 VALUES (1);
CREATE TABLE q (a int); CREATE TABLE c2 (b int, a int); INSERT INTO c2 VALUES (0, 2); ALTER TABLE c2 INHERIT q; ALTER TABLE q ADD COLUMN c int DEFAULT 3;
CREATE TABLE r (a int); CREATE TABLE c3 (a int); INSERT INTO c3 VALUES (4);
CREATE TABLE s (a int); CREATE TABLE c4 () INHERITS (s); INSERT INTO c4 VALUES (5);`)
		n.SafePSQL(db, `BEGIN; ALTER TABLE c3 INHERIT r; ALTER TABLE c4 NO INHERIT s; COMMIT`)
	}
	const show = `SELECT * FROM p; SELECT * FROM q; SELECT * FROM r; SELECT count(*) FROM s; SELECT inhrelid::regclass, inhparent::regclass, inhseqno FROM pg_inherits ORDER BY 1`
	const want = "1\n2|3\n4\n0\nc1|p|1\nc11|c1|1\nc2|q|1\nc3|r|1"
	n.Stop("fast")
	back := tapnode.ColdStartPG(t, n, "back")
	for _, db := range []string{"postgres", "other"} {
		if got := back.SafePSQL(db, show); got != want {
			t.Errorf("%s:\n%s", db, got)
		}
		// Its own ALTER TABLE accepts the rows of pg_inherits and pg_depend.
		back.SafePSQL(db, "ALTER TABLE c3 NO INHERIT r; ALTER TABLE c4 INHERIT s; DROP TABLE p CASCADE")
	}
}

// TestPort_CheckPartitionsStrayRows: rows in the heap of a partitioned table
// itself, where older versions put them on clusters made by PostgreSQL.
func TestPort_CheckPartitionsStrayRows(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	bin := buildGoopg(t, repo)
	n := tapnode.NewGoopg(t, repo, "stray")
	n.Start()
	path := func(table string) string {
		return filepath.Join(n.DataDir(), n.SafePSQL("postgres", "SELECT 'base/' || d.oid || '/' || c.oid FROM pg_class c, pg_database d WHERE relname = '"+table+"' AND datname = 'postgres'"))
	}
	n.SafePSQL("postgres", `CREATE TABLE p (id int GENERATED ALWAYS AS IDENTITY, "B b" text, c text GENERATED ALWAYS AS ("B b" || '!') STORED) PARTITION BY LIST ("B b");
CREATE TABLE p1 PARTITION OF p FOR VALUES IN ('x');
CREATE TABLE p2 PARTITION OF p FOR VALUES IN ('y');
INSERT INTO p ("B b") VALUES ('x');
CREATE TABLE src (id int, "B b" text, c text);
INSERT INTO src VALUES (7, 'x', 'x!'), (8, 'y', 'y!'), (9, 'y', 'y!');
CHECKPOINT`)
	src, dst := path("src"), path("p")
	n.Stop("fast")
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if out := checkPartitions(t, bin, n.DataDir(), 1); !strings.HasPrefix(out, "postgres: public.p: 3 rows are stored in the partitioned table itself") {
		t.Errorf("%s", out)
	}
	if out, want := checkPartitions(t, bin, n.DataDir(), 0, "--move"), "postgres: public.p: moved 3 rows out of public.p itself\nno problems found\n"; out != want {
		t.Errorf("%s", out)
	}
	n.Start()
	if got, want := n.SafePSQL("postgres", "SELECT tableoid::regclass, * FROM p ORDER BY id"), "p1|1|x|x!\np1|7|x|x!\np2|8|y|y!\np2|9|y|y!"; got != want {
		t.Errorf("rows:\n%s", got)
	}
	// The functions are for check-partitions only.
	if out, err := n.PSQL("postgres", "SELECT goopg_partition_convert('p'::regclass)"); err == nil {
		t.Errorf("goopg_partition_convert: %s", out)
	}
}

// TestPort_PartitionsOfPGDataDir: goopg on a data directory made by PostgreSQL,
// and PostgreSQL on what goopg made of it.
func TestPort_PartitionsOfPGDataDir(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	pg := tapnode.NewPG(t, repo, "pg", "--encoding=UTF8", "--locale=C")
	pg.Start()
	pg.SafePSQL("postgres", `CREATE TABLE h (a int, b text, c text GENERATED ALWAYS AS (b || '!') STORED) PARTITION BY HASH (b, a);
CREATE TABLE h0 PARTITION OF h FOR VALUES WITH (MODULUS 2, REMAINDER 0);
CREATE TABLE h1 PARTITION OF h FOR VALUES WITH (MODULUS 2, REMAINDER 1);
CREATE TABLE r (d date, n numeric, v varchar(10)) PARTITION BY RANGE (d, lower(v));
CREATE TABLE r1 PARTITION OF r FOR VALUES FROM ('2024-01-01', MINVALUE) TO ('2024-02-01', 'm') PARTITION BY LIST (n);
CREATE TABLE r11 PARTITION OF r1 FOR VALUES IN (1.5, NULL);
CREATE TABLE r1d PARTITION OF r1 DEFAULT;
CREATE TABLE r2 PARTITION OF r FOR VALUES FROM ('2024-02-01', 'm') TO (MAXVALUE, MAXVALUE);
CREATE TABLE rd PARTITION OF r DEFAULT;`)
	const rows = `INSERT INTO h (a, b) SELECT i, 't' || i FROM generate_series(1, 40) i;
INSERT INTO r VALUES ('2024-01-05', 1.50, 'a'), ('2024-02-01', 3, 'LZ'), ('2024-02-01', 3, 'M'), ('infinity', NULL, 'q'), ('2023-01-01', 1, ''), (NULL, 1, 'x');`
	const show = `SELECT tableoid::regclass, * FROM h ORDER BY a, 1; SELECT tableoid::regclass, * FROM r ORDER BY 2, 3, 4;
SELECT relname, pg_get_expr(relpartbound, oid), pg_get_partition_constraintdef(oid) FROM pg_class WHERE relispartition AND relname NOT LIKE 'g%' ORDER BY 1;`
	pg.SafePSQL("postgres", rows)
	// goopg does not show the coercions of varchar.
	shown := func(n *tapnode.Node) string {
		return strings.ReplaceAll(n.SafePSQL("postgres", show), "lower((v)::text)", "lower(v)")
	}
	want := shown(pg)
	pg.Stop("fast")

	g := tapnode.OpenGoopg(t, repo, "goopg", pg.DataDir())
	g.Start()
	if got := shown(g); got != want {
		t.Errorf("goopg:\n%s\nPostgreSQL:\n%s", got, want)
	}
	g.SafePSQL("postgres", `TRUNCATE h; TRUNCATE r;`+rows+`CREATE TABLE g (a timestamptz, b int) PARTITION BY RANGE (a, b);
CREATE TABLE g1 PARTITION OF g FOR VALUES FROM ('2024-01-01 00:00+00', 1) TO ('2024-02-01 00:00+00', MAXVALUE);
CREATE TABLE gd PARTITION OF g DEFAULT;
INSERT INTO g VALUES ('2024-01-01 00:00+00', 0), ('2024-01-01 00:00+00', 1), ('2024-02-01 00:00+00', 9);`)
	if got := shown(g); got != want {
		t.Errorf("goopg's rows:\n%s\nPostgreSQL's:\n%s", got, want)
	}
	g.Stop("fast")

	back := tapnode.ColdStartPG(t, g, "back")
	if got := shown(back); got != want {
		t.Errorf("PostgreSQL on goopg's directory:\n%s\nbefore:\n%s", got, want)
	}
	if got, want := back.SafePSQL("postgres", "SELECT tableoid::regclass, b FROM g ORDER BY b"), "gd|0\ng1|1\ng1|9"; got != want {
		t.Errorf("PostgreSQL's view of g:\n%s", got)
	}
	// Its own checks accept every row where it is.
	back.SafePSQL("postgres", "INSERT INTO h1 (a, b) SELECT a, b FROM h1; INSERT INTO h0 (a, b) SELECT a, b FROM h0; INSERT INTO r11 SELECT * FROM r11; INSERT INTO rd SELECT * FROM rd; INSERT INTO g1 SELECT * FROM g1;")
}
