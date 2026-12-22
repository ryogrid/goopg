package testport

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_ForeignTableHasNoLocalStorage: a foreign table whose wrapper has no
// handler is refused everywhere with PostgreSQL's error, alone, as a partition
// and as an inheritance child; it owns no file, and stays foreign after a
// restart.
func TestPort_ForeignTableHasNoLocalStorage(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping cluster test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "main")
	n.Start()
	n.SafePSQL("postgres", `CREATE FOREIGN DATA WRAPPER w; CREATE SERVER s FOREIGN DATA WRAPPER w;
CREATE FOREIGN TABLE ft (a int, b text) SERVER s;
CREATE FOREIGN TABLE ft2 (a int, b text) SERVER s;
CREATE FUNCTION h() RETURNS fdw_handler LANGUAGE c AS 'x', 'y';
CREATE FOREIGN DATA WRAPPER wh HANDLER h; CREATE SERVER sh FOREIGN DATA WRAPPER wh;
CREATE FOREIGN TABLE fh (a int) SERVER sh;
CREATE TABLE par (a int, b text) PARTITION BY LIST (a);
CREATE TABLE par1 PARTITION OF par FOR VALUES IN (1);
CREATE FOREIGN TABLE par2 PARTITION OF par FOR VALUES IN (2) SERVER s;
CREATE TABLE pk (a int PRIMARY KEY, b text) PARTITION BY LIST (a);
CREATE TABLE uq (a int UNIQUE, b text) PARTITION BY LIST (a);
CREATE TABLE inh (a int, b text);
CREATE FOREIGN TABLE inhc () INHERITS (inh) SERVER s;
CREATE FUNCTION tf() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RETURN NEW; END';
INSERT INTO par VALUES (1, 'one');
CREATE VIEW v AS SELECT * FROM ft;
CREATE TABLE nodata AS SELECT * FROM ft WITH NO DATA;
CREATE MATERIALIZED VIEW mvnd AS SELECT * FROM ft WITH NO DATA;
CREATE INDEX ON par (b);
TRUNCATE ONLY inh; DELETE FROM ONLY inh; SELECT * FROM ONLY inh;
ALTER FOREIGN TABLE ft2 ADD COLUMN c int NOT NULL, ALTER COLUMN a TYPE bigint, DROP COLUMN b;`)

	row := filepath.Join(t.TempDir(), "row.csv")
	if err := os.WriteFile(row, []byte("2,two\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	const noHandler = `55000: foreign-data wrapper "w" has no handler`
	kind := func(msg string) string {
		return msg + "\nDETAIL:  This operation is not supported for foreign tables."
	}
	check := func(sql, want string) {
		t.Helper()
		_, stderr, _ := n.PSQLCommands(n.ConnStr(), `\set VERBOSITY verbose`, sql)
		if !strings.Contains(stderr, want) {
			t.Errorf("%s\n got %q\nwant %q", sql, stderr, want)
		}
	}
	for _, sql := range []string{
		"SELECT * FROM ft", "SELECT max(a) FROM ft", "SELECT * FROM v", "EXPLAIN SELECT * FROM ft",
		"INSERT INTO ft VALUES (1, 'x')", "INSERT INTO ft VALUES (1, 'x') ON CONFLICT DO NOTHING",
		"UPDATE ft SET a = 1", "DELETE FROM ft", "TRUNCATE ft",
		"COPY ft FROM '/dev/null'", "COPY (SELECT * FROM ft) TO STDOUT",
		"ANALYZE ft", "CREATE TABLE t AS SELECT * FROM ft", "CREATE MATERIALIZED VIEW mv AS SELECT * FROM ft",
		"REFRESH MATERIALIZED VIEW mvnd",
		"SELECT * FROM par", "SELECT max(a) FROM par", "SELECT * FROM par2", "INSERT INTO par VALUES (2, 'two')",
		"UPDATE par SET b = 'z'", "DELETE FROM par", "TRUNCATE par", "ANALYZE par",
		"MERGE INTO par USING (SELECT 1 AS x) q ON par.a = q.x WHEN MATCHED THEN DELETE",
		"COPY par FROM '" + row + "' (FORMAT csv)",
		"SELECT * FROM inh", "SELECT min(a) FROM inh", "UPDATE inh SET a = 1", "DELETE FROM inh", "ANALYZE inh", "TRUNCATE inh",
	} {
		check(sql, noHandler)
	}
	for _, c := range [][2]string{
		{"SELECT * FROM fh", "did not return an FdwRoutine struct"},
		{"MERGE INTO ft USING (SELECT 1 AS x) q ON ft.a = q.x WHEN MATCHED THEN DELETE", kind(`0A000: cannot execute MERGE on relation "ft"`)},
		{"COPY ft TO STDOUT", "42809: cannot copy from foreign table \"ft\"\nHINT:  Try the COPY (SELECT ...) TO variant."},
		{"COPY ft FROM '/dev/null' (FREEZE)", "0A000: cannot perform COPY FREEZE on a foreign table"},
		{"BEGIN; LOCK TABLE ft", kind(`42809: cannot lock relation "ft"`)},
		{"CREATE INDEX ON ft (a)", kind(`42809: cannot create index on relation "ft"`)},
		{"REINDEX TABLE ft", `42809: "ft" is not a table or materialized view`},
		{"CLUSTER ft", `42809: "ft" is not a table or materialized view`},
		{"VACUUM ft", `skipping "ft" --- cannot vacuum non-tables or special system tables`},
		{"CREATE RULE r AS ON INSERT TO ft DO INSTEAD NOTHING", kind(`42809: relation "ft" cannot have rules`)},
		{"CREATE POLICY p ON ft", `42809: "ft" is not a table`},
		{"CREATE PUBLICATION pb FOR TABLE ft", kind(`22023: cannot add relation "ft" to publication`)},
		{"CREATE CONSTRAINT TRIGGER tr AFTER INSERT ON ft FOR EACH ROW EXECUTE FUNCTION tf()", "42809: \"ft\" is a foreign table\nDETAIL:  Foreign tables cannot have constraint triggers."},
		{"CREATE TRIGGER tr AFTER INSERT ON ft REFERENCING NEW TABLE AS n FOR EACH STATEMENT EXECUTE FUNCTION tf()", "42809: \"ft\" is a foreign table\nDETAIL:  Triggers on foreign tables cannot have transition tables."},
		{"SELECT * FROM ft TABLESAMPLE SYSTEM (10)", "0A000: TABLESAMPLE clause can only be applied to tables and materialized views"},
		{"ALTER FOREIGN TABLE ft ADD PRIMARY KEY (a)", "0A000: primary key constraints are not supported on foreign tables"},
		{"ALTER FOREIGN TABLE ft ADD UNIQUE (a)", "0A000: unique constraints are not supported on foreign tables"},
		{"ALTER FOREIGN TABLE ft ADD FOREIGN KEY (a) REFERENCES pk (a)", "0A000: foreign key constraints are not supported on foreign tables"},
		{"ALTER TABLE ft SET (fillfactor = 10)", kind(`42809: ALTER action SET cannot be performed on relation "ft"`)},
		{"CREATE TABLE fk (a int REFERENCES ft (a))", `42809: referenced relation "ft" is not a table`},
		{"CREATE UNIQUE INDEX ON par (a)", "42809: cannot create unique index on partitioned table \"par\"\nDETAIL:  Table \"par\" contains partitions that are foreign tables."},
		{"CREATE FOREIGN TABLE pk1 PARTITION OF pk FOR VALUES IN (1) SERVER s", "42809: cannot create foreign partition of partitioned table \"pk\"\nDETAIL:  Table \"pk\" contains indexes that are unique."},
		{"ALTER TABLE uq ATTACH PARTITION ft FOR VALUES IN (1)", "42809: cannot attach foreign table \"ft\" as partition of partitioned table \"uq\"\nDETAIL:  Partitioned table \"uq\" contains unique indexes."},
		{"SET restrict_nonsystem_relation_kind = 'view, foreign-table'; SELECT * FROM ft", "55000: access to non-system foreign table is restricted"},
	} {
		check(c[0], c[1])
	}

	const state = `SELECT relname, relkind, relfilenode, reltoastrelid, coalesce(pg_relation_filepath(oid), '-') FROM pg_class
WHERE relname IN ('ft', 'par2', 'inhc') ORDER BY 1`
	want := "ft|f|0|0|-\ninhc|f|0|0|-\npar2|f|0|0|-"
	if got := strings.TrimSpace(n.SafePSQL("postgres", state)); got != want {
		t.Errorf("before the restart:\n%s\nwant\n%s", got, want)
	}
	n.SafePSQL("postgres", "VACUUM")
	check("ANALYZE", noHandler) // inh has a foreign child
	n.Restart()
	if got := strings.TrimSpace(n.SafePSQL("postgres", state)); got != want {
		t.Errorf("after the restart:\n%s\nwant\n%s", got, want)
	}
	check("SELECT * FROM ft", noHandler)
	check("SELECT * FROM par", noHandler)
	if got := strings.TrimSpace(n.SafePSQL("postgres", "SELECT attname, atttypid::regtype FROM pg_attribute WHERE attrelid = 'ft2'::regclass AND attnum > 0 AND NOT attisdropped ORDER BY attnum")); got != "a|bigint\nc|integer" {
		t.Errorf("columns of ft2: %q", got)
	}
}
