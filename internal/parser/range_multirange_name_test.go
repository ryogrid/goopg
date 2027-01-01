package parser

import "testing"

// TestRangeMultirangeTypeNameQuoting: gram.y's def_arg is a func_type, so a
// bare `int` in multirange_type_name is pg_catalog.int4 (checkRangeTypeNames
// maps the keyword), while a quoted "int" is a name as written and is marked
// so (M0150-0122).
func TestRangeMultirangeTypeNameQuoting(t *testing.T) {
	for _, c := range []struct {
		sql, name string
		quoted    bool
	}{
		{`CREATE TYPE r AS RANGE (subtype = text, multirange_type_name = int)`, "int", false}, // the executor maps the keyword to int4
		{`CREATE TYPE r AS RANGE (subtype = text, multirange_type_name = "int")`, "int", true},
		{`CREATE TYPE r AS RANGE (subtype = text, multirange_type_name = "Mixed")`, "Mixed", true},
		{`CREATE TYPE r AS RANGE (subtype = text, multirange_type_name = mr)`, "mr", false},
	} {
		stmts, err := Parse(c.sql)
		if err != nil || len(stmts) != 1 {
			t.Errorf("%s: %v", c.sql, err)
			continue
		}
		s, ok := stmts[0].(*CreateTypeStmt)
		if !ok {
			t.Errorf("%s: %T", c.sql, stmts[0])
			continue
		}
		if s.RangeMultirangeName != c.name || s.RangeMultirangeQuoted != c.quoted {
			t.Errorf("%s: name %q quoted %v, want %q %v", c.sql, s.RangeMultirangeName, s.RangeMultirangeQuoted, c.name, c.quoted)
		}
	}
}
