package postmaster

import "testing"

// TestProcedureTransactionControl: COMMIT and ROLLBACK in a procedure end the
// transaction the procedure's own statements run in. Expected results were
// checked against PostgreSQL 18.3.
func TestProcedureTransactionControl(t *testing.T) {
	addr, _, stop := startCopyExecServer(t)
	defer stop()
	conn := dialAndComplete(t, addr)
	defer conn.Close()
	mustRun(t, conn, "CREATE TABLE t(a int)",
		`CREATE PROCEDURE p() LANGUAGE plpgsql AS $$ BEGIN
			INSERT INTO t VALUES (1); COMMIT;
			INSERT INTO t VALUES (2); ROLLBACK;
			INSERT INTO t VALUES (3);
		END $$`,
		"CALL p()")
	wantTrace(t, conn, "SELECT a FROM t ORDER BY a", "T / D 1 / D 3 / C SELECT 2 / Z I")

	// What was committed survives a later error, what was not does not.
	wantTrace(t, conn, "DO $$ BEGIN CREATE TABLE kept(a int); COMMIT; CREATE TABLE lost(a int); RAISE 'x'; END $$",
		"E P0001 x / Z I")
	wantTrace(t, conn, "SELECT count(*) FROM kept", "T / D 0 / C SELECT 1 / Z I")
	wantTrace(t, conn, "SELECT count(*) FROM lost", `E 42P01 relation "lost" does not exist / Z I`)

	// SET LOCAL ends with the transaction, SET is undone by ROLLBACK.
	mustRun(t, conn, "SET work_mem = '1MB'",
		"DO $$ BEGIN SET LOCAL work_mem = '2MB'; COMMIT; INSERT INTO t SELECT count(*) + 10 FROM pg_settings WHERE name = 'work_mem' AND setting = '1024'; END $$",
		"DO $$ BEGIN SET work_mem = '3MB'; ROLLBACK; END $$")
	wantTrace(t, conn, "SELECT max(a) FROM t", "T / D 11 / C SELECT 1 / Z I")
	wantTrace(t, conn, "SHOW work_mem", "T / D 1MB / C SHOW / Z I")

	const atomic = "E 2D000 invalid transaction termination / Z I"
	wantTrace(t, conn, "CALL p(); SELECT 1", atomic)
	mustRun(t, conn, "CREATE FUNCTION f() RETURNS int LANGUAGE plpgsql AS $$ BEGIN COMMIT; RETURN 1; END $$")
	wantTrace(t, conn, "SELECT f()", "T / "+atomic)
	wantTrace(t, conn, "DO $$ BEGIN EXECUTE 'CALL p()'; END $$", atomic)
	wantTrace(t, conn, "DO $$ BEGIN PERFORM f(); END $$", atomic)
}
