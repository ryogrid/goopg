package postmaster

import (
	"net"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/libpq"
)

// TestCopyFromChecksInsertPrivilege: COPY FROM needs INSERT on the table or on
// every copied column (DoCopy). It used to check nothing.
func TestCopyFromChecksInsertPrivilege(t *testing.T) {
	addr, _, stop := startCopyExecServer(t)
	defer stop()
	conn := dialAndComplete(t, addr)
	defer conn.Close()

	must := func(sql string) {
		t.Helper()
		if _, e := allRowsQuery(t, conn, sql); e != "" {
			t.Fatalf("%s: %s", sql, e)
		}
	}
	for _, sql := range []string{
		"CREATE ROLE cp_none", "CREATE ROLE cp_ins", "CREATE ROLE cp_col", "CREATE ROLE cp_sel", "CREATE ROLE cp_member", "CREATE ROLE cp_owner",
		"CREATE TABLE cp (a int, b int)",
		"GRANT INSERT ON cp TO cp_ins", "GRANT INSERT (a) ON cp TO cp_col", "GRANT SELECT ON cp TO cp_sel", "GRANT cp_ins TO cp_member",
		"CREATE TABLE cp_own (a int, b int)", "ALTER TABLE cp_own OWNER TO cp_owner",
	} {
		must(sql)
	}
	const denied = "permission denied for table cp"
	for _, tc := range []struct{ role, target, data, want string }{
		{"cp_none", "cp", "1\t1\n", denied},
		{"cp_sel", "cp", "1\t1\n", denied},
		{"cp_ins", "cp", "1\t1\n", ""},
		{"cp_member", "cp", "1\t1\n", ""},
		{"cp_col", "cp", "1\t1\n", denied},
		{"cp_col", "cp (a)", "1\n", ""},
		{"cp_col", "cp (b)", "1\n", denied},
		{"cp_owner", "cp_own", "1\t1\n", ""},
		{"cp_ins", "cp_own", "1\t1\n", denied + "_own"},
	} {
		// Alone, and inside a query with several statements, which takes another path.
		for _, prefix := range []string{"", "SELECT 1; "} {
			must("SET ROLE " + tc.role)
			sql := prefix + "COPY " + tc.target + " FROM STDIN"
			if got := copyInError(t, conn, sql, tc.data); got != tc.want {
				t.Errorf("%s: %s: error %q, want %q", tc.role, sql, got, tc.want)
			}
			must("RESET ROLE")
		}
	}
	if rows, e := allRowsQuery(t, conn, "SELECT count(*) FROM cp"); e != "" || strings.Join(rows, "") != "6" {
		t.Errorf("rows in cp: %v %s, want 6", rows, e)
	}
}

// copyInError runs a COPY FROM STDIN and returns the error message, or "". The
// data is sent only once the server asks for it.
func copyInError(t *testing.T, conn net.Conn, sql, data string) (msg string) {
	t.Helper()
	writeQuery(t, conn, sql)
	r := libpq.NewFrameReader(conn)
	for {
		f, err := r.ReadFrame()
		if err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		switch f.Type {
		case libpq.MsgCopyInResponse:
			writeFrontendFrame(t, conn, libpq.MsgCopyData, []byte(data))
			writeFrontendFrame(t, conn, libpq.MsgCopyDone, nil)
		case libpq.MsgErrorResponse:
			msg = decodeFields(t, f.Payload)[libpq.FieldMessage]
		case libpq.MsgReadyForQuery:
			return msg
		}
	}
}
