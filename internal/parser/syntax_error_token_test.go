package parser

import (
	"errors"
	"strings"
	"testing"
)

// TestSyntaxErrorNamesTheToken: a statement the hand-written parser refuses
// reports what gram.y's scanner_yyerror does — "syntax error at or near" the
// offending token's raw spelling at its offset, or "syntax error at end of
// input" — not goopg's own "expected … (got …)" text. M0150-0097.
func TestSyntaxErrorNamesTheToken(t *testing.T) {
	for _, c := range []struct {
		sql, msg string
		pos      int
	}{
		{"CREATE FOO bar", `syntax error at or near "FOO"`, 7},
		{"fee fi fo fum", `syntax error at or near "fee"`, 0},
		{"CREATE", "syntax error at end of input", -1},
	} {
		_, err := Parse(c.sql)
		var se *SyntaxError
		if !errors.As(err, &se) {
			t.Errorf("%q: err %v, want a SyntaxError", c.sql, err)
			continue
		}
		if got := se.message(); got != c.msg || strings.Contains(got, "(got ") {
			t.Errorf("%q: %q, want %q", c.sql, got, c.msg)
		}
		if c.pos >= 0 && se.Pos != c.pos {
			t.Errorf("%q: pos %d, want %d", c.sql, se.Pos, c.pos)
		}
	}
}
