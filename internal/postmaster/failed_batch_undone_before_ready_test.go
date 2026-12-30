package postmaster

import (
	"fmt"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// TestFailedAutocommitBatchUndoneBeforeReady: when a statement of an
// autocommit multi-statement message fails, PostgreSQL aborts the message's
// transaction (AbortCurrentTransaction) before it sends ReadyForQuery. So once
// the client has the ReadyForQuery, a table an earlier statement of the
// message created is gone. goopg does it in FrameWriter.OnErrorSent
// (connTxState.runAbortXact), before writeQueryError's ReadyForQuery; the
// dispatcher's deferred abort comes too late, and the test hook holds it back
// so that a return to the old order fails here every time. M0150-0041 found
// TestConnTxSessionNilWhenNotExplicit failing about 1 run in 100 for it.
func TestFailedAutocommitBatchUndoneBeforeReady(t *testing.T) {
	// Hold the deferred cleanup back, so a ReadyForQuery sent before the abort
	// is caught every time.
	testHookBeforeDeferredAbort = func() { time.Sleep(20 * time.Millisecond) }
	defer func() { testHookBeforeDeferredAbort = nil }()
	addr, cat, stop := startCopyExecServer(t)
	defer stop()
	im := cat.(*catalog.InMemory)

	conn := dialAndComplete(t, addr)
	defer conn.Close()
	// The division fails while the statement runs, after CREATE TABLE ran.
	writeQuery(t, conn, "CREATE TABLE zz_one (a int4); INSERT INTO zz_one VALUES (1);")
	readUntilReady(t, conn)
	for i := range 20 {
		name := fmt.Sprintf("zz_failed_batch_%d", i)
		writeQuery(t, conn, "CREATE TABLE "+name+" (a int4); SELECT 1/(a-1) FROM zz_one;")
		readUntilReady(t, conn)
		if _, ok := im.LookupTable(parser.ObjectName{Name: name}); ok {
			t.Fatalf("iteration %d: %s is still in the catalog after the ReadyForQuery of the failed message", i, name)
		}
	}
}
