package parser

import (
	"fmt"
	"reflect"
	"testing"
)

func TestParseAlterExtension(t *testing.T) {
	one := func(sql string) Stmt {
		t.Helper()
		stmts, err := Parse(sql)
		if err != nil || len(stmts) != 1 {
			t.Fatalf("%s: %v %v", sql, stmts, err)
		}
		return stmts[0]
	}
	if s := one("ALTER EXTENSION postgres_fdw UPDATE").(*AlterExtensionStmt); s.Name != "postgres_fdw" || s.Versions != nil {
		t.Errorf("%+v", s)
	}
	if s := one("ALTER EXTENSION x UPDATE TO '1.1' TO v2").(*AlterExtensionStmt); !reflect.DeepEqual(s.Versions, []string{"1.1", "v2"}) {
		t.Errorf("%+v", s)
	}
	if s := one(`ALTER EXTENSION "X" SET SCHEMA s`).(*AlterExtensionSchemaStmt); s.Name != "X" || s.Schema != "s" {
		t.Errorf("%+v", s)
	}
	if s := one("LOAD 'postgres_fdw'").(*LoadStmt); s.File != "postgres_fdw" {
		t.Errorf("%+v", s)
	}
	if s := one("CREATE EXTENSION x SCHEMA a VERSION '1' SCHEMA b").(*CreateExtensionStmt); !s.Has("version") || s.Has("cascade") || fmt.Sprint(s.Repeated()) != "40 true" {
		t.Errorf("%+v", s)
	}
	for _, tc := range []struct{ member, want string }{
		{"FOREIGN DATA WRAPPER w", "foreign-data wrapper w"},
		{"TABLE s.t", "table s.t"},
		{"MATERIALIZED VIEW m", "materialized view m"},
		{"PROCEDURAL LANGUAGE l", "language l"},
		{"DATABASE d", "database d"},
		{"AGGREGATE a(int4)", "aggregate a"},
		{"CAST (int4 AS text)", "cast [int4 text]"},
		{"OPERATOR === (int4, text)", "operator ==="},
		{"OPERATOR CLASS oc USING btree", "operator class oc"},
		{"TRANSFORM FOR int4 LANGUAGE sql", "transform int4 sql"},
		{"FUNCTION f(int, OUT text)", "function f 2"},
		{"PROCEDURE p()", "procedure p 0"},
		{"ROUTINE r", "routine r nil"},
	} {
		for _, action := range []string{"ADD", "DROP"} {
			s := one("ALTER EXTENSION x " + action + " " + tc.member).(*AlterExtensionContentsStmt)
			got := ""
			argc := func(a []FunctionArg) string {
				if a == nil {
					return "nil"
				}
				return fmt.Sprint(len(a))
			}
			switch m := s.Member.(type) {
			case *DropCompatStmt:
				got = m.ObjType + " "
				switch {
				case m.CastTypes != nil:
					got += fmt.Sprint(m.CastTypes)
				case m.TransformType != "":
					got += m.TransformType + " " + m.TransformLang
				default:
					got += m.Names[0].String()
				}
			case *DropFunctionStmt:
				got = "function " + m.Name.String() + " " + argc(m.Args)
			case *DropProcedureStmt:
				got = m.ObjKind + " " + m.Name.String() + " " + argc(m.Args)
			}
			if got != tc.want || s.Add != (action == "ADD") || s.Name != "x" {
				t.Errorf("%s %s: got %q %+v", action, tc.member, got, s)
			}
		}
	}
	for _, sql := range []string{"ALTER EXTENSION x", "ALTER EXTENSION x UPDATE TO", "ALTER EXTENSION x RENAME TO y", "LOAD x"} {
		if _, err := Parse(sql); err == nil {
			t.Errorf("%s: no error", sql)
		}
	}
}

func TestParseLinkSymbol(t *testing.T) {
	for sql, want := range map[string]string{
		"CREATE FUNCTION f() RETURNS int LANGUAGE c AS 'lib', 'sym'": "sym",
		"CREATE FUNCTION f() RETURNS int AS 'lib' LANGUAGE c":        "",
	} {
		stmts, err := Parse(sql)
		if err != nil {
			t.Fatal(err)
		}
		if f := stmts[0].(*CreateFunctionStmt); f.Body != "lib" || f.LinkSymbol != want {
			t.Errorf("%s: %q %q", sql, f.Body, f.LinkSymbol)
		}
	}
}
