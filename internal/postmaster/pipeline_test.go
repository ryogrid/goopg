package postmaster

import (
	"net"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/libpq"
)

func pipelineExecute(t *testing.T, conn net.Conn, sql string) {
	t.Helper()
	writeFrontendFrame(t, conn, libpq.MsgParse, parsePayload("", sql, nil))
	writeFrontendFrame(t, conn, libpq.MsgBind, bindPayload("", "", nil, nil, nil))
	writeFrontendFrame(t, conn, libpq.MsgExecute, executePayload("", 0))
}

// TestPipelineEnds: COPY and NOTIFY belong to the transaction of the pipeline, and a
// client that goes away without a Sync has not committed.
func TestPipelineEnds(t *testing.T) {
	addr := startFdwCluster(t)
	conn := dialAndCompleteDB(t, addr, "postgres")
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(time.Minute))
	for _, sql := range []string{"CREATE TABLE t (a int)", "LISTEN ch"} {
		portalReply(t, conn, "query "+sql)
	}
	count := func(what, want string) {
		t.Helper()
		if got := portalReply(t, conn, "query SELECT count(*) FROM t"); got != "columns\n= "+want+"\nSELECT 1\nready I" {
			t.Errorf("%s: got %s, want %s rows", what, got, want)
		}
	}
	notified := func() (n int) {
		for _, f := range readUntilReady(t, conn) {
			if f.Type == libpq.MsgNotificationResponse {
				n++
			}
		}
		return n
	}
	for _, c := range []struct {
		last, rows string
		notified   int
	}{{"SELECT 1/0", "0", 0}, {"SELECT 1", "3", 1}} {
		pipelineExecute(t, conn, "INSERT INTO t VALUES (1)")
		pipelineExecute(t, conn, "NOTIFY ch")
		pipelineExecute(t, conn, "COPY t FROM STDIN")
		writeFrontendFrame(t, conn, libpq.MsgCopyData, []byte("2\n3\n"))
		writeFrontendFrame(t, conn, libpq.MsgCopyDone, nil)
		pipelineExecute(t, conn, "COPY t TO STDOUT")
		pipelineExecute(t, conn, c.last)
		writeFrontendFrame(t, conn, libpq.MsgSync, nil)
		if got := notified(); got != c.notified {
			t.Errorf("%s: %d notifications, want %d", c.last, got, c.notified)
		}
		count(c.last, c.rows)
	}

	gone := dialAndCompleteDB(t, addr, "postgres")
	pipelineExecute(t, gone, "INSERT INTO t VALUES (4)")
	pipelineExecute(t, gone, "SELECT pg_advisory_xact_lock(1)")
	writeFrontendFrame(t, gone, libpq.MsgFlush, nil)
	portalReply(t, conn, "query SELECT pg_sleep(0.3)")
	gone.Close()
	portalReply(t, conn, "query SELECT pg_advisory_lock(1)") // waits for the end of the other session
	count("client is gone", "3")
}
