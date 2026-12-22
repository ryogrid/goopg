package postmaster

import (
	"strings"
	"testing"
)

// TestServerFileFunctionsNeedExecute: system_functions.sql revokes EXECUTE on
// pg_ls_dir and pg_stat_file from PUBLIC, and GRANT gives it for one overload.
func TestServerFileFunctionsNeedExecute(t *testing.T) {
	addr, _, stop := startCopyExecServer(t)
	defer stop()
	conn := dialAndComplete(t, addr)
	defer conn.Close()

	run := func(sql string) string {
		t.Helper()
		_, e := allRowsQuery(t, conn, sql)
		return e
	}
	for _, sql := range []string{
		"CREATE ROLE sf_none", "CREATE ROLE sf_ls", "CREATE ROLE sf_member", "GRANT sf_ls TO sf_member", "CREATE ROLE sf_super SUPERUSER",
		"GRANT EXECUTE ON FUNCTION pg_ls_dir(text) TO sf_ls", "GRANT EXECUTE ON FUNCTION pg_stat_file(text, boolean) TO sf_ls",
	} {
		if e := run(sql); e != "" {
			t.Fatalf("%s: %s", sql, e)
		}
	}
	ls := func(role string, one, three, stat1, stat2 bool) {
		t.Helper()
		if e := run("SET ROLE " + role); e != "" {
			t.Fatal(e)
		}
		for _, c := range []struct {
			fn, call string
			allowed  bool
		}{
			{"pg_ls_dir", "pg_ls_dir('nosuch')", one},
			{"pg_ls_dir", "pg_ls_dir('nosuch', true, false)", three},
			{"pg_ls_dir", "pg_ls_dir(NULL)", one},
			{"pg_stat_file", "pg_stat_file('nosuch')", stat1},
			{"pg_stat_file", "pg_stat_file('nosuch', true)", stat2},
		} {
			for _, sql := range []string{"SELECT * FROM " + c.call, "SELECT " + c.call} {
				denied := strings.Contains(run(sql), "permission denied for function "+c.fn)
				if denied == c.allowed {
					t.Errorf("%s: %s: denied is %v", role, sql, denied)
				}
			}
		}
		if e := run("RESET ROLE"); e != "" {
			t.Fatal(e)
		}
	}
	ls("sf_none", false, false, false, false)
	ls("sf_ls", true, false, false, true)
	ls("sf_member", true, false, false, true)
	ls("sf_super", true, true, true, true)
}
