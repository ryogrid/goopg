package postmaster

import "testing"

// TestPLpgSQLReturnFromNestedBlock: RETURN in a nested block or a loop leaves
// the function with its value, in trigger functions too. Expected results were
// checked against PostgreSQL 18.3.
func TestPLpgSQLReturnFromNestedBlock(t *testing.T) {
	addr, _, stop := startCopyExecServer(t)
	defer stop()
	conn := dialAndComplete(t, addr)
	defer conn.Close()
	for _, c := range []struct{ body, want string }{
		{"BEGIN BEGIN RETURN 1; END; RETURN 9; END", "1"},
		{"BEGIN BEGIN BEGIN RETURN 2; END; RETURN 8; END; RETURN 9; END", "2"},
		{"BEGIN BEGIN RETURN 3; EXCEPTION WHEN others THEN RETURN 8; END; RETURN 9; END", "3"},
		{"BEGIN BEGIN PERFORM 1/0; EXCEPTION WHEN others THEN BEGIN RETURN 4; END; END; RETURN 9; END", "4"},
		{"BEGIN FOR i IN 1..3 LOOP BEGIN IF i = 2 THEN RETURN i + 3; END IF; END; END LOOP; RETURN 9; END", "5"},
		{"BEGIN BEGIN RETURN NULL; END; RETURN 9; END", "NULL"},
	} {
		mustRun(t, conn, "CREATE OR REPLACE FUNCTION f() RETURNS int LANGUAGE plpgsql AS $$ "+c.body+" $$")
		wantTrace(t, conn, "SELECT f()", "T / D "+c.want+" / C SELECT 1 / Z I")
	}

	mustRun(t, conn, "CREATE TABLE t(a int)",
		"CREATE FUNCTION tf() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN "+
			"FOR i IN 1..3 LOOP IF new.a = i THEN RETURN NULL; END IF; END LOOP; "+
			"LOOP BEGIN new.a := new.a + 100; RETURN new; END; END LOOP; END $$",
		"CREATE TRIGGER g BEFORE INSERT ON t FOR EACH ROW EXECUTE FUNCTION tf()",
		"INSERT INTO t VALUES (1), (2), (3), (4)")
	wantTrace(t, conn, "SELECT a FROM t", "T / D 104 / C SELECT 1 / Z I")
}
