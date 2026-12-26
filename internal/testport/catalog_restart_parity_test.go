package testport

import (
	"slices"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// catalogParityObjects has an object of every kind that DDL can make.
const catalogParityObjects = `CREATE ROLE parity_%db%;
CREATE SCHEMA s AUTHORIZATION parity_%db%; CREATE SCHEMA "S x";
CREATE TYPE mood AS ENUM ('sad', 'ok'); CREATE TYPE pair AS (x int, y text); CREATE TYPE fr AS RANGE (subtype = float8);
CREATE DOMAIN pos AS int DEFAULT 1 CONSTRAINT pos_ck CHECK (VALUE > 0);
CREATE COLLATION nocase (provider = icu, locale = 'und');
CREATE SEQUENCE s.q START 5 INCREMENT 3; CREATE SEQUENCE seq2;
CREATE TABLE parent (id serial PRIMARY KEY, name varchar(20) NOT NULL DEFAULT 'x', m mood, d pos, n numeric(10,2), g int GENERATED ALWAYS AS (length(name)) STORED,
	i int GENERATED ALWAYS AS IDENTITY, CONSTRAINT name_ck CHECK (name <> ''), CONSTRAINT nm UNIQUE (name, n) DEFERRABLE INITIALLY DEFERRED, EXCLUDE USING btree (i WITH =));
CREATE TABLE s.child (id int PRIMARY KEY, pid int REFERENCES parent ON DELETE CASCADE ON UPDATE SET NULL) WITH (fillfactor = 70); ALTER TABLE s.child ADD CONSTRAINT late CHECK (id > 0) NOT VALID;
ALTER TABLE s.child ADD COLUMN added int DEFAULT 7; ALTER TABLE s.child DROP COLUMN added; ALTER TABLE s.child ALTER pid SET STATISTICS 50;
CREATE TABLE "S x"."T" ("A b" int, arr int[], p pair); CREATE UNLOGGED TABLE ul (a int);
CREATE TABLE inh (extra int) INHERITS (parent);
CREATE INDEX expr_ix ON parent (lower(name), n DESC NULLS LAST) INCLUDE (id) WHERE id > 1; CREATE UNIQUE INDEX plain_ix ON s.child (pid); ALTER TABLE s.child CLUSTER ON plain_ix;
CREATE INDEX gin_ix ON "S x"."T" USING gin (arr); CREATE INDEX brin_ix ON parent USING brin (id) WITH (pages_per_range = 8);
CREATE STATISTICS st (ndistinct, dependencies) ON id, name FROM parent;
CREATE TABLE part (k int, v text, PRIMARY KEY (k)) PARTITION BY RANGE (k); CREATE INDEX part_v ON part (v); CREATE INDEX part_b ON part USING brin (k);
CREATE TABLE part1 PARTITION OF part FOR VALUES FROM (1) TO (10); CREATE TABLE part_d PARTITION OF part DEFAULT PARTITION BY LIST (k); CREATE TABLE part_d1 PARTITION OF part_d FOR VALUES IN (50);
CREATE VIEW v AS SELECT id, name FROM parent WHERE id > 0; CREATE VIEW v2 WITH (security_barrier) AS SELECT count(*) AS c FROM v; CREATE MATERIALIZED VIEW mv AS SELECT 1 AS one; CREATE MATERIALIZED VIEW mv0 AS SELECT 2 AS two WITH NO DATA;
CREATE FUNCTION add2(a int, b int DEFAULT 2) RETURNS int LANGUAGE sql IMMUTABLE STRICT AS 'select a + b'; CREATE PROCEDURE pr() LANGUAGE plpgsql AS 'begin null; end';
CREATE FUNCTION tf() RETURNS trigger LANGUAGE plpgsql AS 'begin raise notice ''% % %'', tg_name, tg_op, tg_argv; return new; end';
CREATE AGGREGATE mysum (int) (sfunc = int4pl, stype = int, initcond = '0');
CREATE OPERATOR === (leftarg = int, rightarg = int, function = int4eq, commutator = ===);
CREATE TRIGGER t1 BEFORE INSERT OR UPDATE OF name, n ON parent FOR EACH ROW WHEN (new.name <> 'skip') EXECUTE FUNCTION tf('a', 'b c');
CREATE TRIGGER t2 AFTER DELETE OR TRUNCATE ON parent FOR EACH STATEMENT EXECUTE FUNCTION tf(); ALTER TABLE parent DISABLE TRIGGER t2;
CREATE CONSTRAINT TRIGGER t3 AFTER INSERT ON s.child DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION tf(); ALTER TABLE s.child ENABLE ALWAYS TRIGGER t3;
CREATE TRIGGER t4 INSTEAD OF INSERT ON v FOR EACH ROW EXECUTE FUNCTION tf();
ALTER TABLE parent ENABLE ROW LEVEL SECURITY; CREATE POLICY pol ON parent FOR SELECT TO parity_%db% USING (id > 5);
CREATE FOREIGN DATA WRAPPER w; CREATE SERVER srv FOREIGN DATA WRAPPER w OPTIONS (host 'h'); CREATE USER MAPPING FOR parity_%db% SERVER srv OPTIONS (u 'x'); CREATE FOREIGN TABLE ft (a int OPTIONS (c 'd')) SERVER srv OPTIONS (t 'z');
CREATE PUBLICATION pub FOR TABLE s.child (id); CREATE TEXT SEARCH CONFIGURATION tsc (PARSER = "default");
CREATE EVENT TRIGGER et_%db% ON sql_drop EXECUTE FUNCTION evf(); ALTER EVENT TRIGGER et_%db% DISABLE;
GRANT SELECT, INSERT ON parent TO parity_%db%; GRANT USAGE ON SCHEMA "S x" TO PUBLIC; ALTER TABLE ul OWNER TO parity_%db%;
ALTER TABLE parent RENAME COLUMN n TO num; ALTER SEQUENCE seq2 RENAME TO seq3; ALTER TABLE ul SET SCHEMA "S x"; ALTER INDEX expr_ix RENAME TO expr_ix2;
CREATE RULE r1 AS ON INSERT TO "S x"."T" WHERE new."A b" > 5 DO INSTEAD (INSERT INTO inh (extra) VALUES (new."A b"); DELETE FROM inh); CREATE RULE "R 2" AS ON UPDATE TO v DO ALSO NOTHING;
CREATE RULE r3 AS ON DELETE TO part DO INSTEAD NOTHING; ALTER TABLE part DISABLE RULE r3; CREATE RULE r4 AS ON DELETE TO part DO NOTHING; ALTER RULE r4 ON part RENAME TO r5;
CREATE RULE r6 AS ON DELETE TO part DO NOTHING; CREATE OR REPLACE RULE r6 AS ON UPDATE TO part DO ALSO SELECT 1; CREATE RULE gone AS ON INSERT TO part DO NOTHING; DROP RULE gone ON part;
ALTER TABLE "S x"."T" ADD COLUMN late int; COMMENT ON RULE "R 2" ON v IS 'rule'; COMMENT ON COLUMN parent.num IS 'column'; COMMENT ON TRIGGER t1 ON parent IS 'trigger'; COMMENT ON SCHEMA public IS NULL;
CREATE LANGUAGE plx HANDLER plpgsql_call_handler; CREATE OR REPLACE TRUSTED LANGUAGE plx HANDLER plpgsql_call_handler INLINE plpgsql_inline_handler VALIDATOR plpgsql_validator; COMMENT ON LANGUAGE plx IS 'language';
CREATE LANGUAGE ply HANDLER plpgsql_call_handler; DROP LANGUAGE ply;
CREATE TYPE pair2 AS (x int, y text); CREATE FUNCTION pair12(pair) RETURNS pair2 LANGUAGE sql AS 'select row(($1).x + 1, ($1).y)::pair2';
CREATE CAST (pair AS pair2) WITH FUNCTION pair12(pair); CREATE CAST (pair2 AS text) WITH INOUT AS IMPLICIT; COMMENT ON CAST (pair AS pair2) IS 'cast'`

// catalogParityQueries reads every catalog that those objects have rows in,
// with names in place of file numbers.
var catalogParityQueries = []string{
	`SELECT n.nspname, c.relname, c.relkind, c.relpersistence, c.relnatts, c.relchecks, c.relhasindex, c.relrowsecurity, (SELECT amname FROM pg_am WHERE oid = c.relam), c.relispartition, c.relispopulated, c.relreplident, c.reloptions, c.relacl, pg_get_userbyid(c.relowner), pg_get_expr(c.relpartbound, c.oid) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE c.oid >= 16384`,
	`SELECT attrelid::regclass, attnum, attname, format_type(atttypid, atttypmod), attnotnull, atthasdef, attidentity, attgenerated, attisdropped, attislocal, attinhcount, attstattarget, attfdwoptions, attcollation FROM pg_attribute WHERE attrelid >= 16384 AND attnum > 0`,
	`SELECT adrelid::regclass, adnum, pg_get_expr(adbin, adrelid) FROM pg_attrdef`,
	`SELECT conrelid::regclass, conname, contype, condeferrable, condeferred, convalidated, conindid::regclass, confrelid::regclass, conislocal, coninhcount, conkey, confkey, pg_get_constraintdef(oid) FROM pg_constraint WHERE oid >= 16384`,
	`SELECT indexrelid::regclass, indrelid::regclass, indisunique, indisprimary, indisexclusion, indimmediate, indisclustered, indisvalid, indisreplident, indkey, indclass, indoption, pg_get_indexdef(indexrelid) FROM pg_index WHERE indexrelid >= 16384`,
	`SELECT inhrelid::regclass, inhparent::regclass, inhseqno FROM pg_inherits`,
	`SELECT partrelid::regclass, partstrat, partdefid::regclass, partattrs FROM pg_partitioned_table`,
	`SELECT tgrelid::regclass, tgname, tgfoid::regproc, tgtype, tgenabled, tgisinternal, tgdeferrable, tginitdeferred, tgconstraint, tgattr, tgnargs, tgargs, pg_get_triggerdef(oid) FROM pg_trigger`,
	`SELECT polrelid::regclass, polname, polcmd, polpermissive, polroles, pg_get_expr(polqual, polrelid) FROM pg_policy`,
	`SELECT n.nspname, pg_get_userbyid(nspowner), nspacl FROM pg_namespace n WHERE oid >= 16384`,
	`SELECT typname, typtype, typbasetype::regtype, typnotnull, typdefault, typrelid::regclass, typarray::regtype FROM pg_type WHERE oid >= 16384`,
	`SELECT enumtypid::regtype, enumsortorder, enumlabel FROM pg_enum`,
	`SELECT rngtypid::regtype, rngsubtype::regtype FROM pg_range WHERE rngtypid >= 16384`,
	`SELECT collname, collprovider, colllocale FROM pg_collation WHERE oid >= 16384`,
	`SELECT schemaname, sequencename, start_value, increment_by, last_value FROM pg_sequences`,
	`SELECT classid::regclass, objid::regclass, refobjid::regclass, refobjsubid, deptype FROM pg_depend WHERE classid = 'pg_class'::regclass AND refclassid = 'pg_class'::regclass AND objid >= 16384`,
	`SELECT stxname, stxkind, stxkeys FROM pg_statistic_ext`,
	`SELECT oid::regclass, pg_get_viewdef(oid) FROM pg_class WHERE relkind IN ('v', 'm') AND oid >= 16384`,
	`SELECT proname, prokind, prosecdef, proisstrict, provolatile, pronargs, pronargdefaults, prorettype::regtype, proargtypes, proargnames, prosrc FROM pg_proc WHERE oid >= 16384`,
	`SELECT aggfnoid, aggtransfn, aggtranstype::regtype, agginitval FROM pg_aggregate WHERE aggfnoid >= 16384`,
	`SELECT oprname, oprleft::regtype, oprcode, oprcom FROM pg_operator WHERE oid >= 16384`,
	`SELECT fdwname, fdwoptions FROM pg_foreign_data_wrapper`, `SELECT srvname, srvoptions FROM pg_foreign_server`, `SELECT umuser::regrole, umoptions FROM pg_user_mapping`, `SELECT ftrelid::regclass, ftoptions FROM pg_foreign_table`,
	`SELECT pubname, puballtables, pubinsert FROM pg_publication`, `SELECT prrelid::regclass, prattrs FROM pg_publication_rel`,
	`SELECT ev_class::regclass, rulename, ev_type, ev_enabled, is_instead, replace(pg_get_ruledef(oid), E'\n', ' ') FROM pg_rewrite WHERE rulename <> '_RETURN'`,
	`SELECT lanname, lanowner, lanispl, lanpltrusted, lanplcallfoid, laninline, lanvalidator FROM pg_language`,
	`SELECT castsource::regtype, casttarget::regtype, castfunc::regprocedure, castcontext, castmethod FROM pg_cast WHERE oid >= 16384`, `SELECT row(1, 'a')::pair::pair2, row(1, 'a')::pair2::text`,
	`SELECT classoid::regclass, objoid, objsubid, description FROM pg_description WHERE objoid >= 16384`, `SELECT obj_description(oid) FROM pg_namespace WHERE nspname = 'public'`,
	`SELECT evtname, evtevent, evtenabled, evtfoid::regproc FROM pg_event_trigger`, `SELECT cfgname FROM pg_ts_config WHERE oid >= 16384`,
}

// TestCatalogRestartParity: what the catalogs say of an object, in the first
// database and in another, is the same after a clean restart and after a crash.
func TestCatalogRestartParity(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	n := tapnode.NewGoopg(t, repoRoot(t), "catparity")
	n.Start()
	n.SafePSQL("postgres", "CREATE DATABASE other")
	dbs := []string{"postgres", "other"}
	before := map[string]string{}
	for _, db := range dbs {
		for _, stmt := range strings.Split("CREATE FUNCTION evf() RETURNS event_trigger LANGUAGE plpgsql AS 'begin null; end';\n"+strings.ReplaceAll(catalogParityObjects, "%db%", db), ";\n") {
			if _, err := n.PSQL(db, stmt); err != nil {
				t.Fatalf("%s: %v\n%s", db, err, stmt)
			}
		}
	}
	for _, db := range dbs {
		for _, q := range catalogParityQueries {
			before[db+q] = sortedLines(n.SafePSQL(db, q))
		}
	}
	for table, want := range map[string]int{"FROM pg_trigger": 4, "FROM pg_rewrite": 5, "FROM pg_language": 5, "FROM pg_cast": 2, "FROM pg_description": 5} {
		i := slices.IndexFunc(catalogParityQueries, func(q string) bool { return strings.Contains(q, table) })
		if got := before["other"+catalogParityQueries[i]]; strings.Count(got, "\n")+1 != want {
			t.Errorf("%s does not have %d rows:\n%s", table, want, got)
		}
	}
	n.SafePSQL("postgres", "INSERT INTO part SELECT g, g FROM generate_series(1, 9) g")
	for _, how := range []string{"clean restart", "crash"} {
		if how == "crash" {
			n.Crash()
			n.Start()
		} else {
			n.Restart()
		}
		// An index without data must not be read.
		if got := n.SafePSQL("postgres", "SET enable_seqscan = off; SELECT k FROM part WHERE k BETWEEN 3 AND 4 ORDER BY k"); got != "3\n4" {
			t.Errorf("%s: rows of a table with a brin index: %q", how, got)
		}
		for _, db := range dbs {
			for _, q := range catalogParityQueries {
				if got := sortedLines(n.SafePSQL(db, q)); got != before[db+q] {
					t.Errorf("%s, %s: %s\nbefore, not after:\n%s\nafter, not before:\n%s", how, db, q, linesNotIn(before[db+q], got), linesNotIn(got, before[db+q]))
				}
			}
		}
	}
}

func linesNotIn(a, b string) string {
	in := map[string]bool{}
	for _, l := range strings.Split(b, "\n") {
		in[l] = true
	}
	var out []string
	for _, l := range strings.Split(a, "\n") {
		if !in[l] {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}

func sortedLines(s string) string {
	l := strings.Split(s, "\n")
	slices.Sort(l)
	return strings.Join(l, "\n")
}
