package postmaster

import "testing"

const readNoticeFn = `CREATE FUNCTION nf(i int) RETURNS int LANGUAGE plpgsql AS $$ BEGIN RAISE NOTICE 'read %', i; RETURN i; END $$`

// TestCursorsAtTransactionEnd: PreCommit_Portals and AtAbort_Portals. Before a
// commit a WITH HOLD cursor is run to completion and any other is closed; an
// abort drops them all unread. A notice from the cursor's query shows when it
// is pulled. Expected replies were checked against PostgreSQL 18.3.
func TestCursorsAtTransactionEnd(t *testing.T) {
	addr, _, stop := startCopyExecServer(t)
	defer stop()
	conn := dialAndComplete(t, addr)
	defer conn.Close()
	mustRun(t, conn, "CREATE TABLE t(a int)", "INSERT INTO t VALUES (1),(2),(3)", readNoticeFn)

	open := func(decl string) {
		t.Helper()
		mustRun(t, conn, "BEGIN", decl)
		wantTrace(t, conn, "FETCH 1 FROM c", "N NOTICE read 1 / T / D 1 / C FETCH 1 / Z T")
	}
	const plain = "DECLARE c CURSOR FOR SELECT nf(a) FROM t"
	const held = "DECLARE c CURSOR WITH HOLD FOR SELECT nf(a) FROM t"
	const gone = `E 34000 cursor "c" does not exist / Z I`

	open(plain)
	wantTrace(t, conn, "COMMIT", "C COMMIT / Z I")
	wantTrace(t, conn, "FETCH 1 FROM c", gone)
	open(plain)
	wantTrace(t, conn, "ROLLBACK", "C ROLLBACK / Z I")
	wantTrace(t, conn, "FETCH 1 FROM c", gone)
	open(held)
	wantTrace(t, conn, "ROLLBACK", "C ROLLBACK / Z I")
	wantTrace(t, conn, "FETCH 1 FROM c", gone)

	open(held)
	wantTrace(t, conn, "COMMIT", "N NOTICE read 2 / N NOTICE read 3 / C COMMIT / Z I")
	// Held over: neither a later rollback nor a later commit touches it.
	mustRun(t, conn, "BEGIN")
	wantTrace(t, conn, "FETCH 1 FROM c", "T / D 2 / C FETCH 1 / Z T")
	mustRun(t, conn, "ROLLBACK", "BEGIN", "COMMIT")
	wantTrace(t, conn, "FETCH 2 FROM c", "T / D 3 / C FETCH 1 / Z I")
	wantTrace(t, conn, "CLOSE ALL", "C CLOSE CURSOR ALL / Z I")

	// An error while the held cursor is read fails the COMMIT.
	mustRun(t, conn, "BEGIN", "INSERT INTO t VALUES (4)",
		"DECLARE c CURSOR WITH HOLD FOR SELECT 1/(a-2) FROM t")
	wantTrace(t, conn, "COMMIT", "E 22012 division by zero / Z I")
	wantTrace(t, conn, "FETCH 1 FROM c", gone)
	wantTrace(t, conn, "SELECT count(*) FROM t", "T / D 3 / C SELECT 1 / Z I")
}

// TestDeclareCursorOutsideBlock: a cursor without WITH HOLD needs a
// transaction block, which a multi-statement message is.
func TestDeclareCursorOutsideBlock(t *testing.T) {
	addr, _, stop := startCopyExecServer(t)
	defer stop()
	conn := dialAndComplete(t, addr)
	defer conn.Close()
	wantTrace(t, conn, "DECLARE c CURSOR FOR SELECT 1",
		"E 25P01 DECLARE CURSOR can only be used in transaction blocks / Z I")
	wantTrace(t, conn, "DECLARE c CURSOR FOR SELECT 1; FETCH 1 FROM c",
		"C DECLARE CURSOR / T / D 1 / C FETCH 1 / Z I")
	wantTrace(t, conn, "FETCH 1 FROM c", `E 34000 cursor "c" does not exist / Z I`)
	wantTrace(t, conn, "DECLARE c CURSOR WITH HOLD FOR SELECT 1; SELECT 1/0",
		"C DECLARE CURSOR / E 22012 division by zero / Z I")
	wantTrace(t, conn, "DECLARE c CURSOR WITH HOLD FOR SELECT 1", "C DECLARE CURSOR / Z I")
	wantTrace(t, conn, "DECLARE c CURSOR WITH HOLD FOR SELECT 1", `E 42P03 cursor "c" already exists / Z I`)
	wantTrace(t, conn, "FETCH 1 FROM c", "T / D 1 / C FETCH 1 / Z I")
}

// TestPrepareTransactionPortalsAndDeferredChecks: PrepareTransaction fires the
// deferred constraints and deals with cursors itself; a WITH HOLD cursor is
// refused, and any failure ends the transaction.
func TestPrepareTransactionPortalsAndDeferredChecks(t *testing.T) {
	addr, _, stop := startCopyExecServer(t)
	defer stop()
	conn := dialAndComplete(t, addr)
	defer conn.Close()
	mustRun(t, conn, "CREATE TABLE d(a int UNIQUE DEFERRABLE INITIALLY DEFERRED)",
		"BEGIN", "DECLARE c CURSOR WITH HOLD FOR SELECT 1")
	wantTrace(t, conn, "PREPARE TRANSACTION 'x'",
		"E 0A000 cannot PREPARE a transaction that has created a cursor WITH HOLD / Z I")
	mustRun(t, conn, "BEGIN", "INSERT INTO d VALUES (1),(1)")
	wantTrace(t, conn, "PREPARE TRANSACTION 'x'",
		`E 23505 duplicate key value violates unique constraint "d_a_key" / Z I`)
	wantTrace(t, conn, "ROLLBACK PREPARED 'x'",
		`E 42704 prepared transaction with identifier "x" does not exist / Z I`)
	mustRun(t, conn, "BEGIN", "DECLARE c CURSOR FOR SELECT 1")
	wantTrace(t, conn, "PREPARE TRANSACTION 'x'", "C PREPARE TRANSACTION / Z I")
	wantTrace(t, conn, "FETCH 1 FROM c", `E 34000 cursor "c" does not exist / Z I`)
	mustRun(t, conn, "ROLLBACK PREPARED 'x'")
}
