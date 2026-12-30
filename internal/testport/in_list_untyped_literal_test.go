package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_InListUntypedLiteralIsCoerced: the untyped literals of an IN list
// take the type of the left operand (transformAExprIn), so one that is not
// valid input for it raises 22P02 at the literal — also with an index on the
// column — while IN (SELECT 'text') compares integer with text and raises
// 42883. M0150-0054 found these returning no row. The messages are PostgreSQL
// 18.3's (checked on the reference).
func TestPort_InListUntypedLiteralIsCoerced(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "inlist")
	n.Start()

	n.SafePSQL("postgres", "CREATE TABLE it (a int, b int8); INSERT INTO it VALUES (1, 1), (2, 2)")
	cases := []struct{ q, want string }{
		{"SELECT count(*) FROM it WHERE a IN ('1.0')", `invalid input syntax for type integer: "1.0"`},
		{"SELECT count(*) FROM it WHERE a IN ('abc')", `invalid input syntax for type integer: "abc"`},
		{"SELECT count(*) FROM it WHERE a NOT IN ('x')", `invalid input syntax for type integer: "x"`},
		{"SELECT count(*) FROM it WHERE b IN ('2', 'x')", `invalid input syntax for type bigint: "x"`},
		{"SELECT count(*) FROM it WHERE a IN (SELECT '08')", "operator does not exist: integer = text"},
	}
	check := func(stage string) {
		for _, c := range cases {
			if _, err := n.PSQL("postgres", "SET enable_seqscan = "+map[bool]string{true: "off", false: "on"}[stage == "index"]+"; "+c.q); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("%s: %s: %v, want %q", stage, c.q, err, c.want)
			}
		}
	}
	check("seqscan")
	if got := n.SafePSQL("postgres", "SELECT count(*) FROM it WHERE a IN ('1', '2')"); got != "2" {
		t.Errorf("valid literals: %s rows, want 2", got)
	}
	n.SafePSQL("postgres", "CREATE INDEX ON it (a)")
	check("index")
}
