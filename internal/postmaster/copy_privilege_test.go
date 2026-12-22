package postmaster

import (
	"net"
	"os"
	"path/filepath"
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

// TestCopyServerFileNeedsRole: COPY with a server file needs the privileges of
// pg_read_server_files or pg_write_server_files (DoCopy). Any role could read
// and write the files of the server.
func TestCopyServerFileNeedsRole(t *testing.T) {
	addr, _, stop := startCopyExecServer(t)
	defer stop()
	conn := dialAndComplete(t, addr)
	defer conn.Close()

	dir := t.TempDir()
	in, out := filepath.Join(dir, "in"), filepath.Join(dir, "out")
	if err := os.WriteFile(in, []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	must := func(sql string) {
		t.Helper()
		if _, e := allRowsQuery(t, conn, sql); e != "" {
			t.Fatalf("%s: %s", sql, e)
		}
	}
	for _, sql := range []string{
		"CREATE TABLE cf (a int)", "GRANT ALL ON cf TO PUBLIC",
		"CREATE ROLE cf_none LOGIN", "CREATE ROLE cf_read", "CREATE ROLE cf_write", "CREATE ROLE cf_member", "CREATE ROLE cf_noinherit NOINHERIT", "CREATE ROLE cf_super SUPERUSER",
		"GRANT pg_read_server_files TO cf_read", "GRANT pg_write_server_files TO cf_write", "GRANT cf_read TO cf_member", "GRANT pg_read_server_files TO cf_noinherit",
	} {
		must(sql)
	}
	from, to, query := "COPY cf FROM '"+in+"'", "COPY cf TO '"+out+"'", "COPY (SELECT 1) TO '"+out+"'"
	const noRead, noWrite = "permission denied to COPY from a file", "permission denied to COPY to a file"
	for _, tc := range []struct{ role, sql, want string }{
		{"cf_none", from, noRead},
		{"cf_none", to, noWrite},
		{"cf_none", query, noWrite},
		{"cf_none", "COPY no_such_table FROM '" + in + "'", noRead},
		{"cf_none", "COPY cf FROM PROGRAM 'true'", "permission denied to COPY to or from an external program"},
		{"cf_read", from, ""},
		{"cf_read", to, noWrite},
		{"cf_write", from, noRead},
		{"cf_write", to, ""},
		{"cf_write", query, ""},
		{"cf_member", from, ""},
		{"cf_noinherit", from, noRead},
		{"cf_super", from, ""},
		{"cf_super", to, ""},
	} {
		// Alone, and inside a query with several statements, which takes another path.
		for _, prefix := range []string{"", "SELECT 1; "} {
			_ = os.Remove(out)
			must("SET ROLE " + tc.role)
			if got := copyInError(t, conn, prefix+tc.sql, ""); got != tc.want {
				t.Errorf("%s: %s%s: error %q, want %q", tc.role, prefix, tc.sql, got, tc.want)
			}
			must("RESET ROLE")
			if _, err := os.Stat(out); tc.want != "" && err == nil {
				t.Errorf("%s: %s%s: the file was written", tc.role, prefix, tc.sql)
			}
		}
	}

	login := dialAndCompleteAs(t, addr, "cf_none")
	defer login.Close()
	if got := copyInError(t, login, from, ""); got != noRead {
		t.Errorf("logged in as cf_none: error %q, want %q", got, noRead)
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
