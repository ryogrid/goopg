package plpgsql

import (
	"testing"

	"github.com/goopg/goopg/internal/parser"
)

func raiseOf(t *testing.T, body string) *RaiseStmt {
	t.Helper()
	fn, err := Parse("BEGIN " + body + " END")
	if err != nil {
		t.Fatalf("parse %q: %v", body, err)
	}
	for _, s := range fn.Statements {
		if r, ok := s.(*RaiseStmt); ok {
			return r
		}
	}
	t.Fatalf("no RAISE in %q", body)
	return nil
}

// TestRaiseUsingOptions pins pl_gram.y stmt_raise: the format string and its
// arguments stop at a top-level USING, each `name = expr` option keeps its
// expression text, SQLSTATE 'xxxxx' is a condition, and bare RAISE re-raises.
func TestRaiseUsingOptions(t *testing.T) {
	r := raiseOf(t, "RAISE NOTICE USING message = sqlstate;")
	if r.Level != "notice" || r.HasFormat || len(r.Options) != 1 || r.Options[0].Name != "MESSAGE" || !isColumn(r.Options[0].Expr, "sqlstate") {
		t.Fatalf("got %+v", r)
	}
	r = raiseOf(t, "RAISE EXCEPTION 'a %, b', f(1, 2) USING DETAIL = 'x, y', HINT := h || 'z';")
	if r.Format != "a %, b" || len(r.Params) != 1 || len(r.Options) != 2 ||
		r.Options[0].Name != "DETAIL" || r.Options[1].Name != "HINT" {
		t.Fatalf("got %+v", r)
	}
	r = raiseOf(t, "RAISE SQLSTATE '22012' USING message = 'm';")
	if r.SQLState != "22012" || r.ConditionName != "" || r.Level != "exception" {
		t.Fatalf("got %+v", r)
	}
	r = raiseOf(t, "RAISE division_by_zero;")
	if r.ConditionName != "division_by_zero" || r.HasFormat {
		t.Fatalf("got %+v", r)
	}
	if r = raiseOf(t, "RAISE;"); !r.ReRaise {
		t.Fatalf("bare RAISE not a re-raise: %+v", r)
	}
	for body, want := range map[string]string{
		"RAISE EXCEPTION USING foo = 1;": `unrecognized RAISE statement option at or near "foo"`,
		"RAISE NOTICE USING detail 1;":   `syntax error, expected "=" at or near "1"`,
		"RAISE NOTICE '%', 1, 2;":        `too many parameters specified for RAISE`,
		"RAISE NOTICE '% %%';":           `too few parameters specified for RAISE`,
		"RAISE NOTICE 'a' 'b';":          `syntax error at or near "'b'"`,
		"RAISE SQLSTATE 'x';":            `invalid SQLSTATE code at or near "'x'"`,
		"RAISE nosuch;":                  `unrecognized exception condition "nosuch"`,
		"RAISE NOTICE '%', 1 2;":         `syntax error at or near "2"`,
	} {
		if _, err := Parse("BEGIN " + body + " END"); err == nil || err.Error() != want {
			t.Errorf("%s: %v, want %s", body, err, want)
		}
	}
}

func isColumn(e parser.Expr, name string) bool {
	c, ok := e.(*parser.ColumnRef)
	return ok && c.Column == name
}
