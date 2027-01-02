package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_IsJSONResiduals pins M0150-0151: the internal "char" type is not
// an IS JSON operand (42804, while char(n) is), the error names the operand's
// own type as format_type_be does (a domain by its name), and IS JSON … WITH
// UNIQUE KEYS is false for a text with a \u0000 or unpaired-surrogate escape
// anywhere, as json_validate's de-escaping lexer refuses it. Expected values
// are PostgreSQL 18.3's.
func TestPort_IsJSONResiduals(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "isjsonresiduals")
	n.Start()

	n.SafePSQL("postgres", `create domain dc as "char"; create table ja(a int4[], d "char"[], e dc, b char(2))`)
	for _, tc := range []struct{ sql, want string }{
		{`select 'a'::"char" is json`, `cannot use type "char" in IS JSON predicate`},
		{"select d is json from ja", `cannot use type "char"[] in IS JSON predicate`},
		{"select e is json from ja", "cannot use type dc in IS JSON predicate"},
		{"select a is json from ja", "cannot use type integer[] in IS JSON predicate"},
	} {
		if _, err := n.PSQL("postgres", tc.sql); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: want %q, got %v", tc.sql, tc.want, err)
		}
	}
	for _, tc := range []struct{ sql, want string }{
		{"select b is json from ja", ""},
		{`select 'a'::char(3) is json, '{"\u0000":1}' is json, '{"\u0000":1}' is json with unique keys`, "f|t|f"},
		{`select '["\u0000"]' is json with unique keys, '{"a":"\udc00"}' is json with unique keys, '"\ud83dx"' is json with unique keys`, "f|f|f"},
		{`select '{"a":"\ud83d\ude00"}' is json with unique keys, '{"a":"\\u0000"}' is json with unique keys, '{"\u00e9":1,"é":2}' is json with unique keys`, "t|t|f"},
	} {
		if got := n.SafePSQL("postgres", tc.sql); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.sql, got, tc.want)
		}
	}
}
