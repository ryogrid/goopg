package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// sqlOutcome is a statement and what psql must report for it on stderr.
type sqlOutcome struct{ sql, want string }

func checkOutcomes(t *testing.T, n *tapnode.Node, cases []sqlOutcome) {
	t.Helper()
	for _, c := range cases {
		if _, out, _ := n.PSQLExit("postgres", c.sql); strings.TrimSpace(out) != c.want && (c.want == "" || !strings.Contains(out, c.want)) {
			t.Errorf("%s\n%q, want %q", c.sql, out, c.want)
		}
	}
}

// Every form of ALTER MATERIALIZED VIEW does what it says or fails.
func TestPort_AlterMaterializedView(t *testing.T) {
	n := startLoopback(t)
	n.SafePSQL("postgres", `
		CREATE ROLE r1; CREATE SCHEMA s1;
		CREATE TABLE t (a int, b text); INSERT INTO t VALUES (1, 'x');
		CREATE MATERIALIZED VIEW mv AS SELECT a, b FROM t; CREATE VIEW v AS SELECT a FROM t;
		CREATE INDEX i ON mv (a);`)
	if got := n.SafePSQL("postgres", "BEGIN; ALTER MATERIALIZED VIEW mv RENAME TO gone; ALTER MATERIALIZED VIEW gone RENAME a TO z; SELECT z FROM gone; ROLLBACK"); got != "1" {
		t.Errorf("renamed in a transaction: %q", got)
	}
	refused := func(action string) string {
		return "ALTER action " + action + ` cannot be performed on relation "mw"` + "\nDETAIL:  This operation is not supported for materialized views."
	}
	checkOutcomes(t, n, []sqlOutcome{
		{"ALTER MATERIALIZED VIEW mv RENAME TO mw", ""},
		{"SELECT * FROM mv", `relation "mv" does not exist`},
		{"ALTER MATERIALIZED VIEW mw RENAME COLUMN a TO aa", ""},
		{"ALTER MATERIALIZED VIEW mw RENAME b TO bb", ""},
		{"ALTER MATERIALIZED VIEW mw SET (fillfactor = 70)", ""},
		{"ALTER MATERIALIZED VIEW mw ALTER COLUMN aa SET STATISTICS 10, ALTER COLUMN bb SET STORAGE EXTERNAL", ""},
		{"ALTER MATERIALIZED VIEW mw CLUSTER ON i", ""},
		{"ALTER MATERIALIZED VIEW mw OWNER TO r1", ""},
		{"ALTER MATERIALIZED VIEW IF EXISTS mv RENAME TO x", `relation "mv" does not exist, skipping`},
		{"ALTER MATERIALIZED VIEW mw SET (nosuch = 1)", `unrecognized parameter "nosuch"`},
		{"ALTER MATERIALIZED VIEW mw ADD COLUMN c int", refused("ADD COLUMN")},
		{"ALTER MATERIALIZED VIEW mw DROP COLUMN aa", refused("DROP COLUMN")},
		{"ALTER MATERIALIZED VIEW mw ALTER COLUMN aa TYPE bigint", refused("ALTER COLUMN ... SET DATA TYPE")},
		{"ALTER MATERIALIZED VIEW mw ALTER COLUMN aa SET DEFAULT 1", refused("ALTER COLUMN ... SET DEFAULT")},
		{"ALTER TABLE mw DROP COLUMN aa", refused("DROP COLUMN")},
		{"ALTER MATERIALIZED VIEW t RENAME TO x", `"t" is not a materialized view`},
		{"ALTER MATERIALIZED VIEW v OWNER TO r1", `"v" is not a materialized view`},
		{"ALTER VIEW mw RENAME TO x", `"mw" is not a view`},
		{"ALTER VIEW t SET SCHEMA s1", `"t" is not a view`},
	})
	for _, when := range []string{"now", "after a restart"} {
		if got := n.SafePSQL("postgres", `SELECT aa, bb FROM mw; SELECT relkind, relowner::regrole, reloptions FROM pg_class WHERE relname = 'mw';
			SELECT attname, attstattarget, attstorage FROM pg_attribute WHERE attrelid = 'mw'::regclass AND attnum > 0 ORDER BY attnum;
			SELECT indisclustered FROM pg_index WHERE indexrelid = 'i'::regclass`); got != "1|x\nm|r1|{fillfactor=70}\naa|10|p\nbb||e\nt" {
			t.Errorf("%s: %s", when, got)
		}
		n.Restart()
	}
	n.SafePSQL("postgres", "ALTER TABLE t OWNER TO r1; INSERT INTO t VALUES (2, 'y'); REFRESH MATERIALIZED VIEW mw")
	if got := n.SafePSQL("postgres", "SELECT aa, bb FROM mw ORDER BY 1"); got != "1|x\n2|y" {
		t.Errorf("after REFRESH: %s", got)
	}
}
