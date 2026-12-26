package parser

import (
	"fmt"
	"testing"
)

// TestParseCharTypmodLiteral: a literal with modifiers before the string is a cast
// with them, for every spelling that gram.y has.
func TestParseCharTypmodLiteral(t *testing.T) {
	for sql, want := range map[string]string{
		"char(20) 'x'":                  "bpchar[20]",
		"varchar(10) 'x'":               "varchar[10]",
		"bpchar(5) 'x'":                 "bpchar[5]",
		"nchar(5) 'x'":                  "bpchar[5]",
		"national character(5) 'x'":     "bpchar[5]",
		"national char varying(5) 'x'":  "varchar[5]",
		"character varying(5) 'x'":      "varchar[5]",
		"bit varying(5) '1'":            "varbit[5]",
		"numeric(3,-1) '1'":             "numeric[3 -1]",
		"pg_catalog.numeric(3,1) '1'":   "numeric[3 1]",
		`"numeric"(3,1) '1'`:            "numeric[3 1]",
		"timestamp(2) with time zone '1'": "timestamptz[2]",
		"time(2) without time zone '1'": "time[2]",
	} {
		stmts, err := Parse("SELECT " + sql)
		if err != nil {
			t.Errorf("%s: %v", sql, err)
			continue
		}
		c, ok := stmts[0].(*SelectStmt).Targets[0].Expr.(*CastExpr)
		if !ok {
			t.Errorf("%s: %T, want a cast", sql, stmts[0].(*SelectStmt).Targets[0].Expr)
		} else if got := fmt.Sprintf("%s%v", c.Type.Name, c.Typmods); got != want {
			t.Errorf("%s: %s, want %s", sql, got, want)
		}
	}
	for _, sql := range []string{"text(5) 'foo'", "char(x) 'foo'", `"char"(3) 'x'`, "numeric(3,1001) '1'", "numeric(3,1)"} {
		if stmts, err := Parse("SELECT " + sql); err == nil {
			if _, ok := stmts[0].(*SelectStmt).Targets[0].Expr.(*CastExpr); ok {
				t.Errorf("%s: a cast", sql)
			}
		}
	}
}
