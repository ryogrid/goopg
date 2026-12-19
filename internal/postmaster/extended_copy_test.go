package postmaster

import (
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/libpq"
)

// TestExtendedProtocolCopy: COPY runs from an extended-protocol Execute as in
// PG (exec_execute_message → DoCopy). FROM STDIN answers CopyInResponse,
// takes CopyData/CopyDone (a Sync sent early is ignored, CopyGetData),
// answers CommandComplete and leaves ReadyForQuery to the Sync; TO STDOUT
// streams CopyOutResponse/CopyData/CopyDone + CommandComplete. A message
// other than CopyData/CopyDone/CopyFail/Flush/Sync during COPY IN is
// "unexpected message type 0x50 during COPY from stdin" followed by FATAL
// "terminating connection because protocol synchronization was lost" and
// the connection closes — psql 001_basic's COPY-in-a-pipeline step.
// M0095-0004c4.
func TestExtendedProtocolCopy(t *testing.T) {
	addr, _, stop := startCopyExecServer(t)
	defer stop()

	conn := dialAndCompleteDB(t, addr, "postgres")
	defer conn.Close()
	writeFrontendFrame(t, conn, libpq.MsgParse, parsePayload("", "COPY items FROM STDIN", nil))
	writeFrontendFrame(t, conn, libpq.MsgBind, bindPayload("", "", nil, nil, nil))
	writeFrontendFrame(t, conn, libpq.MsgExecute, executePayload("", 0))
	writeFrontendFrame(t, conn, libpq.MsgSync, nil) // ignored during COPY IN
	writeFrontendFrame(t, conn, libpq.MsgCopyData, []byte("1\tone\n2\ttwo\n"))
	writeFrontendFrame(t, conn, libpq.MsgCopyDone, nil)
	writeFrontendFrame(t, conn, libpq.MsgSync, nil)
	frames := readUntilReady(t, conn)
	var types []byte
	for _, f := range frames {
		types = append(types, f.Type)
	}
	if !strings.Contains(string(types), "12G") {
		t.Fatalf("frames %q: want ParseComplete, BindComplete, CopyInResponse", types)
	}
	if tag, e := commandCompleteTag(t, frames); e != "" || tag != "COPY 2" {
		t.Fatalf("COPY FROM STDIN: tag %q err %q (frames %q)", tag, e, types)
	}

	writeFrontendFrame(t, conn, libpq.MsgParse, parsePayload("", "COPY items TO STDOUT", nil))
	writeFrontendFrame(t, conn, libpq.MsgBind, bindPayload("", "", nil, nil, nil))
	writeFrontendFrame(t, conn, libpq.MsgExecute, executePayload("", 0))
	writeFrontendFrame(t, conn, libpq.MsgSync, nil)
	frames = readUntilReady(t, conn)
	var data strings.Builder
	sawOut := false
	for _, f := range frames {
		switch f.Type {
		case libpq.MsgCopyOutResponse:
			sawOut = true
		case libpq.MsgCopyData:
			data.Write(f.Payload)
		}
	}
	if tag, e := commandCompleteTag(t, frames); !sawOut || e != "" || tag != "COPY 2" || data.String() != "1\tone\n2\ttwo\n" {
		t.Fatalf("COPY TO STDOUT: out %v tag %q err %q data %q", sawOut, tag, e, data.String())
	}

	// A Parse pipelined behind COPY FROM STDIN loses protocol sync.
	conn2 := dialAndCompleteDB(t, addr, "postgres")
	defer conn2.Close()
	writeFrontendFrame(t, conn2, libpq.MsgParse, parsePayload("", "COPY items FROM STDIN", nil))
	writeFrontendFrame(t, conn2, libpq.MsgBind, bindPayload("", "", nil, nil, nil))
	writeFrontendFrame(t, conn2, libpq.MsgExecute, executePayload("", 0))
	writeFrontendFrame(t, conn2, libpq.MsgParse, parsePayload("", "SELECT 'val1'", nil))
	writeFrontendFrame(t, conn2, libpq.MsgSync, nil)
	_ = conn2.SetDeadline(time.Now().Add(5 * time.Second))
	r := libpq.NewFrameReader(conn2)
	var errs []string
	for {
		f, err := r.ReadFrame()
		if err != nil {
			break // the server closed the connection
		}
		if f.Type == libpq.MsgErrorResponse {
			errs = append(errs, string(f.Payload))
		}
		if f.Type == libpq.MsgReadyForQuery {
			t.Fatalf("ReadyForQuery after a protocol sync loss; errors %q", errs)
		}
	}
	if len(errs) != 2 || !strings.Contains(errs[0], "unexpected message type 0x50 during COPY from stdin") ||
		!strings.Contains(errs[1], "SFATAL") || !strings.Contains(errs[1], "terminating connection because protocol synchronization was lost") {
		t.Fatalf("errors %q", errs)
	}
}
