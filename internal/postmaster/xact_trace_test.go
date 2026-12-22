package postmaster

import (
	"net"
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/libpq"
)

// frameTrace renders backend frames one string each, keeping what the
// transaction tests care about:
//
//	T            RowDescription          D a|b        DataRow
//	C INSERT 0 1 CommandComplete         Z I          ReadyForQuery
//	E 23505 msg  ErrorResponse           N NOTICE msg NoticeResponse
//	A ch text    NotificationResponse
//
// and the bare type byte for anything else. ParameterStatus is left out.
func frameTrace(frames []libpq.Frame) []string {
	var out []string
	for _, f := range frames {
		if f.Type == libpq.MsgParameterStatus {
			continue
		}
		s := string(f.Type)
		switch f.Type {
		case libpq.MsgCommandComplete:
			s += " " + strings.TrimRight(string(f.Payload), "\x00")
		case libpq.MsgReadyForQuery:
			s += " " + string(f.Payload)
		case libpq.MsgErrorResponse, libpq.MsgNoticeResponse:
			code, sev := "", ""
			for _, fld := range strings.Split(string(f.Payload), "\x00") {
				if fld == "" {
					continue
				}
				switch fld[0] {
				case 'C':
					code = fld[1:]
				case 'V':
					sev = fld[1:]
				case 'M':
					if f.Type == libpq.MsgErrorResponse {
						s += " " + code + " " + fld[1:]
					} else {
						s += " " + sev + " " + fld[1:]
					}
				}
			}
		case libpq.MsgDataRow:
			s += " " + dataRowText(f.Payload)
		case libpq.MsgNotificationResponse:
			s += " " + strings.ReplaceAll(strings.TrimRight(string(f.Payload[4:]), "\x00"), "\x00", " ")
		}
		out = append(out, s)
	}
	return out
}

func dataRowText(p []byte) string {
	n := int(p[0])<<8 | int(p[1])
	p = p[2:]
	var cells []string
	for i := 0; i < n; i++ {
		l := int(int32(uint32(p[0])<<24 | uint32(p[1])<<16 | uint32(p[2])<<8 | uint32(p[3])))
		p = p[4:]
		if l < 0 {
			cells = append(cells, "NULL")
			continue
		}
		cells = append(cells, string(p[:l]))
		p = p[l:]
	}
	return strings.Join(cells, "|")
}

// simpleTrace sends sql as one Query message and returns the reply's trace.
func simpleTrace(t *testing.T, conn net.Conn, sql string) []string {
	t.Helper()
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
	writeQuery(t, conn, sql)
	return frameTrace(readUntilReady(t, conn))
}

// wantTrace runs sql and compares the reply, given as frames joined by " / ".
func wantTrace(t *testing.T, conn net.Conn, sql, want string) {
	t.Helper()
	if got := strings.Join(simpleTrace(t, conn, sql), " / "); got != want {
		t.Errorf("%s\n got %s\nwant %s", sql, got, want)
	}
}

// mustRun runs statements, each of which must succeed.
func mustRun(t *testing.T, conn net.Conn, sqls ...string) {
	t.Helper()
	for _, sql := range sqls {
		for _, f := range simpleTrace(t, conn, sql) {
			if strings.HasPrefix(f, "E ") {
				t.Fatalf("%s: %s", sql, f)
			}
		}
	}
}
