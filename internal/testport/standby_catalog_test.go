package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_StandbyCatalogChanges: a running standby follows every change of the
// catalogs, and once promoted it maintains the indexes made meanwhile.
func TestPort_StandbyCatalogChanges(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping standby test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	setup := `
		CREATE TABLE trunc (a int PRIMARY KEY, b text);
		CREATE TABLE created (a int PRIMARY KEY, b text);
		CREATE TABLE reindexed (a int PRIMARY KEY, b text);
		CREATE TABLE dropped (a int PRIMARY KEY, b text);
		CREATE TABLE rewritten (a int PRIMARY KEY, b text);
		CREATE TABLE vacuumed (a int PRIMARY KEY, b text);
		CREATE TABLE clustered (a int PRIMARY KEY, b text);
		CREATE TABLE hot (a int PRIMARY KEY, b text);
		CREATE TABLE con (a int PRIMARY KEY, b text);
		CREATE TABLE gone (a int);
		CREATE SCHEMA s;
		CREATE FUNCTION f() RETURNS int LANGUAGE sql AS 'SELECT 1';
		CREATE VIEW v AS SELECT a FROM created;
		CREATE TYPE e AS ENUM ('x');
		CREATE SEQUENCE sq;
		CREATE ROLE r;
	`
	for _, table := range []string{"trunc", "created", "reindexed", "dropped", "rewritten", "vacuumed", "clustered", "hot", "con"} {
		setup += "INSERT INTO " + table + " SELECT g, g::text FROM generate_series(1, 3000) g;\n"
		if table != "created" && table != "hot" {
			setup += "CREATE INDEX " + table + "_b ON " + table + " (b);\n"
		}
	}
	const changes = `
		TRUNCATE trunc;
		INSERT INTO trunc SELECT g, g::text FROM generate_series(1, 700) g;
		CREATE INDEX created_b ON created (b);
		REINDEX TABLE reindexed;
		DELETE FROM reindexed WHERE a > 2000;
		DROP INDEX dropped_b;
		ALTER TABLE rewritten ALTER a TYPE bigint;
		ALTER TABLE rewritten ADD c int DEFAULT 4;
		DELETE FROM vacuumed WHERE a < 500;
		VACUUM FULL vacuumed;
		CLUSTER clustered USING clustered_b;
		UPDATE hot SET b = 'x' || a WHERE a % 3 = 0;
		UPDATE hot SET b = 'y' || a WHERE a % 6 = 0;
		CREATE INDEX hot_b ON hot (b);
		CREATE INDEX hot_p ON hot (a) WHERE b > 'x';
		ALTER TABLE con DROP CONSTRAINT con_pkey;
		DELETE FROM con WHERE a % 2 = 0;
		ALTER TABLE con ADD CONSTRAINT con_new PRIMARY KEY (a);
		CREATE TABLE new (a int PRIMARY KEY, b text);
		INSERT INTO new SELECT g, g::text FROM generate_series(1, 500) g;
		DROP TABLE gone;
		ALTER SCHEMA s RENAME TO s2;
		CREATE OR REPLACE FUNCTION f() RETURNS int LANGUAGE sql AS 'SELECT 2';
		CREATE OR REPLACE VIEW v AS SELECT a, b FROM created;
		ALTER TYPE e ADD VALUE 'y';
		SELECT nextval('sq'), nextval('sq');
		ALTER SEQUENCE sq INCREMENT 5;
		ALTER ROLE r RENAME TO r2;
		COMMENT ON TABLE hot IS 'changed';
		ALTER TABLE created RENAME b TO bb;
		CREATE DATABASE db;
	`
	tables := []string{"trunc", "created", "reindexed", "dropped", "rewritten", "vacuumed", "clustered", "hot", "con", "new", "early"}
	const names = `SELECT c.relname, i.relname, i.relfilenode = pg_relation_filenode(i.oid), pg_get_indexdef(i.oid)
			FROM pg_index x JOIN pg_class c ON c.oid = x.indrelid JOIN pg_class i ON i.oid = x.indexrelid
			WHERE c.relkind = 'r' AND c.oid >= 16384 ORDER BY 1, 2;
		SELECT relname, pg_relation_filenode(oid), relfilenode = pg_relation_filenode(oid) FROM pg_class WHERE relkind IN ('r', 'i') AND oid >= 16384 AND relname NOT LIKE 'pg_%' ORDER BY 1;
		SELECT f(), 'y'::e, (SELECT count(b) FROM v), (SELECT c FROM rewritten WHERE a = 5), obj_description('hot'::regclass);
		SELECT last_value, is_called FROM sq;
		SELECT seqincrement FROM pg_sequence WHERE seqrelid = 'sq'::regclass;
		SELECT rolname FROM pg_roles WHERE rolname LIKE 'r%' ORDER BY 1;
		SELECT nspname FROM pg_namespace WHERE nspname LIKE 's%' ORDER BY 1;
		SELECT count(*) FROM pg_class WHERE relname = 'gone';
		SELECT datname FROM pg_database ORDER BY 1;`
	rows := func(n *tapnode.Node) string {
		out := []string{n.SafePSQL("postgres", names)}
		for _, table := range tables {
			out = append(out, table, n.SafePSQL("postgres", `SELECT count(*), sum(a) FROM `+table+`;
				SET enable_seqscan = off; SELECT count(*), sum(a) FROM `+table+` WHERE a > 0`))
		}
		return strings.Join(out, "\n")
	}
	check := func(t *testing.T, n *tapnode.Node, when string) {
		t.Helper()
		bad := n.SafePSQL("postgres", `SELECT i.relname, bt_index_check(i.oid, true) FROM pg_index x JOIN pg_class i ON i.oid = x.indexrelid
			JOIN pg_class c ON c.oid = x.indrelid WHERE c.relkind = 'r' AND c.oid >= 16384`)
		if n := strings.Count(bad, "\n") + 1; n < 17 {
			t.Errorf("%s: %d indexes checked:\n%s", when, n, bad)
		}
	}
	for _, tc := range []struct {
		name string
		node func(t testing.TB, repo, name string, initArgs ...string) *tapnode.Node
	}{
		{"all-goopg", tapnode.NewGoopg},
		{"pg18-primary-goopg-standby", tapnode.NewPG},
	} {
		t.Run(tc.name, func(t *testing.T) {
			primary := tc.node(t, repo, "primary")
			primary.Start()
			primary.SafePSQL("postgres", setup)
			standby := tapnode.InitFromBackupGoopg(t, repo, "standby", primary, primary.Backup("b"), true)
			standby.Start()
			if got := standby.SafePSQL("postgres", "SELECT count(*) FROM trunc"); got != "3000" {
				t.Fatalf("copied: %s rows", got)
			}
			// A transaction that ends after others have.
			open := primary.BackgroundPSQL("postgres", true)
			open.Query("BEGIN; CREATE TABLE early (a int PRIMARY KEY); INSERT INTO early VALUES (1)")
			primary.SafePSQL("postgres", changes)
			waitForCatchup(t, primary, standby)
			open.Query("COMMIT")
			open.Quit()
			waitForCatchup(t, primary, standby)
			if got, want := rows(standby), rows(primary); got != want {
				g, w := strings.Split(got, "\n"), strings.Split(want, "\n")
				for i := range min(len(g), len(w)) {
					if g[i] != w[i] {
						t.Errorf("replayed: standby has %q, primary %q", g[i], w[i])
					}
				}
				if len(g) != len(w) {
					t.Errorf("replayed: standby has\n%s\nprimary has\n%s", got, want)
				}
			}

			standby.Promote()
			standby.SafePSQL("postgres", "CREATE EXTENSION amcheck")
			check(t, standby, "promoted")
			for _, table := range tables {
				standby.SafePSQL("postgres", "INSERT INTO "+table+" (a) SELECT generate_series(100001, 100100); DELETE FROM "+table+" WHERE a BETWEEN 60 AND 70")
			}
			check(t, standby, "written")
			if got := standby.SafePSQL("postgres", "SELECT nextval('sq')"); got != "7" {
				t.Errorf("nextval after 2 with INCREMENT 5: %s", got)
			}
			standby.Restart()
			check(t, standby, "restarted")
			if got := standby.SafePSQL("postgres", "SELECT nextval('sq')"); got != "12" {
				t.Errorf("nextval after 7 with INCREMENT 5: %s", got)
			}
		})
	}
}
