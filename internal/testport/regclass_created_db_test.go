package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_RegclassCreatedDatabase: in a database made by CREATE DATABASE,
// regclass output names the session database's relations (tables,
// partitions, indexes, sequences, views) and the shared catalogs, before and
// after a restart. M0150-0079 found the bare OID printed for a table there.
func TestPort_RegclassCreatedDatabase(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "regclassdb")
	n.Start()

	n.SafePSQL("postgres", "CREATE DATABASE d2")
	for _, q := range []string{
		"CREATE TABLE chi (a int) PARTITION BY LIST (a)",
		"CREATE TABLE lp_d PARTITION OF chi DEFAULT",
		"INSERT INTO chi VALUES (1)",
		"CREATE INDEX ON chi (a)",
		"CREATE SEQUENCE s1",
		"CREATE VIEW vw AS SELECT 1",
	} {
		n.SafePSQL("d2", q)
	}
	check := func(when string) {
		for _, c := range []struct{ q, want string }{
			{"SELECT tableoid::regclass, a FROM chi", "lp_d|1"},
			{"SELECT 'chi'::regclass, 's1'::regclass, 'vw'::regclass, 'pg_class'::regclass", "chi|s1|vw|pg_class"},
			{"SELECT indexrelid::regclass, indrelid::regclass FROM pg_index WHERE indrelid = 'lp_d'::regclass", "lp_d_a_idx|lp_d"},
		} {
			if got := n.SafePSQL("d2", c.q); got != c.want {
				t.Errorf("%s: %s:\n got %q\nwant %q", when, c.q, got, c.want)
			}
		}
	}
	check("before restart")
	n.Restart()
	check("after restart")
}
