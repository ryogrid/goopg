package parser

import "testing"

// TestParseJSONIsPredicateParity pins IS [NOT] JSON (gram.y :15394
// json_predicate_type_constraint / json_key_uniqueness_constraint_opt): each
// form becomes the keyword-syntax call JSONIsPredicateFunc(x, suffix), the
// suffix being what ruleutils prints after IS JSON (VALUE and WITHOUT UNIQUE
// print nothing, WITH UNIQUE prints WITH UNIQUE KEYS); the NOT form wraps it.
// KEYS is optional, and IS JSON still binds as tightly as IS NULL.
func TestParseJSONIsPredicateParity(t *testing.T) {
	for _, q := range []string{
		`SELECT b IS JSON FROM t`,
		`SELECT b IS NOT JSON FROM t`,
		`SELECT b IS JSON VALUE FROM t`,
		`SELECT b IS JSON ARRAY FROM t`,
		`SELECT b IS JSON OBJECT WITH UNIQUE KEYS FROM t`,
		`SELECT b IS JSON SCALAR WITHOUT UNIQUE FROM t`,
		`SELECT b IS NOT JSON OBJECT WITH UNIQUE FROM t`,
		`SELECT b IS JSON WITHOUT UNIQUE KEYS FROM t`,
		`SELECT * FROM t WHERE b IS JSON AND c IS NOT JSON ARRAY`,
		`SELECT NOT b IS JSON FROM t`,
	} {
		assertParity(t, q)
	}
	for _, q := range []string{
		`SELECT b IS JSON OBJECT ARRAY FROM t`,
		`SELECT b IS JSON WITH KEYS FROM t`,
	} {
		assertBothReject(t, q)
	}
}

// TestJSONIsPredicateShape checks the call the grammar builds.
func TestJSONIsPredicateShape(t *testing.T) {
	for _, c := range []struct {
		q, suffix string
		not       bool
	}{
		{`SELECT b IS JSON`, "", false},
		{`SELECT b IS JSON VALUE`, "", false},
		{`SELECT b IS NOT JSON SCALAR WITH UNIQUE`, " SCALAR WITH UNIQUE KEYS", true},
		{`SELECT b IS JSON OBJECT WITHOUT UNIQUE KEYS`, " OBJECT", false},
	} {
		stmts, err := Parse(c.q)
		if err != nil || len(stmts) != 1 {
			t.Fatalf("%s: %v", c.q, err)
		}
		e := stmts[0].(*SelectStmt).Targets[0].Expr
		if u, ok := e.(*UnaryOp); ok && u.Op == OpNot {
			if !c.not {
				t.Errorf("%s: unexpected NOT", c.q)
			}
			e = u.Operand
		} else if c.not {
			t.Errorf("%s: no NOT", c.q)
		}
		fc, ok := e.(*FuncCall)
		if !ok || fc.Name.Name != JSONIsPredicateFunc || !fc.SQLSyntax || len(fc.Args) != 2 {
			t.Fatalf("%s: got %#v", c.q, e)
		}
		if s, _ := fc.Args[1].(*StringConst); s == nil || s.Value != c.suffix {
			t.Errorf("%s: suffix %#v, want %q", c.q, fc.Args[1], c.suffix)
		}
	}
}
