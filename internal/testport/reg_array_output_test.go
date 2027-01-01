package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_RegArrayOutput: an array of a reg* type prints each element
// through the element type's output function (array_out calls regroleout,
// regclassout, regtypeout ...), so the client sees names, not OIDs. M0150-0106
// found `polroles::regrole[]` and `'{<oid>}'::oid[]::regrole[]` printing
// `{<oid>}` while a scalar regrole printed the name.
func TestPort_RegArrayOutput(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "regarrout")
	n.Start()

	n.SafePSQL("postgres", "CREATE ROLE r2")
	n.SafePSQL("postgres", "CREATE TABLE regarr_t (a int)")
	n.SafePSQL("postgres", "CREATE POLICY p ON regarr_t TO r2 USING (true)")
	for _, c := range []struct{ sql, want string }{
		{"SELECT polroles::regrole[] FROM pg_policy WHERE polname = 'p'", "{r2}"},
		{"SELECT ('{' || oid || '}')::oid[]::regrole[] FROM pg_roles WHERE rolname = 'r2'", "{r2}"},
		{"SELECT '{10}'::oid[]::regrole[]::text", "{postgres}"},
		{"SELECT '{pg_class,pg_type}'::regclass[]", "{pg_class,pg_type}"},
		{"SELECT '{int4,text}'::regtype[]", "{integer,text}"},
		{"SELECT array_agg(oid::regclass) FROM pg_class WHERE relname = 'regarr_t'", "{regarr_t}"},
	} {
		if got := n.SafePSQL("postgres", c.sql); got != c.want {
			t.Errorf("%s = %q, want %q", c.sql, got, c.want)
		}
	}
}
