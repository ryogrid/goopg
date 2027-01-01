package postmaster

import (
	"testing"

	"github.com/goopg/goopg/internal/libpq"
)

// TestCopyFromErrorKeepsDetailAndContext pins the ErrorResponse fields of a
// COPY FROM error on the wire: a duplicate key carries PG's DETAIL
// ("Key (i)=(1) already exists.") and CONTEXT ("COPY a, line 1", from
// CopyFromErrorCallback). M0149-0106 found only the primary message sent;
// owner work fixed it. Expected values are PG 18.3's.
func TestCopyFromErrorKeepsDetailAndContext(t *testing.T) {
	addr, _, stop := startCopyExecServer(t)
	defer stop()
	setup := dialAndComplete(t, addr)
	mustRun(t, setup, `CREATE TABLE a (i int PRIMARY KEY)`, `INSERT INTO a VALUES (1)`)
	setup.Close()

	conn := dialAndComplete(t, addr)
	defer conn.Close()
	writeQuery(t, conn, "COPY a FROM STDIN")
	writeFrontendFrame(t, conn, libpq.MsgCopyData, []byte("1\n"))
	writeFrontendFrame(t, conn, libpq.MsgCopyDone, nil)
	var msg, detail, context string
	for _, f := range readUntilReady(t, conn) {
		if f.Type == libpq.MsgErrorResponse {
			msg = errorFieldValue(f.Payload, libpq.FieldMessage)
			detail = errorFieldValue(f.Payload, libpq.FieldDetail)
			context = errorFieldValue(f.Payload, libpq.FieldWhere)
		}
	}
	if msg != `duplicate key value violates unique constraint "a_pkey"` {
		t.Errorf("message = %q", msg)
	}
	if detail != "Key (i)=(1) already exists." {
		t.Errorf("detail = %q, want PG's %q", detail, "Key (i)=(1) already exists.")
	}
	if context != "COPY a, line 1" {
		t.Errorf("context = %q, want PG's %q", context, "COPY a, line 1")
	}
}
