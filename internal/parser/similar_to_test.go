package parser

import "testing"

// SIMILAR TO is `~ similar_to_escape(pattern [, escape])`, as in gram.y.
func TestParseSimilarTo(t *testing.T) {
	for _, c := range []struct {
		sql  string
		op   OpCode
		args int
	}{
		{`SELECT x SIMILAR TO 'a%'`, OpRegexMatch, 1},
		{`SELECT x SIMILAR TO p ESCAPE '#'`, OpRegexMatch, 2},
		{`SELECT x NOT SIMILAR TO p`, OpRegexNoMatch, 1},
		{`SELECT x NOT SIMILAR TO 'a%' ESCAPE NULL`, OpRegexNoMatch, 2},
	} {
		stmts, err := Parse(c.sql)
		if err != nil {
			t.Fatalf("%s: %v", c.sql, err)
		}
		op, ok := stmts[0].(*SelectStmt).Targets[0].Expr.(*BinaryOp)
		if !ok || op.Op != c.op {
			t.Fatalf("%s: %#v", c.sql, stmts[0].(*SelectStmt).Targets[0].Expr)
		}
		fc, ok := op.Right.(*FuncCall)
		if !ok || fc.Name.Schema != "pg_catalog" || fc.Name.Name != "similar_to_escape" || len(fc.Args) != c.args {
			t.Errorf("%s: right operand %#v", c.sql, op.Right)
		}
	}
}

// Both spellings of substring with an escape are a call with three arguments;
// their types tell it from substring(string from start for count).
func TestParseSubstringSimilar(t *testing.T) {
	for _, sql := range []string{
		`SELECT SUBSTRING(x SIMILAR 'a#"b#"c' ESCAPE '#')`,
		`SELECT SUBSTRING(x SIMILAR p ESCAPE e)`,
		`SELECT SUBSTRING(x FROM 'a#"b#"c' FOR '#')`,
		`SELECT SUBSTRING(x FROM p FOR NULL)`,
		`SELECT SUBSTRING(x FROM 2 FOR 3)`,
	} {
		stmts, err := Parse(sql)
		if err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		fc, ok := stmts[0].(*SelectStmt).Targets[0].Expr.(*FuncCall)
		if !ok || fc.Name.Name != "substring" || len(fc.Args) != 3 || !fc.SQLSyntax {
			t.Errorf("%s: %#v", sql, stmts[0].(*SelectStmt).Targets[0].Expr)
		}
	}
}
