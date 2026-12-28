package postmaster

import (
	"net"
	"strconv"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/libpq"
)

// portalReply sends the messages of a \msg line and shows what comes back:
// "bind <portal> <statement>" is Parse and Bind, "execute <portal> <rows>",
// "describe <portal>", "close <portal>", "sync", "query <statement>", and "begin",
// which is a query.
func portalReply(t *testing.T, conn net.Conn, text string) string {
	t.Helper()
	var out []string
	read := func() {
		for _, f := range readUntilReady(t, conn) {
			switch f.Type {
			case libpq.MsgPortalSuspended:
				out = append(out, "suspended")
			case libpq.MsgReadyForQuery:
				out = append(out, "ready "+string(f.Payload))
			case libpq.MsgEmptyQueryResponse:
				out = append(out, "empty")
			case libpq.MsgNoData:
				out = append(out, "no data")
			case libpq.MsgRowDescription:
				out = append(out, "columns")
			default:
				out = append(out, extendedFrame(t, f)...)
			}
		}
	}
	for _, m := range strings.Split(text, "; ") {
		verb, arg, _ := strings.Cut(m, " ")
		portal, rest, _ := strings.Cut(arg, " ")
		switch verb {
		case "bind":
			writeFrontendFrame(t, conn, libpq.MsgParse, parsePayload("", rest, nil))
			writeFrontendFrame(t, conn, libpq.MsgBind, bindPayload(portal, "", nil, nil, nil))
		case "execute":
			n, err := strconv.Atoi(rest)
			if err != nil {
				t.Fatal(err)
			}
			writeFrontendFrame(t, conn, libpq.MsgExecute, executePayload(portal, int32(n)))
		case "describe":
			writeFrontendFrame(t, conn, libpq.MsgDescribe, describePayload('P', portal))
		case "close":
			writeFrontendFrame(t, conn, libpq.MsgClose, append([]byte{'P'}, cstring(portal)...))
		case "sync":
			writeFrontendFrame(t, conn, libpq.MsgSync, nil)
			read()
		case "begin":
			writeFrontendFrame(t, conn, libpq.MsgQuery, cstring("BEGIN"))
			read()
		case "query":
			writeFrontendFrame(t, conn, libpq.MsgQuery, cstring(arg))
			read()
		default:
			t.Fatalf("message %q", m)
		}
	}
	return strings.Join(out, "\n")
}

// TestExtendedPipeline: the Execute messages up to a Sync are one transaction.
func TestExtendedPipeline(t *testing.T) {
	runExtendedScript(t, "extended_pipeline", map[string]string{
		`\msg bind p SELECT count(*) FROM t; bind q INSERT INTO t VALUES (21); execute q 0; execute p 0; sync`: "the snapshot of a portal is that of its first Execute, not of Bind",
		`\msg bind  INSERT INTO t VALUES (60); execute  0; query SELECT count(*) FROM t WHERE a = 60; sync`: "the pipeline ends before the Query, not at Sync",
	})
}

// TestExtendedPortal: Execute with a number of rows, portals that end with their
// transaction, and results that are there before the first row goes out.
func TestExtendedPortal(t *testing.T) {
	runExtendedScript(t, "extended_portal", nil)
}

// TestExtendedPortalClose: the end of a portal fails if its foreign scan cannot close
// the remote cursor.
func TestExtendedPortalClose(t *testing.T) {
	runExtendedScript(t, "extended_portal_close", nil)
}
