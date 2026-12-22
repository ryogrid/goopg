package postmaster

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/libpq"
)

// TestParseReportsAnalysisErrors: exec_parse_message runs parse analysis, so
// a Parse naming an unknown column fails right there — ErrorResponse with
// 42703 and the column's position, no ParseComplete, and the statement is not
// stored (a later Bind to it fails). psql's \gdesc relies on it (psql
// 001_basic). A Parse that analyses cleanly still answers ParseComplete.
// M0095-0004c1.
func TestParseReportsAnalysisErrors(t *testing.T) {
	addr, _, stop := startCopyExecServer(t)
	defer stop()
	conn := dialAndCompleteDB(t, addr, "postgres")
	defer conn.Close()

	writeFrontendFrame(t, conn, libpq.MsgParse, parsePayload("bad", "SELECT error", nil))
	writeFrontendFrame(t, conn, libpq.MsgSync, nil)
	frames := readUntilReady(t, conn)
	var errPayload string
	for _, f := range frames {
		if f.Type == libpq.MsgParseComplete {
			t.Fatalf("ParseComplete for a statement with an unknown column")
		}
		if f.Type == libpq.MsgErrorResponse {
			errPayload = string(f.Payload)
		}
	}
	for _, want := range []string{"C42703", `column "error" does not exist`, "P8\x00"} {
		if !strings.Contains(errPayload, want) {
			t.Fatalf("ErrorResponse %q lacks %q", errPayload, want)
		}
	}

	// The failed Parse stored nothing.
	writeFrontendFrame(t, conn, libpq.MsgBind, bindPayload("", "bad", nil, nil, nil))
	writeFrontendFrame(t, conn, libpq.MsgSync, nil)
	if _, e := commandCompleteTag(t, readUntilReady(t, conn)); !strings.Contains(e, "26000") {
		t.Fatalf("Bind to the failed statement: %q, want 26000", e)
	}

	if tag, e := commandCompleteTag(t, extendedExec(t, conn, "ok", "SELECT 1 AS x")); e != "" || tag != "SELECT 1" {
		t.Fatalf("good statement: tag %q err %q", tag, e)
	}
}

// TestParseReportsSyntaxErrors: exec_parse_message's raw_parser fails a Parse
// whose query does not parse, so the statement is never stored and a later
// Bind reports 26000 "prepared statement ... does not exist" (pgbench 001
// "sql syntax error"). M0095-0004i6.
func TestParseReportsSyntaxErrors(t *testing.T) {
	addr, _, stop := startCopyExecServer(t)
	defer stop()
	conn := dialAndCompleteDB(t, addr, "postgres")
	defer conn.Close()

	writeFrontendFrame(t, conn, libpq.MsgParse, parsePayload("P_0", "SELECT 1 + ;", nil))
	writeFrontendFrame(t, conn, libpq.MsgSync, nil)
	var errPayload string
	for _, f := range readUntilReady(t, conn) {
		if f.Type == libpq.MsgParseComplete {
			t.Fatalf("ParseComplete for a statement that does not parse")
		}
		if f.Type == libpq.MsgErrorResponse {
			errPayload = string(f.Payload)
		}
	}
	if !strings.Contains(errPayload, "C42601") || !strings.Contains(errPayload, "syntax error") {
		t.Fatalf("ErrorResponse %q, want a 42601 syntax error", errPayload)
	}
	writeFrontendFrame(t, conn, libpq.MsgBind, bindPayload("", "P_0", nil, nil, nil))
	writeFrontendFrame(t, conn, libpq.MsgSync, nil)
	if _, e := commandCompleteTag(t, readUntilReady(t, conn)); !strings.Contains(e, "26000") || !strings.Contains(e, `prepared statement "P_0" does not exist`) {
		t.Fatalf("Bind to the failed statement: %q", e)
	}
}
