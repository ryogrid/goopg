package postmaster

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/libpq"
)

// A client that sends a binary COPY byte by byte, alone and among other statements.
func TestCopyBinaryBytewise(t *testing.T) {
	addr, _, stop := startCopyExecServer(t)
	defer stop()
	conn := dialAndComplete(t, addr)
	defer conn.Close()
	stream := "PGCOPY\n\xff\r\n\x00\x00\x00\x00\x00\x00\x00\x00\x00" +
		"\x00\x02\x00\x00\x00\x04\xff\xff\xff\xff\x00\x00\x00\x03one" +
		"\x00\x02\x00\x00\x00\x04\x00\x00\x00\x02\x00\x00\x00\x03two"
	send := func(query, data string) (tag, errText string) {
		writeQuery(t, conn, query)
		for i := range data {
			writeFrontendFrame(t, conn, libpq.MsgCopyData, []byte(data[i:i+1]))
		}
		writeFrontendFrame(t, conn, libpq.MsgCopyDone, nil)
		for _, f := range readUntilReady(t, conn) {
			switch f.Type {
			case libpq.MsgCommandComplete:
				if s := strings.TrimSuffix(string(f.Payload), "\x00"); strings.HasPrefix(s, "COPY") {
					tag = s
				}
			case libpq.MsgErrorResponse:
				errText = string(f.Payload)
			}
		}
		return tag, errText
	}
	for _, query := range []string{
		"COPY items FROM STDIN WITH (FORMAT binary)",
		"SELECT 1; COPY items FROM STDIN WITH (FORMAT binary); SELECT 2",
	} {
		for _, trailer := range []string{"\xff\xff", ""} {
			if tag, errText := send(query, stream+trailer); tag != "COPY 2" || errText != "" {
				t.Errorf("%s: %q, error %q", query, tag, errText)
			}
		}
		if tag, errText := send(query, stream[:len(stream)-1]); tag != "" || !strings.Contains(errText, "unexpected EOF in COPY data") {
			t.Errorf("%s, a byte missing: %q, error %q", query, tag, errText)
		}
	}
	writeQuery(t, conn, "COPY items TO STDOUT")
	rows := ""
	for _, f := range readUntilReady(t, conn) {
		if f.Type == libpq.MsgCopyData {
			rows += string(f.Payload)
		}
	}
	if want := strings.Repeat("-1\tone\n2\ttwo\n", 4); rows != want {
		t.Errorf("stored %q, want %q", rows, want)
	}
}
