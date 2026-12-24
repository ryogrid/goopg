package parser

import "testing"

// CREATE and ALTER ROLE are statements like others in a query string; the
// server gets their text.
func TestRoleStmt(t *testing.T) {
	const sql = "-- first\nCREATE ROLE r1 PASSWORD 'a;b'; CREATE TABLE t (a int);\nalter /* c */ user r1 login"
	stmts, err := Parse(sql)
	if err != nil || len(stmts) != 3 {
		t.Fatalf("%d statements, %v", len(stmts), err)
	}
	for i, want := range map[int]RoleStmt{0: {pos: 9, Text: "CREATE ROLE r1 PASSWORD 'a;b';"}, 2: {pos: 64, Alter: true, Text: "alter /* c */ user r1 login"}} {
		if got, ok := stmts[i].(*RoleStmt); !ok || *got != want {
			t.Errorf("statement %d: %+v, want %+v", i, stmts[i], want)
		}
	}
	stmts, err = Parse("CREATE USER MAPPING FOR u SERVER s")
	if _, ok := stmts[0].(*CreateUserMappingStmt); err != nil || !ok {
		t.Errorf("CREATE USER MAPPING: %T, %v", stmts[0], err)
	}
}
