package parser

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func strPtr(s string) *string { return &s }

func addOpt(name, value string) FDWOptionChange { return FDWOptionChange{FDWOptionAdd, name, value} }

// TestParseForeignDDL covers each production of gram.y's foreign data
// statements. Positions are not compared.
func TestParseForeignDDL(t *testing.T) {
	alterOpts := []FDWOptionChange{addOpt("a", "1"), {FDWOptionSet, "b", ""}, {FDWOptionDrop, "c", ""}, addOpt("d", "x")}
	const alterList = "OPTIONS (ADD a '1', SET b '', DROP c, d 'x')"
	fn := func(schema, name string) *ObjectName { return &ObjectName{Schema: schema, Name: name} }
	for _, tc := range []struct {
		sql  string
		want Stmt
	}{
		{"CREATE FOREIGN DATA WRAPPER w", &CreateFdwStmt{Name: "w"}},
		{"CREATE FOREIGN DATA WRAPPER w NO HANDLER VALIDATOR s.v OPTIONS (debug 'true', delimiter ',')",
			&CreateFdwStmt{Name: "w", FuncOptions: []FDWFuncOption{{Name: "handler"}, {Name: "validator", Func: fn("s", "v")}},
				Options: []FDWOptionChange{addOpt("debug", "true"), addOpt("delimiter", ",")}}},
		{"ALTER FOREIGN DATA WRAPPER w HANDLER h NO VALIDATOR " + alterList,
			&AlterFdwStmt{Name: "w", FuncOptions: []FDWFuncOption{{Name: "handler", Func: fn("", "h")}, {Name: "validator"}}, Options: alterOpts}},
		{"ALTER FOREIGN DATA WRAPPER w NO HANDLER", &AlterFdwStmt{Name: "w", FuncOptions: []FDWFuncOption{{Name: "handler"}}}},
		{"ALTER FOREIGN DATA WRAPPER w RENAME TO w2", &AlterFdwStmt{Name: "w", RenameTo: "w2"}},
		{"ALTER FOREIGN DATA WRAPPER w OWNER TO session_user", &AlterFdwStmt{Name: "w", OwnerTo: &RoleSpec{Kind: RoleSpecSessionUser}}},
		{"CREATE SERVER s FOREIGN DATA WRAPPER w", &CreateForeignServerStmt{Name: "s", FdwName: "w"}},
		{"CREATE SERVER IF NOT EXISTS s TYPE 'oracle' VERSION NULL FOREIGN DATA WRAPPER w OPTIONS (host 'h')",
			&CreateForeignServerStmt{IfNotExists: true, Name: "s", Type: strPtr("oracle"), FdwName: "w", Options: []FDWOptionChange{addOpt("host", "h")}}},
		{"CREATE SERVER s VERSION '1' FOREIGN DATA WRAPPER w", &CreateForeignServerStmt{Name: "s", Version: strPtr("1"), FdwName: "w"}},
		{"ALTER SERVER s VERSION '2' " + alterList, &AlterForeignServerStmt{Name: "s", HasVersion: true, Version: strPtr("2"), Options: alterOpts}},
		{"ALTER SERVER s VERSION NULL", &AlterForeignServerStmt{Name: "s", HasVersion: true}},
		{"ALTER SERVER s OPTIONS (SET host 'x')", &AlterForeignServerStmt{Name: "s", Options: []FDWOptionChange{{FDWOptionSet, "host", "x"}}}},
		{"ALTER SERVER s RENAME TO s2", &AlterForeignServerStmt{Name: "s", RenameTo: "s2"}},
		{"ALTER SERVER s OWNER TO CURRENT_USER", &AlterForeignServerStmt{Name: "s", OwnerTo: &RoleSpec{Kind: RoleSpecCurrentUser}}},
		{"CREATE USER MAPPING FOR r SERVER s", &CreateUserMappingStmt{User: RoleSpec{Name: "r"}, Server: "s"}},
		{"CREATE USER MAPPING IF NOT EXISTS FOR PUBLIC SERVER s OPTIONS (user 'x', password '')",
			&CreateUserMappingStmt{IfNotExists: true, User: RoleSpec{Kind: RoleSpecPublic}, Server: "s", Options: []FDWOptionChange{addOpt("user", "x"), addOpt("password", "")}}},
		{"CREATE USER MAPPING FOR USER SERVER s", &CreateUserMappingStmt{User: RoleSpec{Kind: RoleSpecCurrentUser}, Server: "s"}},
		{"ALTER USER MAPPING FOR CURRENT_ROLE SERVER s " + alterList,
			&AlterUserMappingStmt{User: RoleSpec{Kind: RoleSpecCurrentRole}, Server: "s", Options: alterOpts}},
		{"DROP USER MAPPING FOR \"Mixed\" SERVER s", &DropUserMappingStmt{User: RoleSpec{Name: "Mixed"}, Server: "s"}},
		{"DROP USER MAPPING IF EXISTS FOR r SERVER s", &DropUserMappingStmt{IfExists: true, User: RoleSpec{Name: "r"}, Server: "s"}},
		{"IMPORT FOREIGN SCHEMA rs FROM SERVER s INTO ls", &ImportForeignSchemaStmt{RemoteSchema: "rs", Server: "s", LocalSchema: "ls"}},
		{"IMPORT FOREIGN SCHEMA rs LIMIT TO (t1, \"T2\") FROM SERVER s INTO ls OPTIONS (o 'v')",
			&ImportForeignSchemaStmt{RemoteSchema: "rs", ListType: ImportLimitTo, Tables: []ObjectName{{Name: "t1"}, {Name: "T2"}}, Server: "s", LocalSchema: "ls",
				Options: []FDWOptionChange{addOpt("o", "v")}}},
		{"IMPORT FOREIGN SCHEMA rs EXCEPT (t1) FROM SERVER s INTO ls",
			&ImportForeignSchemaStmt{RemoteSchema: "rs", ListType: ImportExcept, Tables: []ObjectName{{Name: "t1"}}, Server: "s", LocalSchema: "ls"}},
	} {
		stmts, err := Parse(tc.sql)
		if err != nil {
			t.Errorf("%s: %v", tc.sql, err)
			continue
		}
		clearPositions(reflect.ValueOf(stmts[0]).Elem())
		if !reflect.DeepEqual(stmts[0], tc.want) {
			t.Errorf("%s:\n got %+v\nwant %+v", tc.sql, stmts[0], tc.want)
		}
	}
}

// clearPositions zeroes the position fields the comparison ignores.
func clearPositions(v reflect.Value) {
	switch s := v.Addr().Interface().(type) {
	case *CreateFdwStmt:
		s.pos = 0
		clearFuncPositions(s.FuncOptions)
	case *AlterFdwStmt:
		s.pos = 0
		clearFuncPositions(s.FuncOptions)
	case *CreateForeignServerStmt:
		s.pos = 0
	case *AlterForeignServerStmt:
		s.pos = 0
	case *CreateUserMappingStmt:
		s.pos = 0
	case *AlterUserMappingStmt:
		s.pos = 0
	case *DropUserMappingStmt:
		s.pos = 0
	case *ImportForeignSchemaStmt:
		s.pos = 0
		for i := range s.Tables {
			s.Tables[i] = ObjectName{Schema: s.Tables[i].Schema, Name: s.Tables[i].Name}
		}
	}
}

func clearFuncPositions(opts []FDWFuncOption) {
	for i := range opts {
		opts[i].Pos = 0
		if f := opts[i].Func; f != nil {
			opts[i].Func = &ObjectName{Schema: f.Schema, Name: f.Name}
		}
	}
}

func TestParseCreateForeignTable(t *testing.T) {
	parse := func(sql string) *CreateTableStmt {
		t.Helper()
		stmts, err := Parse(sql)
		if err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		ct, ok := stmts[0].(*CreateTableStmt)
		if !ok {
			t.Fatalf("%s: got %T", sql, stmts[0])
		}
		return ct
	}
	ct := parse(`CREATE FOREIGN TABLE IF NOT EXISTS s1.ft (a int OPTIONS (n 'x') NOT NULL, CHECK (a > 0)) INHERITS (p) SERVER srv OPTIONS (o 'v')`)
	if ct.ForeignServer != "srv" || !ct.IfNotExists || ct.Name.Schema != "s1" || len(ct.Inherits) != 1 ||
		!reflect.DeepEqual(ct.ForeignOptions, []FDWOptionChange{addOpt("o", "v")}) ||
		!reflect.DeepEqual(ct.Columns[0].FDWOptions, []FDWOptionChange{addOpt("n", "x")}) || !ct.Columns[0].NotNull {
		t.Errorf("plain foreign table: %+v", ct)
	}
	ct = parse(`CREATE FOREIGN TABLE ft PARTITION OF p (a NOT NULL) FOR VALUES FROM (1) TO (10) SERVER srv OPTIONS (o 'v')`)
	if ct.ForeignServer != "srv" || ct.PartitionOf == nil || ct.PartitionOf.Parent.Name != "p" || len(ct.PartitionOf.FromValues) != 1 ||
		len(ct.ForeignOptions) != 1 {
		t.Errorf("foreign partition: %+v", ct)
	}
	if ct = parse(`CREATE FOREIGN TABLE ft () SERVER srv`); ct.ForeignServer != "srv" || len(ct.Columns) != 0 {
		t.Errorf("no columns: %+v", ct)
	}
}

func TestParseAlterForeignTable(t *testing.T) {
	stmts, err := Parse("ALTER FOREIGN TABLE IF EXISTS s1.ft DROP COLUMN a, OPTIONS (SET o 'v')")
	if err != nil {
		t.Fatal(err)
	}
	at, ok := stmts[0].(*AlterTableStmt)
	if !ok || !at.Foreign || !at.IfExists || len(at.Actions) != 2 || at.Actions[1].Kind != AlterTableSetForeignOptions {
		t.Fatalf("got %T %+v", stmts[0], stmts[0])
	}
	if stmts, err = Parse("ALTER TABLE ft DROP COLUMN a"); err != nil || stmts[0].(*AlterTableStmt).Foreign {
		t.Errorf("ALTER TABLE: %+v %v", stmts, err)
	}
}

// TestParseForeignDDLErrors: what the statement parsers used to skip is a
// syntax error now, and CREATE USER keeps failing here so that role DDL gets it.
func TestParseForeignDDLErrors(t *testing.T) {
	for _, sql := range []string{
		"CREATE FOREIGN DATA WRAPPER w VALIDATOR",
		"CREATE FOREIGN DATA WRAPPER w OPTIONS (a)",
		"ALTER FOREIGN DATA WRAPPER w",
		"CREATE SERVER s",
		"CREATE SERVER s FOREIGN DATA WRAPPER w OPTIONS (SET a 'x')",
		"ALTER SERVER s",
		"ALTER SERVER s ADD x",
		"CREATE USER MAPPING FOR r",
		"ALTER USER MAPPING FOR r SERVER s",
		"DROP USER MAPPING r SERVER s",
		"CREATE FOREIGN TABLE ft (a int)",
		"IMPORT FOREIGN SCHEMA rs FROM SERVER s",
		"CREATE USER alice",
	} {
		if stmts, err := Parse(sql); err == nil {
			t.Errorf("%s: accepted as %T", sql, stmts[0])
		}
	}
	_, err := Parse("CREATE USER MAPPING FOR none SERVER s")
	var se *SyntaxError
	if !errors.As(err, &se) || se.Code != "42939" || !strings.Contains(se.Message, `role name "none" is reserved`) {
		t.Errorf("reserved role name: %v", err)
	}
}
