package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_JsonbExistsStartsWithOps: jsonb ? / ?| / ?& (jsonb_exists,
// jsonb_exists_any, jsonb_exists_all; a top-level array string element
// counts) and text ^@ (starts_with) evaluate on columns and constants, NULL
// in, NULL out, also through a GIN index. M0150-0084 found them refused as
// unsupported operators.
func TestPort_JsonbExistsStartsWithOps(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "jsonbexistsops")
	n.Start()

	n.SafePSQL("postgres", "CREATE TABLE t (id int, e jsonb, b text)")
	n.SafePSQL("postgres", `INSERT INTO t VALUES (1, '{"k":1,"j":2}', 'abc'), (2, '["k"]', 'xbc'), (3, NULL, NULL)`)
	for _, c := range []struct{ q, want string }{
		{"SELECT e ? 'k', e ?| array['x','j'], e ?& array['k','j'], b ^@ 'a', starts_with(b, 'a') FROM t ORDER BY id",
			"t|t|t|t|t\nt|f|f|f|f\n||||"},
		{`SELECT '{"a":1}'::jsonb ? 'a', 'abc' ^@ 'ab', 'abc' ^@ 'b'`, "t|t|f"},
		{"SELECT count(*) FROM t WHERE e ? 'k'", "2"},
	} {
		if got := n.SafePSQL("postgres", c.q); got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.q, got, c.want)
		}
	}
	n.SafePSQL("postgres", "CREATE INDEX ON t USING gin (e)")
	if got := n.SafePSQL("postgres", "SELECT string_agg(id::text, ',' ORDER BY id) FROM t WHERE e ? 'k'"); got != "1,2" {
		t.Errorf("with GIN index: got %q, want %q", got, "1,2")
	}
}
