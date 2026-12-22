package postmaster

import "testing"

// TestSavepointOwnRows: what a savepoint wrote is the transaction's own — an
// index scan under a REPEATABLE READ snapshot sees it, UPDATE and ON CONFLICT
// take it for no other transaction's — and ROLLBACK TO undoes the rows a
// foreign key's action removed. Results as in PostgreSQL 18.3.
func TestSavepointOwnRows(t *testing.T) {
	addr, _, stop := startCopyExecServer(t)
	defer stop()
	conn := dialAndComplete(t, addr)
	defer conn.Close()
	mustRun(t, conn, "CREATE TABLE k(a int PRIMARY KEY, b int)", "SET enable_seqscan = off", "SET statement_timeout = '20s'",
		"BEGIN ISOLATION LEVEL REPEATABLE READ", "SELECT 1", "SAVEPOINT a", "INSERT INTO k VALUES (2, 2)")
	wantTrace(t, conn, "SELECT b FROM k WHERE a = 2", "T / D 2 / C SELECT 1 / Z T")
	wantTrace(t, conn, "UPDATE k SET b = 7 WHERE a = 2", "C UPDATE 1 / Z T")
	mustRun(t, conn, "SAVEPOINT b")
	wantTrace(t, conn, "UPDATE k SET b = 8 WHERE a = 2", "C UPDATE 1 / Z T")
	mustRun(t, conn, "ROLLBACK TO b")
	wantTrace(t, conn, "SELECT b FROM k WHERE a = 2", "T / D 7 / C SELECT 1 / Z T")
	wantTrace(t, conn, "UPDATE k SET b = 9 WHERE a = 2", "C UPDATE 1 / Z T")
	mustRun(t, conn, "COMMIT")
	wantTrace(t, conn, "SELECT b FROM k WHERE a = 2", "T / D 9 / C SELECT 1 / Z I")

	// The deleting savepoint is open; the insert waited for it, that is for itself.
	mustRun(t, conn, "BEGIN", "SAVEPOINT a", "UPDATE k SET b = 1 WHERE a = 2", "SAVEPOINT b", "DELETE FROM k WHERE a = 2",
		"INSERT INTO k VALUES (2, 3)", "INSERT INTO k VALUES (2, 3) ON CONFLICT (a) DO UPDATE SET b = 100", "COMMIT")
	wantTrace(t, conn, "SELECT b FROM k WHERE a = 2", "T / D 100 / C SELECT 1 / Z I")

	mustRun(t, conn, "CREATE TABLE c(a int REFERENCES k ON DELETE CASCADE)", "CREATE TABLE n(a int REFERENCES k ON DELETE SET NULL)",
		"INSERT INTO c VALUES (2)", "INSERT INTO n VALUES (2)",
		"BEGIN", "SAVEPOINT a", "DELETE FROM k WHERE a = 2", "ROLLBACK TO a", "COMMIT")
	wantTrace(t, conn, "SELECT a FROM c", "T / D 2 / C SELECT 1 / Z I")
	wantTrace(t, conn, "SELECT a FROM n", "T / D 2 / C SELECT 1 / Z I")

	// An update that a savepoint rolled back is not a concurrent update, also
	// when the transaction around it committed.
	mustRun(t, conn, "BEGIN", "SAVEPOINT a", "UPDATE k SET b = 5", "ROLLBACK TO a", "COMMIT", "BEGIN ISOLATION LEVEL REPEATABLE READ")
	wantTrace(t, conn, "UPDATE k SET b = 6", "C UPDATE 1 / Z T")
	wantTrace(t, conn, "DELETE FROM k", "C DELETE 1 / Z T")
	mustRun(t, conn, "ROLLBACK")
	mustRun(t, conn, "BEGIN", "SAVEPOINT a", "DELETE FROM k", "ROLLBACK TO a", "COMMIT", "BEGIN ISOLATION LEVEL REPEATABLE READ")
	wantTrace(t, conn, "DELETE FROM k", "C DELETE 1 / Z T")
	mustRun(t, conn, "ROLLBACK")
}
