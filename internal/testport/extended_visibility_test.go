package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// Changes that come with the extended query protocol clear the all-visible bits
// of their pages, as those of the simple protocol do.
func TestExtendedProtocolClearsAllVisible(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	n := tapnode.NewGoopg(t, repoRoot(t), "node")
	n.AppendConf("autovacuum = off")
	n.Start()
	n.SafePSQL("postgres", "CREATE TABLE t (a int PRIMARY KEY, b text); INSERT INTO t SELECT i, 'x' FROM generate_series(1, 2000) i")
	n.SafePSQL("postgres", "VACUUM t")
	const q = "SET enable_seqscan = off; SET enable_bitmapscan = off; SELECT count(*) FROM t WHERE a > 0"
	if got := n.SafePSQL("postgres", q); got != "2000" {
		t.Fatal(got)
	}
	n.SafePSQL("postgres", "DELETE FROM t WHERE a <= $1 \\bind 500 \\g\n")
	if got := n.SafePSQL("postgres", q); got != "1500" {
		t.Errorf("index-only scan after a DELETE: %s rows, want 1500", got)
	}
	n.SafePSQL("postgres", "UPDATE t SET a = a + 10000 WHERE a <= $1 \\bind 1000 \\g\n")
	if got := n.SafePSQL("postgres", q); got != "1500" {
		t.Errorf("index-only scan after an UPDATE: %s rows, want 1500", got)
	}
	n.SafePSQL("postgres", "VACUUM t")
	size := n.SafePSQL("postgres", "SELECT pg_relation_size('t')")
	n.SafePSQL("postgres", "INSERT INTO t SELECT i, 'x' FROM generate_series(1, $1::int) i \\bind 900 \\g\n")
	if got := n.SafePSQL("postgres", "SELECT pg_relation_size('t')"); got != size {
		t.Errorf("new rows did not go into the space that VACUUM freed: %s bytes, before %s", got, size)
	}
}

// currval and lastval belong to the session, whatever protocol a statement uses.
func TestExtendedProtocolSequenceState(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	n := tapnode.NewGoopg(t, repoRoot(t), "node")
	n.Start()
	n.SafePSQL("postgres", "CREATE SEQUENCE s; CREATE SEQUENCE s2")
	got := n.SafePSQL("postgres", "SELECT nextval('s');\nSELECT currval('s'), lastval() \\bind \\g\n"+
		"SELECT nextval($1::regclass) \\bind s2 \\g\nSELECT nextval('s') \\bind \\g\nSELECT currval('s'), currval('s2'), lastval();\n")
	if want := "1\n1|1\n1\n2\n2|1|2"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
