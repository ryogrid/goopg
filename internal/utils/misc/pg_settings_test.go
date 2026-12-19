package misc

import (
	"strings"
	"testing"
)

const testNull = "<NULL>"

// pgSettingsBootDivergences are the variables whose goopg boot value is
// known to differ from PostgreSQL 18.3's (each a GUC-default decision made
// elsewhere, not a pg_settings rendering defect).
var pgSettingsBootDivergences = map[string]string{
	"client_encoding":                 "goopg boots UTF8 (PG SQL_ASCII before initdb's conf)",
	"server_encoding":                 "goopg boots UTF8",
	"timezone":                        "goopg boots UTC (PG GMT before initdb's conf)",
	"debug_assertions":                "the oracle is a cassert build; goopg has no assertions",
	"jit":                             "goopg has no JIT",
	"work_mem":                        "owner-gated 512MB default",
	"max_parallel_workers_per_gather": "owner-gated default",
	"io_max_concurrency":              "goopg resolves -1 at boot",
}

func pgSettingsByName(rows [][]string) map[string][]string {
	out := map[string][]string{}
	for _, r := range rows {
		out[strings.ToLower(r[0])] = r
	}
	return out
}

// TestPGSettingsBootValuesMatchPostgres renders every registered variable at
// its boot value and checks pg_settings.setting / boot_val / reset_val
// against PostgreSQL 18.3's boot_val, in PostgreSQL's unit (shared_buffers
// in 8 kB blocks although goopg stores kB, wal_segment_size in bytes,
// log_file_mode's boot_val in decimal).
func TestPGSettingsBootValuesMatchPostgres(t *testing.T) {
	rows := DefaultPGSettingsRows(testNull)
	for _, r := range rows {
		if len(r) != PGSettingsColumnCount {
			t.Fatalf("%s: %d columns", r[0], len(r))
		}
		m, ok := pgSettingsMeta[strings.ToLower(r[0])]
		if !ok {
			if !strings.HasPrefix(r[0], "goopg.") {
				t.Errorf("%s: row without PostgreSQL metadata", r[0])
			}
			continue
		}
		if _, known := pgSettingsBootDivergences[strings.ToLower(r[0])]; known {
			continue
		}
		want := m.BootVal
		if m.Has&pgMetaBoot == 0 {
			want = testNull
		}
		if r[12] != want {
			t.Errorf("%s: boot_val %q, PostgreSQL %q", r[0], r[12], want)
		}
		if strings.HasSuffix(r[0], "_mode") || r[0] == "unix_socket_permissions" {
			continue // setting is the octal show-hook text
		}
		if want != testNull && (r[1] != want || r[13] != want) {
			t.Errorf("%s: setting %q reset_val %q, PostgreSQL boot %q", r[0], r[1], r[13], want)
		}
	}
	by := pgSettingsByName(rows)
	for name, want := range map[string]string{"shared_buffers": "16384", "wal_segment_size": "16777216", "log_file_mode": "384"} {
		if r, ok := by[name]; !ok || r[12] != want {
			t.Errorf("%s boot_val = %v, want %s", name, r, want)
		}
	}
	if r := by["log_file_mode"]; r[1] != "0600" {
		t.Errorf("log_file_mode setting %q, want 0600", r[1])
	}
}

// TestPGSettingsHidesNoShowAll: PostgreSQL variables marked GUC_NO_SHOW_ALL
// (is_superuser, session_authorization, ...) have no pg_settings row.
func TestPGSettingsHidesNoShowAll(t *testing.T) {
	by := pgSettingsByName(DefaultPGSettingsRows(testNull))
	for _, name := range []string{"is_superuser", "session_authorization"} {
		if _, ok := by[name]; ok {
			t.Errorf("%s listed in pg_settings", name)
		}
	}
	if len(by) < 250 {
		t.Errorf("only %d pg_settings rows", len(by))
	}
}

// TestPGSettingsSessionValues: setting, source and reset_val follow the
// session — SET is "session", a startup-packet value is "client" and is the
// RESET target, a configuration-file value is "configuration file" — and
// rows come back in guc_name_compare order with NULLs where PostgreSQL has
// them. These are the reads pg_createsubscriber's check_subscriber makes.
func TestPGSettingsSessionValues(t *testing.T) {
	reg := BuildDefaultRegistry()
	if err := reg.Set("max_worker_processes", "16", SourceConfigFile); err != nil {
		t.Fatal(err)
	}
	if err := reg.Set("shared_buffers", "256MB", SourceConfigFile); err != nil {
		t.Fatal(err)
	}
	sess := NewSessionRegistry(reg)
	if err := sess.Set("work_mem", "8MB", false); err != nil {
		t.Fatal(err)
	}
	if err := sess.SetStartup("application_name", "pgcs"); err != nil {
		t.Fatal(err)
	}
	rows := sess.PGSettingsRows(testNull)
	for i := 1; i < len(rows); i++ {
		if strings.ToLower(rows[i-1][0]) > strings.ToLower(rows[i][0]) {
			t.Fatalf("rows out of order: %s before %s", rows[i-1][0], rows[i][0])
		}
	}
	by := pgSettingsByName(rows)
	check := func(name string, col int, want string) {
		t.Helper()
		if got := by[strings.ToLower(name)][col]; got != want {
			t.Errorf("%s column %d = %q, want %q", name, col, got, want)
		}
	}
	check("work_mem", 1, "8192")
	check("work_mem", 2, "kB")
	check("work_mem", 8, "session")
	check("max_worker_processes", 1, "16")
	check("max_worker_processes", 8, "configuration file")
	check("max_worker_processes", 9, "0")
	check("max_worker_processes", 10, "262143")
	check("shared_buffers", 1, "32768")
	check("shared_buffers", 2, "8kB")
	check("application_name", 1, "pgcs")
	check("application_name", 8, "client")
	check("application_name", 13, "pgcs")
	check("max_logical_replication_workers", 1, "4")
	check("max_active_replication_origins", 1, "10")
	check("primary_slot_name", 1, "")
	check("primary_slot_name", 2, testNull)
	check("wal_level", 11, "{minimal,replica,logical}")
	check("random_page_cost", 10, "1.79769e+308")
	check("DateStyle", 3, "Client Connection Defaults / Locale and Formatting")
	check("DateStyle", 14, testNull)
	check("DateStyle", 16, "f")
}

// TestPGSettingsOwnerHeldBoot: enable_partitionwise_join boots on in goopg
// (owner-held) but pg_settings keeps showing PostgreSQL's off until a SET.
func TestPGSettingsOwnerHeldBoot(t *testing.T) {
	sess := NewSessionRegistry(BuildDefaultRegistry())
	by := pgSettingsByName(sess.PGSettingsRows(testNull))
	if r := by["enable_partitionwise_join"]; r[1] != "off" || r[12] != "off" || r[13] != "off" {
		t.Fatalf("boot row %v", r)
	}
	if err := sess.Set("enable_partitionwise_join", "on", false); err != nil {
		t.Fatal(err)
	}
	by = pgSettingsByName(sess.PGSettingsRows(testNull))
	if r := by["enable_partitionwise_join"]; r[1] != "on" || r[8] != "session" {
		t.Fatalf("after SET %v", r)
	}
}
