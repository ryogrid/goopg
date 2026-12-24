package testport

import (
	"strings"
	"testing"

)

// The new name of an object can be taken, by the object itself too. Nothing may
// change then. The errors are PostgreSQL's.
func TestPort_RenameToTakenName(t *testing.T) {
	n := startLoopback(t)
	n.SafePSQL("postgres", `
		CREATE SCHEMA s1;
		CREATE TABLE t (a int, b int, CONSTRAINT pk PRIMARY KEY (a), CONSTRAINT ck CHECK (a > 0));
		CREATE TABLE kid (c int) INHERITS (t);
		INSERT INTO t VALUES (1, 2); INSERT INTO kid VALUES (3, 4, 5);
		CREATE VIEW v AS SELECT 1 AS x; CREATE MATERIALIZED VIEW mv AS SELECT 1 AS x; CREATE INDEX i ON t (b); CREATE SEQUENCE sq;
		CREATE TYPE te AS ENUM ('a'); CREATE TYPE tc AS (a int); CREATE DOMAIN td AS int CONSTRAINT dc CHECK (value > 0);
		CREATE FUNCTION f(int) RETURNS int LANGUAGE sql AS 'SELECT 1';
		CREATE AGGREGATE ag (int) (sfunc = int4pl, stype = int); CREATE AGGREGATE ag2 (int) (sfunc = int4pl, stype = int);
		CREATE COLLATION co FROM "C"; CREATE STATISTICS st ON a, b FROM t; CREATE STATISTICS st2 ON a, b FROM t;
		CREATE TABLE s1.v (a int); CREATE TABLE s1.w (a int); CREATE INDEX i ON s1.w (a); CREATE STATISTICS s1.st ON a, b FROM t;`)

	for _, c := range []struct{ sql, want string }{
		{"ALTER TABLE t RENAME TO t", `relation "t" already exists`},
		{"ALTER TABLE kid RENAME TO kid", `relation "kid" already exists`},
		{"ALTER MATERIALIZED VIEW mv RENAME TO mv", `relation "mv" already exists`},
		{"ALTER MATERIALIZED VIEW mv RENAME TO t", `relation "t" already exists`},
		{"ALTER VIEW v RENAME TO v", `relation "v" already exists`},
		{"ALTER INDEX i RENAME TO i", `relation "i" already exists`},
		{"ALTER INDEX i RENAME TO t", `relation "t" already exists`},
		{"ALTER SEQUENCE sq RENAME TO sq", `relation "sq" already exists`},
		{"ALTER SEQUENCE sq RENAME TO i", `relation "i" already exists`},
		{"ALTER TABLE t RENAME TO i", `relation "i" already exists`},
		{"ALTER TABLE t RENAME TO te", `type "te" already exists`},
		{"ALTER TABLE t RENAME a TO a", `column "a" of relation "kid" already exists`},
		{"ALTER TABLE t RENAME CONSTRAINT ck TO ck", `constraint "ck" for relation "kid" already exists`},
		{"ALTER TABLE t RENAME CONSTRAINT pk TO pk", `relation "pk" already exists`},
		{"ALTER TABLE t RENAME CONSTRAINT pk TO ck", `constraint "ck" for relation "t" already exists`},
		{"ALTER TYPE te RENAME TO te", `type "te" already exists`},
		{"ALTER TYPE te RENAME TO tc", `type "tc" already exists`},
		{"ALTER DOMAIN td RENAME TO te", `type "te" already exists`},
		{"ALTER DOMAIN td RENAME CONSTRAINT dc TO dc", `constraint "dc" for domain td already exists`},
		{"ALTER SCHEMA s1 RENAME TO s1", `schema "s1" already exists`},
		{"ALTER FUNCTION f(int) RENAME TO f", `function f(integer) already exists in schema "public"`},
		{"ALTER AGGREGATE ag(int) RENAME TO ag", `function ag(integer) already exists in schema "public"`},
		{"ALTER AGGREGATE ag(int) RENAME TO ag2", `function ag2(integer) already exists in schema "public"`},
		{"ALTER COLLATION co RENAME TO co", `already exists in schema "public"`},
		{"ALTER STATISTICS st RENAME TO st2", `statistics object "st2" already exists in schema "public"`},
		{"ALTER STATISTICS st SET SCHEMA s1", `statistics object "st" already exists in schema "s1"`},
		{"ALTER TABLE s1.v SET SCHEMA public", `relation "v" already exists in schema "public"`},
		{"ALTER TABLE s1.w SET SCHEMA public", `relation "i" already exists in schema "public"`},
	} {
		if _, out, _ := n.PSQLExit("postgres", c.sql); !strings.Contains(out, c.want) {
			t.Errorf("%s: %q, want %q", c.sql, out, c.want)
		}
		if _, out, _ := n.PSQLExit("postgres", "BEGIN; SAVEPOINT s; "+c.sql+"; ROLLBACK TO s; COMMIT;"); !strings.Contains(out, c.want) {
			t.Errorf("%s in a transaction: %q, want %q", c.sql, out, c.want)
		}
	}
	// The schema an object is in already.
	n.SafePSQL("postgres", `ALTER TABLE t SET SCHEMA public; ALTER VIEW v SET SCHEMA public; ALTER SEQUENCE sq SET SCHEMA public;`)

	const state = `SELECT relname, relnamespace::regnamespace FROM pg_class c JOIN pg_namespace n ON n.oid = relnamespace WHERE nspname IN ('public', 's1') AND relkind <> 'c' ORDER BY 1, 2;
		SELECT count(*), sum(a) FROM t; SELECT count(*) FROM kid; SELECT * FROM v; SELECT nextval('sq') > 0; SELECT 'a'::te, row(1)::tc, 1::td; SELECT f(1), ag(1), ag2(1);
		SELECT stxname, stxnamespace::regnamespace FROM pg_statistic_ext ORDER BY 1, 2; SELECT collname FROM pg_collation WHERE oid > 16383;`
	const want = "i|public\ni|s1\nkid|public\nmv|public\npk|public\nsq|public\nt|public\nv|public\nv|s1\nw|s1\n2|4\n1\n1\nt\na|(1)|1\n1|1|1\nst|public\nst|s1\nst2|public\nco"
	for _, when := range []string{"now", "after a restart"} {
		if got := n.SafePSQL("postgres", state); got != want {
			t.Errorf("%s:\n%s\nwant\n%s", when, got, want)
		}
		n.Restart()
	}
}

// A view that is gone keeps no constraint, and a temporary one is named without
// its schema.
func TestPort_DropConstraintOfGoneView(t *testing.T) {
	n := startLoopback(t)
	const drop = "ALTER TABLE art DROP CONSTRAINT art_pkey RESTRICT;"
	create := func(temp string) string {
		return "CREATE " + temp + " TABLE art (id int PRIMARY KEY, k text); CREATE " + temp + " VIEW v1 AS SELECT id, k FROM art GROUP BY id;"
	}
	if _, out, _ := n.PSQLExit("postgres", create("TEMP")+drop); !strings.Contains(out, "DETAIL:  view v1 depends on constraint art_pkey on table art") {
		t.Error(out)
	}
	n.SafePSQL("postgres", create("TEMP")+"DROP VIEW v1;"+drop)
	n.SafePSQL("postgres", create("TEMP")+"DISCARD TEMP; CREATE TEMP TABLE art (id int PRIMARY KEY);"+drop)
	n.SafePSQL("postgres", create("")+"ALTER VIEW v1 RENAME TO v2;")
	n.Restart()
	if _, out, _ := n.PSQLExit("postgres", drop); !strings.Contains(out, "view v2 depends on constraint art_pkey on table art") {
		t.Error(out)
	}
	n.SafePSQL("postgres", "DROP VIEW v2;"+drop)
}
