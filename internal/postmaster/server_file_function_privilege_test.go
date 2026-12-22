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

// TestRevokedBuiltinFunctions: the other functions that system_functions.sql
// revokes from PUBLIC. Any role could switch WAL, promote a standby or reset
// the statistics.
func TestRevokedBuiltinFunctions(t *testing.T) {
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
		"CREATE ROLE rf_none", "CREATE ROLE rf_granted", "CREATE ROLE rf_monitor", "GRANT pg_monitor TO rf_monitor",
		"GRANT EXECUTE ON FUNCTION pg_stat_reset(), pg_stat_reset_shared(text) TO rf_granted",
		"CREATE FUNCTION rf_definer() RETURNS void LANGUAGE sql SECURITY DEFINER AS 'SELECT pg_stat_reset()'",
	} {
		if e := run(sql); e != "" {
			t.Fatalf("%s: %s", sql, e)
		}
	}
	for _, c := range []struct{ role, sql, denied string }{
		{"rf_none", "SELECT pg_switch_wal()", "pg_switch_wal"},
		{"rf_none", "SELECT 1 WHERE pg_switch_wal() IS NOT NULL", "pg_switch_wal"},
		{"rf_none", "SELECT count(pg_switch_wal()) FROM generate_series(1, 2)", "pg_switch_wal"},
		{"rf_none", "SELECT CASE WHEN true THEN pg_switch_wal() END", "pg_switch_wal"},
		{"rf_none", "SELECT pg_catalog.pg_switch_wal()", "pg_switch_wal"},
		{"rf_none", "SELECT pg_backup_start('x')", "pg_backup_start"},
		{"rf_none", "SELECT * FROM pg_backup_stop()", "pg_backup_stop"},
		{"rf_none", "SELECT pg_create_restore_point('x')", "pg_create_restore_point"},
		{"rf_none", "SELECT pg_log_standby_snapshot()", "pg_log_standby_snapshot"},
		{"rf_none", "SELECT pg_promote()", "pg_promote"},
		{"rf_none", "SELECT pg_wal_replay_pause()", "pg_wal_replay_pause"},
		{"rf_none", "SELECT pg_wal_replay_resume()", "pg_wal_replay_resume"},
		{"rf_none", "SELECT pg_reload_conf()", "pg_reload_conf"},
		{"rf_none", "SELECT pg_stat_reset()", "pg_stat_reset"},
		{"rf_none", "SELECT pg_stat_reset_shared('bgwriter')", "pg_stat_reset_shared"},
		{"rf_none", "SELECT pg_current_logfile()", "pg_current_logfile"},
		{"rf_none", "SELECT lo_import('/nosuch')", "lo_import"},
		{"rf_none", "DO $$ BEGIN PERFORM pg_stat_reset(); END $$", "pg_stat_reset"},
		{"rf_none", "DO $$ DECLARE l pg_lsn; BEGIN l := pg_switch_wal(); END $$", "pg_switch_wal"},
		{"rf_none", "SELECT rf_definer()", ""},
		{"rf_none", "SELECT pg_is_in_recovery(), pg_stat_clear_snapshot()", ""},
		{"rf_monitor", "SELECT pg_current_logfile()", ""},
		{"rf_monitor", "SELECT pg_stat_reset()", "pg_stat_reset"},
		{"rf_granted", "SELECT pg_stat_reset(), pg_stat_reset_shared()", ""},
		{"rf_granted", "SELECT pg_switch_wal()", "pg_switch_wal"},
		{"postgres", "SELECT pg_stat_reset(), pg_current_logfile()", ""},
	} {
		if e := run("SET ROLE " + c.role); e != "" {
			t.Fatal(e)
		}
		e := run(c.sql)
		if c.denied == "" && e != "" || c.denied != "" && !strings.Contains(e, "permission denied for function "+c.denied) {
			t.Errorf("%s: %s: %q, want denied %q", c.role, c.sql, e, c.denied)
		}
		if e := run("RESET ROLE"); e != "" {
			t.Fatal(e)
		}
	}
}

// TestRevokedSystemViews: system_views.sql revokes these views from PUBLIC. Any
// role could read pg_hba.conf and the settings files through them. A reader
// needs SELECT on the view and EXECUTE on its function.
func TestRevokedSystemViews(t *testing.T) {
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
		"CREATE ROLE rv_none", "CREATE ROLE rv_view", "CREATE ROLE rv_both", "CREATE ROLE rv_stats", "CREATE ROLE rv_data",
		"GRANT pg_read_all_stats TO rv_stats", "GRANT pg_read_all_data TO rv_data",
		"GRANT SELECT ON pg_hba_file_rules, pg_config TO rv_view, rv_both",
		"GRANT EXECUTE ON FUNCTION pg_hba_file_rules(), pg_config() TO rv_both",
	} {
		if e := run(sql); e != "" {
			t.Fatalf("%s: %s", sql, e)
		}
	}
	const view, function = "permission denied for view ", "permission denied for function "
	for _, c := range []struct{ role, view, denied string }{
		{"rv_none", "pg_hba_file_rules", view + "pg_hba_file_rules"},
		{"rv_none", "pg_ident_file_mappings", view + "pg_ident_file_mappings"},
		{"rv_none", "pg_file_settings", view + "pg_file_settings"},
		{"rv_none", "pg_config", view + "pg_config"},
		{"rv_none", "pg_backend_memory_contexts", view + "pg_backend_memory_contexts"},
		{"rv_none", "pg_settings", ""},
		{"rv_view", "pg_hba_file_rules", function + "pg_hba_file_rules"},
		{"rv_both", "pg_hba_file_rules", ""},
		{"rv_both", "pg_config", ""},
		{"rv_both", "pg_file_settings", view + "pg_file_settings"},
		{"rv_stats", "pg_backend_memory_contexts", ""},
		{"rv_stats", "pg_config", view + "pg_config"},
		{"rv_data", "pg_file_settings", function + "pg_show_all_file_settings"},
		{"postgres", "pg_hba_file_rules", ""},
	} {
		if e := run("SET ROLE " + c.role); e != "" {
			t.Fatal(e)
		}
		if e := run("SELECT * FROM " + c.view); c.denied == "" && e != "" || !strings.Contains(e, c.denied) {
			t.Errorf("%s: %s: %q, want %q", c.role, c.view, e, c.denied)
		}
		if e := run("RESET ROLE"); e != "" {
			t.Fatal(e)
		}
	}
}
