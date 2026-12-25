package postmaster

import (
	"bytes"
	"runtime"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/libpq"
)

// TestSelectBorrowsScanRows: a plain SELECT writes each row before it asks for the
// next one, so that the scan needs no copy of it. Both protocols return the
// right values over many pages.
func TestSelectBorrowsScanRows(t *testing.T) {
	addr, _, stop := startCopyExecServer(t)
	defer stop()
	conn := dialAndCompleteDB(t, addr, "postgres")
	defer conn.Close()
	simple := func(q string) []libpq.Frame {
		writeFrontendFrame(t, conn, libpq.MsgQuery, append([]byte(q), 0))
		return readUntilReady(t, conn)
	}
	const rows = 5000
	if tag, e := commandCompleteTag(t, simple("insert into items select i, 'label of ' || i from generate_series(1, 5000) i")); e != "" {
		t.Fatal(tag, e)
	}
	const q = "select id, label from items"
	want := map[string]bool{}
	for name, frames := range map[string][]libpq.Frame{"simple": simple(q), "extended": extendedExec(t, conn, "s", q)} {
		clear(want)
		for _, f := range frames {
			if f.Type != libpq.MsgDataRow {
				continue
			}
			id, label, _ := strings.Cut(string(f.Payload[6:]), "\x00\x00\x00")
			if label[1:] != "label of "+id {
				t.Fatalf("%s: row %q", name, f.Payload)
			}
			want[id] = true
		}
		if len(want) != rows {
			t.Errorf("%s: %d different rows, want %d", name, len(want), rows)
		}
	}

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	writeFrontendFrame(t, conn, libpq.MsgQuery, append([]byte(q), 0))
	buf := make([]byte, 1<<16)
	for end := []byte("Z\x00\x00\x00\x05I"); ; {
		n, err := conn.Read(buf)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.HasSuffix(buf[:n], end) {
			break
		}
	}
	runtime.ReadMemStats(&after)
	if n := after.Mallocs - before.Mallocs; n > rows/2 {
		t.Errorf("%d allocations for %d rows", n, rows)
	}
}
