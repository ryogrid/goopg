package executor

import (
	"strings"
	"testing"
)

// TestDomainCastConsumesBaseType pins two domain differences from PG 18.3
// (M0149-0001h1a47). Expected values are PG's.
//
//   - A function over a cast to a domain sees the base type (getBaseType in
//     func_select_candidate): for a domain over char(3), length and
//     char_length are bpcharlen (1), octet_length keeps the padding (3), and
//     a cast from the domain to text is rtrim1.
//   - format_type of a domain with a typmod is printTypmod with no typmodout:
//     the integer in parentheses, before an array's [].
func TestDomainCastConsumesBaseType(t *testing.T) {
	ctx, _, cleanup := newDDLFixture(t)
	t.Cleanup(cleanup)
	for _, ddl := range []string{
		`CREATE DOMAIN dc AS char(3)`,
		`CREATE DOMAIN dn AS numeric(4,1)`,
	} {
		if err := runDDL(t, ctx, ddl); err != nil {
			t.Fatalf("%s: %v", ddl, err)
		}
	}
	for _, c := range []struct{ q, want string }{
		{`SELECT length('a'::dc), char_length('a'::dc), octet_length('a'::dc)`, "1|1|3"},
		{`SELECT ('a'::dc)::text || '|', upper('a'::dc) || '|'`, "a||A|"},
		{`SELECT format_type('dn'::regtype, 262149), format_type('dc'::regtype, 7), format_type('dn[]'::regtype, 262149)`, "dn(262149)|dc(7)|dn(262149)[]"},
		{`SELECT format_type('dn'::regtype, -1), format_type('dn'::regtype, NULL)`, "dn|dn"},
	} {
		if got := strings.Join(renderRows(runSQL(t, ctx, c.q)), ";"); got != c.want {
			t.Errorf("%s: got %q, want PG's %q", c.q, got, c.want)
		}
	}
}
