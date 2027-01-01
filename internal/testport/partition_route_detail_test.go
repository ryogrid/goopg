package testport

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_PartitionRouteDetail: "no partition of relation … found for row"
// carries ExecBuildSlotPartitionKeyDescription's DETAIL (key columns or
// expressions = the failing row's key values, null spelled out) on every
// routing path: INSERT, INSERT … ON CONFLICT, INSERT … SELECT, COPY (with
// its CONTEXT) and a cross-partition UPDATE. M0150-0082 found no DETAIL.
func TestPort_PartitionRouteDetail(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "partroutedetail")
	n.Start()

	for _, q := range []string{
		"CREATE TABLE p (a int, b text) PARTITION BY LIST (a)",
		"CREATE TABLE p1 PARTITION OF p FOR VALUES IN (1)",
		"INSERT INTO p VALUES (1, 'x')",
		"CREATE TABLE pe (a int, b text) PARTITION BY RANGE ((a + 1), lower(b))",
		"CREATE TABLE pe1 PARTITION OF pe FOR VALUES FROM (0, 'a') TO (10, 'z')",
		"CREATE TABLE pm (a int, b int) PARTITION BY RANGE (a, b)",
		"CREATE TABLE pm1 PARTITION OF pm FOR VALUES FROM (0, 0) TO (1, 1)",
	} {
		n.SafePSQL("postgres", q)
	}
	for _, c := range []struct{ q, rel, detail string }{
		{"INSERT INTO p VALUES (5, 'x')", "p", "(a) = (5)."},
		{"INSERT INTO pe VALUES (50, 'Q')", "pe", "((a + 1), lower(b)) = (51, q)."},
		{"INSERT INTO pm VALUES (7, NULL)", "pm", "(a, b) = (7, null)."},
		{"INSERT INTO p VALUES (6, 'y') ON CONFLICT DO NOTHING", "p", "(a) = (6)."},
		{"INSERT INTO p SELECT 7, 'y'", "p", "(a) = (7)."},
		{"UPDATE p SET a = 8", "p", "(a) = (8)."},
	} {
		_, stderr, code := n.PSQLExit("postgres", c.q)
		want := "ERROR:  no partition of relation \"" + c.rel + "\" found for row\nDETAIL:  Partition key of the failing row contains " + c.detail
		if code == 0 || !strings.Contains(stderr, want) {
			t.Errorf("%s: exit %d, stderr %q; want %q", c.q, code, stderr, want)
		}
	}
	f := filepath.Join(t.TempDir(), "p.txt")
	if err := os.WriteFile(f, []byte("9\tz\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, stderr, code := n.PSQLExit("postgres", "COPY p FROM '"+f+"'")
	if code == 0 || !strings.Contains(stderr, "DETAIL:  Partition key of the failing row contains (a) = (9).") ||
		!strings.Contains(stderr, "CONTEXT:  COPY p, line 1") {
		t.Errorf("COPY: exit %d, stderr %q", code, stderr)
	}
}
