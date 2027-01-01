package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_JSONIsPredicate: IS [NOT] JSON [VALUE | ARRAY | OBJECT | SCALAR]
// [WITH | WITHOUT UNIQUE [KEYS]] (JsonIsPredicate) evaluates as
// ExecEvalJsonIsPredicate does on text, json, jsonb and bytea, labels its
// column ?column?, refuses other types (42804), and prints as ruleutils does
// in EXPLAIN and in a view, pretty or not. M0150-0085 found it a syntax error.
func TestPort_JSONIsPredicate(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "jsonispred")
	n.Start()

	n.SafePSQL("postgres", "CREATE TABLE t (id int, b text)")
	n.SafePSQL("postgres", `INSERT INTO t VALUES (1, 'x'), (2, '{}'), (3, '[1]'), (4, '1'), (5, '{"a":1,"a":2}'), (6, NULL), (7, ' {"a":{"b":1,"b":2}}'), (8, '"s"'), (9, '[{"a":1},{"a":2}]'), (10, '')`)
	for _, c := range []struct{ q, want string }{
		{"SELECT id, b IS JSON, b IS NOT JSON, b IS JSON OBJECT, b IS JSON ARRAY, b IS JSON SCALAR, b IS JSON VALUE, " +
			"b IS JSON WITH UNIQUE KEYS, b IS JSON OBJECT WITHOUT UNIQUE KEYS FROM t ORDER BY id",
			"1|f|t|f|f|f|f|f|f\n2|t|f|t|f|f|t|t|t\n3|t|f|f|t|f|t|t|f\n4|t|f|f|f|t|t|t|f\n5|t|f|t|f|f|t|f|t\n" +
				"6||||||||\n7|t|f|t|f|f|t|f|t\n8|t|f|f|f|t|t|t|f\n9|t|f|f|t|f|t|t|f\n10|f|t|f|f|f|f|f|f"},
		{`SELECT '{}'::json IS JSON OBJECT, '[1]'::jsonb IS JSON ARRAY, '1'::jsonb IS JSON SCALAR, ` +
			`'{"a":1,"a":2}'::json IS JSON WITH UNIQUE KEYS, '{"a":1,"a":2}'::jsonb IS JSON WITH UNIQUE KEYS, ` +
			`'"x"'::varchar IS JSON, '{}'::bytea IS JSON OBJECT`, "t|t|t|f|t|t|t"},
		{"SELECT b IS JSON FROM t WHERE id = 2", "t"},
	} {
		if got := n.SafePSQL("postgres", c.q); got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.q, got, c.want)
		}
	}
	n.SafePSQL("postgres", "CREATE TABLE labels AS SELECT b IS JSON FROM t")
	if got := n.SafePSQL("postgres", "SELECT string_agg(attname, ',' ORDER BY attnum) FROM pg_attribute WHERE attrelid = 'labels'::regclass AND attnum > 0"); got != "?column?" {
		t.Errorf("column labels: got %q", got)
	}
	for _, c := range []struct{ q, want string }{
		{"SELECT NULL::int IS JSON", "ERROR:  cannot use type integer in IS JSON predicate"},
		{"SELECT i IS JSON FROM generate_series(1, 2) i", "ERROR:  cannot use type integer in IS JSON predicate"},
		{"SELECT array['{}'] IS JSON", "ERROR:  cannot use type text[] in IS JSON predicate"},
		{`SELECT bytea '\x00' IS JSON`, `ERROR:  invalid byte sequence for encoding "UTF8": 0x00`},
		{`SELECT "is json"('x', '')`, "does not exist"},
	} {
		_, stderr, code := n.PSQLExit("postgres", c.q)
		if code == 0 || !strings.Contains(stderr, c.want) {
			t.Errorf("%s: exit %d, stderr %q; want %q", c.q, code, stderr, c.want)
		}
	}

	n.SafePSQL("postgres", "CREATE VIEW vj AS SELECT b IS JSON OBJECT WITH UNIQUE KEYS AS u, b IS NOT JSON SCALAR AS s, 'x' IS JSON ARRAY AS k FROM t")
	for _, c := range []struct{ q, want string }{
		{"SELECT pg_get_viewdef('vj'::regclass)",
			" SELECT (b IS JSON OBJECT WITH UNIQUE KEYS) AS u,\n    (NOT (b IS JSON SCALAR)) AS s,\n    ('x'::text IS JSON ARRAY) AS k\n   FROM t;"},
		{"SELECT pg_get_viewdef('vj'::regclass, true)",
			" SELECT b IS JSON OBJECT WITH UNIQUE KEYS AS u,\n    NOT b IS JSON SCALAR AS s,\n    'x'::text IS JSON ARRAY AS k\n   FROM t;"},
		{"EXPLAIN (VERBOSE, COSTS OFF) SELECT b IS JSON ARRAY, '1' IS JSON FROM t WHERE b IS NOT JSON",
			"Seq Scan on public.t\n  Output: (b IS JSON ARRAY), ('1'::text IS JSON)\n  Filter: (NOT (t.b IS JSON))"},
	} {
		if got := n.SafePSQL("postgres", c.q); got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.q, got, c.want)
		}
	}
}
