package postmaster

import (
	"net"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/libpq"
)

// copyInTrace runs a COPY ... FROM STDIN as a simple query, sends data and
// CopyDone, and returns the reply after CopyInResponse.
func copyInTrace(t *testing.T, conn net.Conn, sql, data string) string {
	t.Helper()
	writeQuery(t, conn, sql)
	r := libpq.NewFrameReader(conn)
	f, err := r.ReadFrame()
	if err != nil || f.Type != libpq.MsgCopyInResponse {
		t.Fatalf("%s: got frame %q, %v", sql, f.Type, err)
	}
	writeFrontendFrame(t, conn, byte(libpq.MsgCopyData), []byte(data))
	writeFrontendFrame(t, conn, byte(libpq.MsgCopyDone), nil)
	return strings.Join(frameTrace(readUntilReady(t, conn)), " / ")
}

// TestCommandCompleteAfterCommit: the last statement of a message reports
// success only once its transaction has committed, so a check that fails at the
// end leaves no CommandComplete behind. An earlier statement of the message
// reports at once. Expected replies were checked against PostgreSQL 18.3.
func TestCommandCompleteAfterCommit(t *testing.T) {
	addr, _, stop := startCopyExecServer(t)
	defer stop()
	conn := dialAndComplete(t, addr)
	defer conn.Close()
	mustRun(t, conn, "CREATE TABLE u(a int UNIQUE DEFERRABLE INITIALLY IMMEDIATE)", "INSERT INTO u VALUES (1)")

	const dup = `E 23505 duplicate key value violates unique constraint "u_a_key"`
	wantTrace(t, conn, "INSERT INTO u VALUES (1)", dup+" / Z I")
	wantTrace(t, conn, "INSERT INTO u VALUES (2); INSERT INTO u VALUES (1)", "C INSERT 0 1 / "+dup+" / Z I")
	if got := copyInTrace(t, conn, "COPY u FROM STDIN", "3\n1\n"); got != dup+" / Z I" {
		t.Errorf("COPY FROM STDIN: got %s", got)
	}
	wantTrace(t, conn, "SELECT a FROM u", "T / D 1 / C SELECT 1 / Z I")
	if got := copyInTrace(t, conn, "COPY u FROM STDIN", "3\n4\n"); got != "C COPY 2 / Z I" {
		t.Errorf("COPY FROM STDIN: got %s", got)
	}
	mustRun(t, conn, "BEGIN")
	wantTrace(t, conn, "INSERT INTO u VALUES (1)", dup+" / Z E")
	wantTrace(t, conn, "SELECT 1; SELECT 2", "E 25P02 current transaction is aborted, commands ignored until end of transaction block / Z E")
	mustRun(t, conn, "ROLLBACK")
}

// TestExtendedCopyInBlock: a COPY sent with the extended protocol inside a
// transaction block belongs to the block.
func TestExtendedCopyInBlock(t *testing.T) {
	addr, _, stop := startCopyExecServer(t)
	defer stop()
	conn := dialAndComplete(t, addr)
	defer conn.Close()
	mustRun(t, conn, "CREATE TABLE t(a int)", "BEGIN", "INSERT INTO t VALUES (1)")

	r := extendedReader(t, conn)
	writeFrontendFrame(t, conn, 'P', []byte("\x00COPY t FROM STDIN\x00\x00\x00"))
	writeFrontendFrame(t, conn, 'B', []byte("\x00\x00\x00\x00\x00\x00\x00\x00"))
	writeFrontendFrame(t, conn, 'E', []byte("\x00\x00\x00\x00\x00"))
	writeFrontendFrame(t, conn, 'H', nil)
	for {
		f, err := r.ReadFrame()
		if err != nil {
			t.Fatal(err)
		}
		if f.Type == libpq.MsgCopyInResponse {
			break
		}
		if f.Type == libpq.MsgErrorResponse {
			t.Fatalf("COPY: %q", f.Payload)
		}
	}
	writeFrontendFrame(t, conn, 'd', []byte("2\n3\n"))
	writeFrontendFrame(t, conn, 'c', nil)
	writeFrontendFrame(t, conn, 'S', nil)
	if got := strings.Join(frameTrace(readUntilReady(t, conn)), " / "); got != "C COPY 2 / Z T" {
		t.Errorf("COPY in a block: got %s", got)
	}
	wantTrace(t, conn, "SELECT count(*) FROM t", "T / D 3 / C SELECT 1 / Z T")
	wantTrace(t, conn, "ROLLBACK", "C ROLLBACK / Z I")
	wantTrace(t, conn, "SELECT count(*) FROM t", "T / D 0 / C SELECT 1 / Z I")
}
