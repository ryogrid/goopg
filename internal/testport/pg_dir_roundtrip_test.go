package testport

import (
	"fmt"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_DDLOnPGDataDir: goopg changes tables that PostgreSQL made, and
// PostgreSQL goes on with them. It keeps expressions as node trees and does not
// read goopg's text, and it trusts hint bits.
func TestPort_DDLOnPGDataDir(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	pg := tapnode.NewPG(t, repo, "pg", "--encoding=UTF8", "--locale=C")
	pg.Start()

	// One table for each statement; back is what PostgreSQL has to find there.
	ddl := []struct{ name, stmt string }{
		{"plain", ""},
		{"trunc", "TRUNCATE %s"},
		{"dropcol", "ALTER TABLE %s DROP COLUMN d"},
		{"typ", "ALTER TABLE %s ALTER COLUMN e TYPE bigint"},
		{"len", "ALTER TABLE %s ALTER COLUMN v TYPE varchar(20)"},
		{"addcol", "ALTER TABLE %s ADD COLUMN z int DEFAULT 4"},
		{"addvol", "ALTER TABLE %s ADD COLUMN z int DEFAULT random()::int * 0 + 4 CHECK (z > 0)"},
		{"idx", "CREATE INDEX ON %s (e)"},
		{"reidx", "REINDEX TABLE %s"},
		{"def", "ALTER TABLE %s ALTER COLUMN e SET DEFAULT 5"},
		{"chk", "ALTER TABLE %s ADD CONSTRAINT more CHECK (e > 0)"},
		{"nn", "ALTER TABLE %s ALTER COLUMN e SET NOT NULL"},
		{"nopk", "ALTER TABLE %[1]s DROP CONSTRAINT %[1]s_pkey"},
		{"rencol", "ALTER TABLE %[1]s RENAME b TO b1; ALTER TABLE %[1]s RENAME a TO a1; ALTER TABLE %[1]s RENAME b1 TO b; ALTER TABLE %[1]s RENAME a1 TO a"},
	}
	var setup strings.Builder
	for _, d := range ddl {
		fmt.Fprintf(&setup, `CREATE TABLE %[1]s (d int, a int PRIMARY KEY, b text DEFAULT lower('X') NOT NULL, v varchar(10) DEFAULT 'v',
  c text GENERATED ALWAYS AS (b || '!') STORED, n numeric(8,2) DEFAULT 1.5 CHECK (n > 0 AND a < 100000), e int,
  CONSTRAINT ck CHECK (length(b) > 0 AND v IS NOT NULL), UNIQUE (b, e));
CREATE INDEX %[1]s_x ON %[1]s (lower(b), (a + 1)) WHERE a > 0 AND b <> 'zz';
CREATE STATISTICS %[1]s_s ON a, (b || 'k') FROM %[1]s;
INSERT INTO %[1]s (a, b, e) SELECT g, 't' || g, g FROM generate_series(1, 20) g;
`, d.name)
	}
	setup.WriteString(`CREATE TABLE src (a int, b text); INSERT INTO src VALUES (1, 'x'), (2, 'y');
CREATE MATERIALIZED VIEW mv AS SELECT a, b FROM src; CREATE INDEX ON mv (lower(b)) WHERE a > 0;
CREATE TABLE gone (a int PRIMARY KEY, b int UNIQUE); CREATE STATISTICS gone_s ON a, b FROM gone;`)
	pg.SafePSQL("postgres", setup.String())
	pg.Stop("fast")

	g := tapnode.OpenGoopg(t, repo, "goopg", pg.DataDir())
	g.Start()
	for _, stmt := range []string{"TRUNCATE plain", "ALTER TABLE plain DROP COLUMN d", "ALTER TABLE plain ALTER e TYPE bigint",
		"ALTER TABLE plain DROP CONSTRAINT ck", "REINDEX TABLE plain", "DROP TABLE plain", "REFRESH MATERIALIZED VIEW mv", "DROP TABLE src CASCADE"} {
		g.SafePSQL("postgres", "BEGIN; "+stmt+"; ROLLBACK;")
	}
	for _, d := range ddl {
		if d.stmt != "" {
			g.SafePSQL("postgres", fmt.Sprintf(d.stmt, d.name))
		}
	}
	g.SafePSQL("postgres", "DROP TABLE gone; INSERT INTO src VALUES (3, 'z'); REFRESH MATERIALIZED VIEW mv")
	insert := func(n *tapnode.Node, a int, b string) {
		t.Helper()
		for _, d := range ddl {
			n.SafePSQL("postgres", fmt.Sprintf("INSERT INTO %s (a, b, e) VALUES (%d, '%s', %d)", d.name, a, b, a))
			if out, err := n.PSQL("postgres", fmt.Sprintf("INSERT INTO %s (a, b, e) VALUES (%d, '', 1)", d.name, a+1000)); err == nil {
				t.Errorf("%s: a row that breaks the CHECK got in: %s", d.name, out)
			}
		}
	}
	insert(g, 101, "GG")
	g.Stop("fast")
	g.Start() // what the restart reads must do as well
	insert(g, 102, "GH")
	g.Stop("fast")

	back := tapnode.ColdStartPG(t, g, "back")
	insert(back, 103, "PP")
	for _, d := range ddl {
		rows, extra := "GG|v|GG!|1.50|101\nGH|v|GH!|1.50|102\nPP|v|PP!|1.50|103", ""
		if d.name == "addcol" || d.name == "addvol" {
			extra = ", z"
			rows = strings.ReplaceAll(rows, "\n", "|4\n") + "|4"
		}
		// Through the expression index.
		got := back.SafePSQL("postgres", fmt.Sprintf(`SET enable_seqscan = off;
SELECT b, v, c, n, e%s FROM %s WHERE lower(b) IN ('gg', 'gh', 'pp') AND a > 0 AND b <> 'zz' ORDER BY a`, extra, d.name))
		if got = strings.TrimPrefix(got, "SET\n"); got != rows {
			t.Errorf("%s: PostgreSQL finds\n%s\nwant\n%s", d.name, got, rows)
		}
	}
	const catalogs = `SELECT count(*) FROM pg_index WHERE indrelid NOT IN (SELECT oid FROM pg_class) OR indexrelid NOT IN (SELECT oid FROM pg_class);
SELECT count(*) FROM pg_statistic_ext WHERE stxrelid NOT IN (SELECT oid FROM pg_class);
SELECT count(*) FROM pg_constraint WHERE conrelid <> 0 AND conrelid NOT IN (SELECT oid FROM pg_class);
SELECT conrelid::regclass, pg_get_constraintdef(oid) FROM pg_constraint WHERE conrelid IN ('dropcol'::regclass, 'chk'::regclass, 'nopk'::regclass, 'rencol'::regclass) AND contype IN ('p', 'c', 'u') ORDER BY conrelid::regclass::text, 2;
SELECT count(*) FROM pg_index WHERE pg_get_indexdef(indexrelid) IS NULL;
SELECT stxkeys FROM pg_statistic_ext WHERE stxrelid = 'dropcol'::regclass;
ANALYZE; REINDEX DATABASE postgres; REFRESH MATERIALIZED VIEW mv; SELECT * FROM mv ORDER BY a;`
	const want = `0
0
0
chk|CHECK (((length(b) > 0) AND (v IS NOT NULL)))
chk|CHECK (((n > (0)::numeric) AND (a < 100000)))
chk|CHECK ((e > 0))
chk|PRIMARY KEY (a)
chk|UNIQUE (b, e)
dropcol|CHECK (((length(b) > 0) AND (v IS NOT NULL)))
dropcol|CHECK (((n > (0)::numeric) AND (a < 100000)))
dropcol|PRIMARY KEY (a)
dropcol|UNIQUE (b, e)
nopk|CHECK (((length(b) > 0) AND (v IS NOT NULL)))
nopk|CHECK (((n > (0)::numeric) AND (a < 100000)))
nopk|UNIQUE (b, e)
rencol|CHECK (((length(b) > 0) AND (v IS NOT NULL)))
rencol|CHECK (((n > (0)::numeric) AND (a < 100000)))
rencol|PRIMARY KEY (a)
rencol|UNIQUE (b, e)
0
1
1|x
2|y
3|z`
	if got := back.SafePSQL("postgres", catalogs); got != want {
		t.Errorf("catalogs:\n%s\nwant\n%s", got, want)
	}
}

// TestPort_ViewsOfPGDataDir: the rules of PostgreSQL's views when goopg renames
// or drops a column of the table below, and views goopg cannot read.
func TestPort_ViewsOfPGDataDir(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	pg := tapnode.NewPG(t, repo, "pg", "--encoding=UTF8", "--locale=C")
	pg.Start()
	pg.SafePSQL("postgres", `CREATE TABLE b (d int, a int, x int, t text); INSERT INTO b VALUES (100, 1, 10, 'one'), (200, 2, 20, 'two');
CREATE TABLE o (a int, y int); INSERT INTO o VALUES (1, 7), (3, 9);
CREATE SCHEMA s; CREATE TABLE s.k (d int, p int, q int); INSERT INTO s.k VALUES (4, 5, 6);
CREATE VIEW plain AS SELECT a, x FROM b WHERE a > 0;
CREATE VIEW aliased AS SELECT a, x FROM b AS z (p, a, x);
CREATE VIEW other AS SELECT q FROM s.k;
CREATE VIEW joined AS SELECT b.x, o.y, b.t FROM b JOIN o ON b.a = o.a;
CREATE VIEW merged AS SELECT a, y, x, t FROM o LEFT JOIN b USING (a);
CREATE VIEW twice AS SELECT q1.x, q2.t, o.y FROM (b q1 JOIN b q2 USING (a)) FULL JOIN o ON o.a = q2.a;
CREATE VIEW sub AS SELECT a, (SELECT max(x) FROM b b2 WHERE b2.a = o.a) m FROM o;
CREATE VIEW cte AS WITH q AS (SELECT a, x FROM b) SELECT * FROM q UNION ALL SELECT y, a FROM o;
CREATE VIEW grouped AS SELECT x, count(*) FROM b GROUP BY x HAVING count(*) > 0;
CREATE VIEW win AS SELECT x, row_number() OVER (ORDER BY a DESC) FROM b;
CREATE VIEW lim AS SELECT DISTINCT ON (a) a, t FROM b ORDER BY a, x LIMIT 5;
CREATE MATERIALIZED VIEW mat AS SELECT a, x FROM b;
CREATE VIEW uses AS SELECT d FROM b;`)
	views := []string{"plain", "aliased", "other", "mat", "joined", "merged", "twice", "sub", "cte", "grouped", "win", "lim"}
	const readable = 4 // of these, by goopg
	rows := func(n *tapnode.Node, views []string) string {
		var out strings.Builder
		for _, v := range views {
			fmt.Fprintf(&out, "%s:\n%s\n", v, n.SafePSQL("postgres", "SELECT * FROM "+v+" ORDER BY 1, 2"))
		}
		return out.String()
	}
	views2 := func(views []string) []string { // "other" has one column
		out := append([]string(nil), views...)
		for i, v := range out {
			if v == "other" {
				out[i] = "(SELECT q, q AS q2 FROM other) x"
			}
		}
		return out
	}
	want := rows(pg, views2(views))
	wantReadable := rows(pg, views2(views[:readable]))
	pg.Stop("fast")

	g := tapnode.OpenGoopg(t, repo, "goopg", pg.DataDir())
	g.Start()
	if out, err := g.PSQL("postgres", "ALTER TABLE b DROP COLUMN d"); err == nil || !strings.Contains(out+err.Error(), "view uses depends on column d of table b") {
		t.Errorf("DROP COLUMN of a column that a view uses: %s, %v", out, err)
	}
	g.SafePSQL("postgres", "DROP VIEW uses; ALTER TABLE b DROP COLUMN d; ALTER TABLE s.k DROP COLUMN d; ALTER TABLE b RENAME x TO xx")
	for range 2 {
		if got := rows(g, views2(views[:readable])); got != wantReadable {
			t.Errorf("goopg:\n%s\nwant\n%s", got, wantReadable)
		}
		for _, v := range views[readable:] {
			if out, err := g.PSQL("postgres", "SELECT * FROM "+v); err == nil {
				t.Errorf("view %s, which goopg cannot read, gives %q", v, out)
			}
		}
		g.Stop("fast")
		g.Start()
	}
	g.Stop("fast")

	back := tapnode.ColdStartPG(t, g, "back")
	back.SafePSQL("postgres", "REFRESH MATERIALIZED VIEW mat")
	if got := rows(back, views2(views)); got != want {
		t.Errorf("PostgreSQL:\n%s\nbefore:\n%s", got, want)
	}
	for _, v := range views {
		back.SafePSQL("postgres", "SELECT pg_get_viewdef('"+v+"'::regclass)")
	}
}

// TestPort_DroppedColumnOfPGDataDir: goopg has no dropped columns, and would
// read and write the rows of a table with one wrongly.
func TestPort_DroppedColumnOfPGDataDir(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	pg := tapnode.NewPG(t, repo, "pg", "--encoding=UTF8", "--locale=C")
	pg.Start()
	pg.SafePSQL("postgres", `CREATE TABLE t (d int, a int, x int); INSERT INTO t VALUES (9, 1, 10); ALTER TABLE t DROP d; INSERT INTO t VALUES (2, 20);
CREATE TABLE p (a int, x int) PARTITION BY LIST (a); CREATE TABLE p1 (a int, d int, x int); INSERT INTO p1 VALUES (1, 2, 3); ALTER TABLE p1 DROP d;
ALTER TABLE p ATTACH PARTITION p1 FOR VALUES IN (1); CREATE TABLE ok (a int); INSERT INTO ok VALUES (7);`)
	pg.Stop("fast")
	g := tapnode.OpenGoopg(t, repo, "goopg", pg.DataDir())
	g.Start()
	for _, stmt := range []string{"TABLE t", "SELECT count(*) FROM p", "INSERT INTO t VALUES (3, 30)", "INSERT INTO p VALUES (1, 4)", "UPDATE t SET x = 1",
		"DELETE FROM t", "COPY t TO STDOUT", "CREATE INDEX ON t (x)", "ALTER TABLE t ADD y int", "GRANT SELECT (x) ON t TO PUBLIC", "GRANT SELECT ON t TO PUBLIC"} {
		if out, err := g.PSQL("postgres", stmt); err == nil || !strings.Contains(out+err.Error(), "has a column that a PostgreSQL server dropped") {
			t.Errorf("%s: %s, %v", stmt, out, err)
		}
	}
	g.SafePSQL("postgres", "ANALYZE; VACUUM; INSERT INTO ok VALUES (8)")
	g.Stop("fast")
	back := tapnode.ColdStartPG(t, g, "back")
	if got, want := back.SafePSQL("postgres", "SELECT * FROM t ORDER BY a; SELECT * FROM p; SELECT * FROM ok ORDER BY a"), "1|10\n2|20\n1|3\n7\n8"; got != want {
		t.Errorf("PostgreSQL:\n%s", got)
	}
}
