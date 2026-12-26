package postmaster

import (
	"fmt"
	"testing"
)

// SET TRANSACTION ISOLATION LEVEL and AND CHAIN decide the level a block runs at: under
// SERIALIZABLE the second of two transactions with a write skew fails, and under
// REPEATABLE READ an update of a row that another transaction has changed.
func TestSetTransactionAndChainTakeEffect(t *testing.T) {
	addr, _, stop := startCopyExecServer(t)
	defer stop()
	c1, c2 := dialAndComplete(t, addr), dialAndComplete(t, addr)
	defer c1.Close()
	defer c2.Close()
	r1, r2 := extendedReader(t, c1), extendedReader(t, c2)
	ok1 := func(q string) {
		t.Helper()
		if f := simpleStmt(t, c1, r1, q); hasError(f) {
			t.Fatalf("%s: %+v", q, f)
		}
	}
	ok2 := func(q string) {
		t.Helper()
		if f := simpleStmt(t, c2, r2, q); hasError(f) {
			t.Fatalf("%s: %+v", q, f)
		}
	}
	for i, begin := range [][]string{
		{"BEGIN", "SET TRANSACTION ISOLATION LEVEL %s"},
		{"BEGIN; SET TRANSACTION ISOLATION LEVEL %s"},
		{"BEGIN", "SET transaction_isolation = '%s'"},
		{"BEGIN ISOLATION LEVEL %s", "SELECT 1", "COMMIT AND CHAIN"},
		{"BEGIN ISOLATION LEVEL %s; ROLLBACK AND CHAIN"},
	} {
		start := func(run func(string), level string) {
			for _, q := range begin {
				if q != "BEGIN" && q != "SELECT 1" && q != "COMMIT AND CHAIN" {
					q = fmt.Sprintf(q, level)
				}
				run(q)
			}
		}
		ok1("DELETE FROM items; INSERT INTO items VALUES (5, 'apple'), (7, 'pear')")
		start(ok1, "serializable")
		start(ok2, "serializable")
		ok1("UPDATE items SET label = 'apple' WHERE label = 'pear'")
		ok2("UPDATE items SET label = 'pear' WHERE label = 'apple'")
		ok1("COMMIT")
		if f := simpleStmt(t, c2, r2, "COMMIT"); !errorContains(f, "40001") {
			t.Errorf("%d: the second commit of a write skew: %+v", i, f)
		}

		ok1("DELETE FROM items; INSERT INTO items VALUES (5, 'apple')")
		start(ok1, "repeatable read")
		ok1("SELECT * FROM items")
		ok2("UPDATE items SET label = 'x'")
		if f := simpleStmt(t, c1, r1, "UPDATE items SET label = 'y' WHERE label = 'apple'"); !errorContains(f, "40001") {
			t.Errorf("%d: an update of a changed row under REPEATABLE READ: %+v", i, f)
		}
		ok1("ROLLBACK")
	}
}
