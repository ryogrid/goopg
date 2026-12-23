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
		{"idx", "CREATE INDEX ON %s (e)"},
		{"reidx", "REINDEX TABLE %s"},
		{"def", "ALTER TABLE %s ALTER COLUMN e SET DEFAULT 5"},
		{"chk", "ALTER TABLE %s ADD CONSTRAINT more CHECK (e > 0)"},
		{"nn", "ALTER TABLE %s ALTER COLUMN e SET NOT NULL"},
		{"nopk", "ALTER TABLE %[1]s DROP CONSTRAINT %[1]s_pkey"},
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
		if d.name == "addcol" {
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
SELECT conrelid::regclass, pg_get_constraintdef(oid) FROM pg_constraint WHERE conrelid IN ('dropcol'::regclass, 'chk'::regclass, 'nopk'::regclass) AND contype IN ('p', 'c', 'u') ORDER BY conrelid::regclass::text, 2;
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
0
1
1|x
2|y
3|z`
	if got := back.SafePSQL("postgres", catalogs); got != want {
		t.Errorf("catalogs:\n%s\nwant\n%s", got, want)
	}
}
