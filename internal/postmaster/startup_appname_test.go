package postmaster

import (
	"net"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/libpq"
)

// TestStartupApplicationNameIsResetValue: the startup packet's
// application_name is the session's starting value (PGC_S_CLIENT), so RESET
// and RESET ALL restore it rather than the empty boot value. M0150-0092 found
// it applied as a plain SET.
func TestStartupApplicationNameIsResetValue(t *testing.T) {
	addr, stop := startTestServer(t)
	defer stop()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(time.Minute))
	writeStartupPacket(t, conn, map[string]string{"user": "postgres", "application_name": "startapp"})
	r := libpq.NewFrameReader(conn)
	for {
		f, err := r.ReadFrame()
		if err != nil {
			t.Fatalf("drain startup: %v", err)
		}
		if f.Type == libpq.MsgReadyForQuery {
			break
		}
	}
	show := func() string {
		t.Helper()
		writeQuery(t, conn, "SHOW application_name")
		frames := readUntilReady(t, conn)
		if len(frames) < 2 || frames[1].Type != libpq.MsgDataRow {
			t.Fatalf("SHOW frames: %+v", frames)
		}
		dr := frames[1].Payload
		n := int(dr[2])<<24 | int(dr[3])<<16 | int(dr[4])<<8 | int(dr[5])
		return string(dr[6 : 6+n])
	}
	if got := show(); got != "startapp" {
		t.Fatalf("after startup: %q", got)
	}
	for _, reset := range []string{"RESET application_name", "RESET ALL"} {
		writeQuery(t, conn, "SET application_name = 'other'")
		_ = readUntilReady(t, conn)
		writeQuery(t, conn, reset)
		_ = readUntilReady(t, conn)
		if got := show(); got != "startapp" {
			t.Errorf("after SET + %s: %q, want startapp", reset, got)
		}
	}
}
