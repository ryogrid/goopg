package parser

import (
	"fmt"
	"testing"
)

func TestParseCreateAggregate(t *testing.T) {
	text := func(p *string) string {
		if p == nil {
			return "none"
		}
		return fmt.Sprintf("%q", *p)
	}
	for sql, want := range map[string]string{
		`CREATE AGGREGATE "A"(x numeric(3,1), int[]) (sfunc = s.f, stype = double precision, initcond = -1.5)`: `A [x numeric; int[]] float8 s.f "-1.5"`,
		`CREATE AGGREGATE a(*) (sfunc = f, stype = s.t[], initcond = '')`:                                      `a [] s.t[] f ""`,
		`CREATE AGGREGATE a (basetype = 'ANY', sfunc1 = f, stype1 = _int8)`:                                    `a [] _int8 f none`,
		`CREATE AGGREGATE a (basetype = varchar(3), sfunc = f, stype = int, "Sfunc" = g)`:                      `a [varchar] int f none [Sfunc]`,
		`CREATE AGGREGATE a(float8 ORDER BY anyelement) (sfunc = f, stype = internal)`:                         `a [float8; anyelement] internal f none ordered 1`,
		`CREATE AGGREGATE a(ORDER BY int) (sfunc = f, stype = internal)`:                                       `a [int] internal f none ordered 0`,
		`CREATE AGGREGATE a(VARIADIC "any" ORDER BY VARIADIC "any") (sfunc = f, stype = int, hypothetical)`:    `a [any] int f none ordered 1 hypothetical`,
	} {
		stmts, err := Parse(sql)
		if err != nil {
			t.Errorf("%s: %v", sql, err)
			continue
		}
		s := stmts[0].(*CreateAggregateStmt)
		typ := func(c ColumnType) string {
			name := c.Name
			if c.Schema != "" {
				name = c.Schema + "." + name
			}
			if c.IsArray {
				name += "[]"
			}
			return name
		}
		got := s.Name.String() + " ["
		for i, a := range s.Args {
			if i > 0 {
				got += "; "
			}
			if a.Name != "" {
				got += a.Name + " "
			}
			got += typ(a.Type)
		}
		got += "] " + typ(*s.SType) + " " + s.SFunc + " " + text(s.InitCond)
		if s.OrderedSet {
			got += fmt.Sprintf(" ordered %d", s.NumDirect)
		}
		if s.Hypothetical {
			got += " hypothetical"
		}
		if s.Unknown != nil {
			got += fmt.Sprintf(" %v", s.Unknown)
		}
		if got != want {
			t.Errorf("%s:\n got %s\nwant %s", sql, got, want)
		}
	}
	for _, sql := range []string{
		"CREATE AGGREGATE a() (sfunc = f, stype = int)",
		"CREATE AGGREGATE a(int)",
		"CREATE AGGREGATE a(int) (sfunc = , stype = int)",
		"CREATE AGGREGATE a(VARIADIC int[] ORDER BY int) (sfunc = f, stype = int)",
		"DROP AGGREGATE a",
		"DROP AGGREGATE a()",
	} {
		if _, err := Parse(sql); err == nil {
			t.Errorf("%s: no error", sql)
		}
	}
	stmts, err := Parse("DROP AGGREGATE a(*), s.b(x int, numeric(3,1)[] ORDER BY text) CASCADE")
	if err != nil {
		t.Fatal(err)
	}
	if d := stmts[0].(*DropProcedureStmt); d.ObjKind != "aggregate" || d.Args == nil || len(d.Args) != 0 || len(d.Extras) != 1 || len(d.Extras[0].Args) != 3 || d.Behavior != DropCascade {
		t.Errorf("%+v", d)
	}
}
