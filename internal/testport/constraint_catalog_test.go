package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_ConstraintsForPostgres: PostgreSQL finds the constraints in a data
// directory of goopg as it writes them itself, and its own ALTER TABLE changes
// them.
func TestPort_ConstraintsForPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	const setup = `CREATE TABLE a (id int PRIMARY KEY, u int UNIQUE, v text);
CREATE TABLE b (id int, u int, CONSTRAINT bp PRIMARY KEY (u, id));
CREATE TABLE c (id int); ALTER TABLE c ADD PRIMARY KEY (id);
CREATE TABLE d (id int NOT NULL); CREATE UNIQUE INDEX di ON d (id); ALTER TABLE d ADD CONSTRAINT dp PRIMARY KEY USING INDEX di;
CREATE TABLE e (id int PRIMARY KEY, x int); ALTER TABLE e DROP CONSTRAINT e_pkey; ALTER TABLE e ADD PRIMARY KEY (x);
CREATE TABLE f (id int PRIMARY KEY, u int CONSTRAINT fu UNIQUE); ALTER TABLE f RENAME id TO idd; ALTER INDEX f_pkey RENAME TO ff; ALTER TABLE f RENAME CONSTRAINT fu TO fuu; ALTER TABLE f ADD z int;
CREATE TABLE p (id int PRIMARY KEY) PARTITION BY RANGE (id); CREATE TABLE p1 PARTITION OF p FOR VALUES FROM (0) TO (9);
CREATE TABLE p2 (id int NOT NULL); ALTER TABLE p ATTACH PARTITION p2 FOR VALUES FROM (10) TO (20);
CREATE SCHEMA s1; CREATE TABLE s1.x (id int PRIMARY KEY);
BEGIN; CREATE TABLE gone (id int PRIMARY KEY); ROLLBACK; BEGIN; ALTER TABLE a DROP CONSTRAINT a_pkey; ROLLBACK;
CREATE TABLE dd (id int PRIMARY KEY DEFERRABLE INITIALLY DEFERRED); CREATE TABLE l (LIKE a INCLUDING ALL);`
	const show = `SELECT conrelid::regclass, conname, contype, conkey, conindid::regclass, condeferrable, condeferred, pg_get_constraintdef(oid)
FROM pg_constraint WHERE conrelid >= 16384 AND contype <> 'n' ORDER BY conrelid::regclass::text, conname`
	pg := tapnode.NewPG(t, repo, "pg")
	pg.Start()
	n := tapnode.NewGoopg(t, repo, "constraints")
	n.Start()
	for _, db := range []string{"postgres", "other"} {
		if db == "other" {
			pg.SafePSQL("postgres", "CREATE DATABASE other")
			n.SafePSQL("postgres", "CREATE DATABASE other")
		}
		pg.SafePSQL(db, setup)
		n.SafePSQL(db, setup)
		for _, reindex := range []string{"REINDEX INDEX CONCURRENTLY a_u_key", "REINDEX TABLE CONCURRENTLY dd"} {
			pg.SafePSQL(db, reindex)
			n.SafePSQL(db, reindex)
		}
	}
	want := pg.SafePSQL("postgres", show)
	check := func(n *tapnode.Node, when string) {
		t.Helper()
		for _, db := range []string{"postgres", "other"} {
			if got := n.SafePSQL(db, show); got != want {
				t.Errorf("%s, %s:\n%s\nwant\n%s", when, db, got, want)
			}
		}
	}
	check(n, "before the restart")
	n.Restart()
	check(n, "after the restart")
	n.Stop("fast")
	back := tapnode.ColdStartPG(t, n, "back")
	check(back, "PostgreSQL")
	if got := back.SafePSQL("postgres", "ALTER TABLE a DROP CONSTRAINT a_pkey; ALTER TABLE b RENAME CONSTRAINT bp TO b2; SELECT count(*) FROM pg_class WHERE relname IN ('a_pkey', 'b2')"); got != "1" {
		t.Errorf("a_pkey and b2: %s, want one", got)
	}
}

// TestPort_DropByPostgres: PostgreSQL's DROP on a data directory of goopg takes
// with it what belongs to a table, and goopg's own DROP leaves nothing for it.
func TestPort_DropByPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "drop")
	n.Start()
	const setup = `CREATE FUNCTION f() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN RETURN new; END$$; CREATE TYPE mood AS ENUM ('a', 'b'); CREATE SCHEMA s1;
CREATE TABLE a (id int PRIMARY KEY, b int, c int DEFAULT 7, d int GENERATED ALWAYS AS (b + 1) STORED, e text DEFAULT 'x', m mood);
CREATE INDEX a1 ON a (b); CREATE INDEX a2 ON a ((b + c)); CREATE INDEX a3 ON a (b) WHERE c > 1; CREATE UNIQUE INDEX a4 ON a (e);
CREATE TRIGGER t1 BEFORE INSERT ON a FOR EACH ROW EXECUTE FUNCTION f(); CREATE TRIGGER t2 BEFORE UPDATE OF b ON a FOR EACH ROW EXECUTE FUNCTION f();
CREATE TRIGGER t3 BEFORE INSERT ON a FOR EACH ROW EXECUTE FUNCTION f(); DROP TRIGGER t3 ON a; DROP INDEX a1; ALTER TABLE a ALTER e SET DEFAULT 'y';
CREATE TABLE b (id int PRIMARY KEY); DROP TABLE b; CREATE VIEW v AS SELECT 1 AS a; DROP VIEW v; CREATE MATERIALIZED VIEW mv AS SELECT 1 AS a; DROP MATERIALIZED VIEW mv;
CREATE TABLE c (x int, id int PRIMARY KEY, y int CONSTRAINT cy UNIQUE); ALTER TABLE c DROP CONSTRAINT cy; ALTER TABLE c DROP COLUMN x;
CREATE TABLE p (id int, k int, PRIMARY KEY (k)) PARTITION BY RANGE (k); CREATE TABLE p1 PARTITION OF p FOR VALUES FROM (0) TO (9); CREATE INDEX ON p (id);
CREATE TABLE p2 PARTITION OF p FOR VALUES FROM (10) TO (19); ALTER TABLE p DETACH PARTITION p2;
CREATE TABLE q (a int); CREATE TABLE q1 () INHERITS (q); CREATE TABLE s1.k (id int UNIQUE); ALTER TABLE s1.k SET SCHEMA public;
BEGIN; DROP TABLE c; DROP INDEX a4; DROP TRIGGER t1 ON a; ROLLBACK; BEGIN; CREATE TABLE r (id int PRIMARY KEY); ROLLBACK; BEGIN; DROP TABLE k; COMMIT; REINDEX INDEX CONCURRENTLY a4;`
	n.SafePSQL("postgres", "CREATE DATABASE other")
	n.SafePSQL("postgres", setup)
	n.SafePSQL("other", setup)
	n.Stop("fast")
	back := tapnode.ColdStartPG(t, n, "back")
	const dangling = `SELECT classid::regclass, objid, refclassid::regclass, refobjid FROM pg_depend, LATERAL (VALUES (classid, objid), (refclassid, refobjid)) AS o (class, id)
WHERE id >= 16384 AND NOT EXISTS (SELECT FROM pg_class WHERE class = 1259 AND oid = id UNION ALL SELECT FROM pg_type WHERE class = 1247 AND oid = id
UNION ALL SELECT FROM pg_constraint WHERE class = 2606 AND oid = id UNION ALL SELECT FROM pg_attrdef WHERE class = 2604 AND oid = id
UNION ALL SELECT FROM pg_trigger WHERE class = 2620 AND oid = id UNION ALL SELECT FROM pg_proc WHERE class = 1255 AND oid = id UNION ALL SELECT FROM pg_namespace WHERE class = 2615 AND oid = id);`
	for _, db := range []string{"postgres", "other"} {
		if got := back.SafePSQL(db, dangling); got != "" {
			t.Errorf("%s: goopg left dependencies of dropped objects:\n%s", db, got)
		}
		if _, err := back.PSQL(db, "DROP TYPE mood"); err == nil || !strings.Contains(err.Error(), "column m of table a depends on type mood") {
			t.Errorf("%s: DROP TYPE: %v", db, err)
		}
		back.SafePSQL(db, "ALTER TABLE a DROP COLUMN c; ALTER TABLE a DROP CONSTRAINT a_pkey")
		if got := back.SafePSQL(db, "SELECT string_agg(relname, ' ' ORDER BY relname) FROM pg_class WHERE relname ~ '^a'  AND oid >= 16384"); got != "a a4" {
			t.Errorf("%s: after DROP COLUMN c and DROP CONSTRAINT: %s", db, got)
		}
		if got := back.SafePSQL(db, `DROP TABLE a, c, p, p2; DROP TABLE q CASCADE;
SELECT relname FROM pg_class WHERE oid >= 16384 UNION ALL SELECT conname FROM pg_constraint WHERE oid >= 16384 UNION ALL SELECT tgname FROM pg_trigger
UNION ALL SELECT 'default' FROM pg_attrdef UNION ALL SELECT typname FROM pg_type WHERE oid >= 16384 AND typname NOT LIKE '%mood';`+dangling); got != "" {
			t.Errorf("%s: PostgreSQL's DROP TABLE left\n%s", db, got)
		}
	}
}
