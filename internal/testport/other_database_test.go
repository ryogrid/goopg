package testport

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const otherDatabaseScript = `\set VERBOSITY verbose
\set SHOW_CONTEXT never
\pset null NULL
CREATE FUNCTION note() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE NOTICE '% % %', tg_name, tg_op, new; RETURN new; END $$;
CREATE TABLE dt (a int); CREATE CONSTRAINT TRIGGER later AFTER INSERT ON dt DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION note();
BEGIN; INSERT INTO dt VALUES (1); SELECT 'before commit'; COMMIT;
BEGIN; INSERT INTO dt VALUES (2); SET CONSTRAINTS ALL IMMEDIATE; SELECT 'after'; COMMIT;
CREATE TABLE q (a int, b int, id int GENERATED ALWAYS AS IDENTITY, s serial) PARTITION BY RANGE (a);
CREATE TABLE q1 PARTITION OF q FOR VALUES FROM (0) TO (10) PARTITION BY RANGE (b);
CREATE TABLE q11 PARTITION OF q1 FOR VALUES FROM (0) TO (10); CREATE TABLE q12 PARTITION OF q1 DEFAULT;
INSERT INTO q VALUES (1, 1), (2, 20) RETURNING tableoid::regclass, *;
INSERT INTO q VALUES (3, 1, DEFAULT, DEFAULT) RETURNING *;
INSERT INTO q11 VALUES (11, 1);
INSERT INTO q11 VALUES (1, 11);
UPDATE q11 SET a = 12;
BEGIN; ALTER TABLE q1 DETACH PARTITION q11; ROLLBACK;
CREATE TABLE q2 (LIKE q INCLUDING DEFAULTS); BEGIN; ALTER TABLE q ATTACH PARTITION q2 FOR VALUES FROM (20) TO (30); COMMIT;
ALTER TABLE q2 DROP COLUMN b; ALTER TABLE q11 ALTER a TYPE bigint; ALTER TABLE q2 RENAME b TO c;
CREATE TABLE par (a int, b int NOT NULL); CREATE TABLE chi (c int) INHERITS (par); ALTER TABLE chi DROP COLUMN b; ALTER TABLE ONLY par RENAME b TO bb;
CREATE TABLE alone (a int, b int NOT NULL); BEGIN; ALTER TABLE alone INHERIT par; COMMIT; ALTER TABLE alone DROP COLUMN b;
CREATE TABLE h (a int) PARTITION BY HASH (a); CREATE TABLE h0 PARTITION OF h FOR VALUES WITH (MODULUS 2, REMAINDER 0); CREATE TABLE h1 PARTITION OF h FOR VALUES WITH (MODULUS 2, REMAINDER 1);
INSERT INTO h SELECT generate_series(1, 20); SELECT tableoid::regclass, count(*) FROM h GROUP BY 1 ORDER BY 1; SELECT count(*) FROM generate_series(1, 20) g WHERE satisfies_hash_partition('h'::regclass, 2, 0, g);
CREATE TEMP TABLE oc (a int) ON COMMIT DELETE ROWS; BEGIN; INSERT INTO oc VALUES (1); SELECT count(*) FROM oc; COMMIT; SELECT count(*) FROM oc;
BEGIN; CREATE TEMP TABLE od (a int) ON COMMIT DROP; COMMIT; SELECT count(*) FROM od;
CREATE TABLE k (id int PRIMARY KEY, u text UNIQUE, v int); CREATE TABLE f (id int REFERENCES k ON DELETE CASCADE, z serial);
INSERT INTO k SELECT g, g, g FROM generate_series(1, 500) g; INSERT INTO f (id) VALUES (1), (DEFAULT) RETURNING *;
SELECT relname, relhasindex, relkind FROM pg_class WHERE relname IN ('k', 'f', 'k_pkey') ORDER BY 1;
SELECT conname, pg_get_constraintdef(oid) FROM pg_constraint WHERE conrelid IN ('k'::regclass, 'f'::regclass) AND contype <> 'n' ORDER BY 1;
SELECT pg_indexes_size('k') > 0, pg_total_relation_size('k') > pg_table_size('k'), pg_relation_size('k') > 0, pg_index_has_property('k_pkey'::regclass, 'clusterable'), pg_index_column_has_property('k_pkey'::regclass, 1, 'asc');
SELECT has_table_privilege('k', 'select'), has_table_privilege('k'::regclass::oid, 'insert'), has_column_privilege('k', 'id', 'select');
CREATE SCHEMA own; SELECT has_schema_privilege('own', 'usage');
CREATE STATISTICS st ON id, v FROM k; SELECT pg_get_statisticsobjdef(oid) FROM pg_statistic_ext;
CREATE DOMAIN dd AS int DEFAULT 5 CHECK (value > 0); CREATE TABLE dtab (a int, d dd); INSERT INTO dtab (a) VALUES (1) RETURNING *; CREATE VIEW dv AS SELECT * FROM dtab; INSERT INTO dv (a) VALUES (2) RETURNING *;
CREATE SEQUENCE sq; SELECT nextval('sq'), nextval('sq'::regclass), nextval('sq'::regclass::oid), currval('sq'), setval('sq', 9), lastval();
CREATE TABLE lacks (a int); CREATE TABLE typ (a text, b int); CREATE TABLE nul (a int, b int);
BEGIN; ALTER TABLE lacks INHERIT par; ROLLBACK; ALTER TABLE lacks INHERIT par; ALTER TABLE typ INHERIT par; ALTER TABLE nul INHERIT par; SELECT count(*) FROM pg_attribute WHERE attrelid = 'lacks'::regclass AND attnum > 0;
CREATE TABLE gen (a int, b int NOT NULL GENERATED ALWAYS AS (a) STORED); ALTER TABLE gen INHERIT par; CREATE TABLE gpar (a int, b int GENERATED ALWAYS AS (a) VIRTUAL); ALTER TABLE gen INHERIT gpar; CREATE TABLE plain (a int, b int); ALTER TABLE plain INHERIT gpar;
BEGIN; CREATE TABLE late (a int, b int NOT NULL); ALTER TABLE late INHERIT par; COMMIT; INSERT INTO late VALUES (7, 8);
CREATE TABLE p2 (a int, z int); CREATE TABLE c2 (z int, a int); CREATE TABLE gone (a int) INHERITS (p2); INSERT INTO c2 VALUES (100, 1); INSERT INTO gone VALUES (5, 500);
ALTER TABLE c2 INHERIT p2; ALTER TABLE c2 INHERIT p2; ALTER TABLE p2 INHERIT p2; ALTER TABLE p2 INHERIT c2; ALTER TABLE c2 DROP a; ALTER TABLE c2 NO INHERIT par; ALTER TABLE c2 INHERIT q; ALTER TABLE q INHERIT p2; ALTER TABLE q11 NO INHERIT q1; ALTER TABLE q11 INHERIT p2; ALTER TABLE c2 INHERIT q11;
BEGIN; ALTER TABLE gone NO INHERIT p2; ROLLBACK; SELECT * FROM p2 ORDER BY 1; BEGIN; ALTER TABLE gone NO INHERIT p2; ALTER TABLE gone INHERIT p2; ALTER TABLE gone INHERIT p2; ROLLBACK;
BEGIN; ALTER TABLE gone NO INHERIT p2; ALTER TABLE gone NO INHERIT p2; ROLLBACK; BEGIN; ALTER TABLE gone NO INHERIT p2; SAVEPOINT s; ALTER TABLE gone INHERIT p2; ROLLBACK TO s; ALTER TABLE gone ADD k int; COMMIT; ALTER TABLE gone DROP z;
SELECT inhrelid::regclass, inhparent::regclass, inhseqno FROM pg_inherits WHERE inhparent IN ('p2'::regclass, 'par'::regclass) ORDER BY 1; SELECT classid::regclass, objid::regclass, refobjid::regclass, deptype FROM pg_depend WHERE refobjid IN ('p2'::regclass, 'par'::regclass) AND classid = 'pg_class'::regclass ORDER BY 2;
CREATE TABLE trg (a int, z int); CREATE TRIGGER tt AFTER INSERT ON trg REFERENCING NEW TABLE AS n FOR EACH ROW EXECUTE FUNCTION note(); ALTER TABLE trg INHERIT p2;
SELECT conname, conislocal, coninhcount FROM pg_constraint WHERE conrelid IN ('late'::regclass, 'alone'::regclass) ORDER BY 1; ALTER TABLE alone NO INHERIT par; ALTER TABLE alone DROP b;
SELECT * FROM q ORDER BY a, b; SELECT * FROM par ORDER BY 1; DELETE FROM k WHERE id = 1; SELECT count(*) FROM f;
`

// TestPort_OtherDatabase runs the same statements in database postgres and in
// another one. Code that looks up an object by OID without the database finds
// it in postgres only, and silently does nothing in the other.
func TestPort_OtherDatabase(t *testing.T) {
	c := newRewriteCluster(t, "other-database")
	mustSQL(t, c, `CREATE DATABASE other`)
	file := filepath.Join(t.TempDir(), "script.sql")
	if err := os.WriteFile(file, []byte(otherDatabaseScript), 0o600); err != nil {
		t.Fatal(err)
	}
	const again = `SELECT * FROM p2 ORDER BY 1; SELECT inhrelid::regclass, inhparent::regclass, inhseqno FROM pg_inherits WHERE inhparent IN ('p2'::regclass, 'par'::regclass) ORDER BY 1; ALTER TABLE c2 DROP z; ALTER TABLE p2 ADD IF NOT EXISTS n int; SELECT * FROM par ORDER BY 1; SELECT * FROM q ORDER BY a, b; INSERT INTO q11 VALUES (11, 1); ALTER TABLE late DROP b; ALTER TABLE q2 DROP b; DELETE FROM k WHERE id = 2;
INSERT INTO f VALUES (2); INSERT INTO dt VALUES (3); INSERT INTO dtab (a) VALUES (3) RETURNING *; SELECT nextval('sq') > 9`
	run := func(db string) string {
		res, _ := c.PSQL("-d", db, "-X", "-At", "-q", "-f", file)
		return res.Stdout + "---\n" + psqlLineNumber.ReplaceAllString(res.Stderr, "")
	}
	same := func(want, got []string) {
		t.Helper()
		for i := range want {
			if i >= len(got) || got[i] != want[i] {
				t.Fatalf("in postgres:\n%s\nin other:\n%s", strings.Join(want[max(0, i-3):min(len(want), i+8)], "\n"), strings.Join(got[min(len(got), max(0, i-3)):min(len(got), i+8)], "\n"))
			}
		}
	}
	want := strings.Split(run("postgres"), "\n")
	if len(want) < 40 {
		t.Fatalf("the script did not run: %q", want)
	}
	t.Logf("%s", strings.Join(want, "\n"))
	same(want, strings.Split(run("other"), "\n"))
	for _, kill := range []bool{false, true} {
		restartAfter(t, c, kill)
		if err := os.WriteFile(file, []byte("\\set SHOW_CONTEXT never\n"+strings.ReplaceAll(again, "; ", ";\n")), 0o600); err != nil {
			t.Fatal(err)
		}
		want := strings.Split(run("postgres"), "\n")
		t.Logf("kill=%v\n%s", kill, strings.Join(want, "\n"))
		same(want, strings.Split(run("other"), "\n"))
	}
}
