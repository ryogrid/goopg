package syslogger

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestStrftimeLogFilename(t *testing.T) {
	ts := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	for pattern, want := range map[string]string{
		"postgresql-%Y-%m-%d_%H%M%S.log": "postgresql-2026-03-04_050607.log",
		"pg-%a-%j-%%-%q.log":             "pg-Wed-063-%-%q.log",
		"x%":                             "x%",
	} {
		if got := Strftime(pattern, ts); got != want {
			t.Errorf("Strftime(%q) = %q, want %q", pattern, got, want)
		}
	}
	if got := FileName("log", "postgresql-%Y.log", ts, ".csv"); got != "log/postgresql-2026.csv" {
		t.Errorf("FileName csv = %q", got)
	}
}

// TestMetainfo checks update_metainfo_datafile's output and log_file_mode on
// a new log file. Start itself is not called: it redirects the process's
// stderr.
func TestMetainfo(t *testing.T) {
	dir := t.TempDir()
	c := &Collector{dataDir: dir, opts: Options{Destinations: []string{"stderr"}, FileMode: 0o640}}
	if err := os.Mkdir(filepath.Join(dir, "log"), 0o700); err != nil {
		t.Fatal(err)
	}
	f, err := c.open("log/a.log")
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if st, _ := os.Stat(filepath.Join(dir, "log/a.log")); st.Mode().Perm() != 0o640 {
		t.Errorf("log file mode %o, want 0640", st.Mode().Perm())
	}
	c.stderrName = "log/a.log"
	if err := c.updateMetainfo(); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, MetainfoFile))
	if string(b) != "stderr log/a.log\n" {
		t.Errorf("current_logfiles = %q", b)
	}
	// No file-based destination: current_logfiles is removed.
	c.opts.Destinations = []string{"syslog"}
	if err := c.updateMetainfo(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, MetainfoFile)); !os.IsNotExist(err) {
		t.Errorf("current_logfiles should be gone: %v", err)
	}
}

// TestFormatRecords checks write_csvlog's 26 fields (with "" quoting and
// empty NULLs) and write_jsonlog's key order (absent keys left out).
func TestFormatRecords(t *testing.T) {
	r := Record{Time: "2026-01-02 03:04:05.006 UTC", User: "u", Database: "d", PID: 7,
		SessionStart: "2026-01-02 03:04:00 UTC", SessionID: "1.7", Severity: "ERROR",
		SQLState: "42601", Message: `syntax error at or near "fee"`, Statement: "fee fi",
		AppName: "psql", BackendType: "client backend"}
	csv := FormatCSV(r, 3)
	want := `2026-01-02 03:04:05.006 UTC,"u","d",7,,1.7,3,,2026-01-02 03:04:00 UTC,,0,ERROR,42601,"syntax error at or near ""fee""",,,,,,"fee fi",,,"psql","client backend",,0` + "\n"
	if csv != want {
		t.Errorf("csv\n got %q\nwant %q", csv, want)
	}
	js := FormatJSON(r, 3)
	wantJS := `{"timestamp":"2026-01-02 03:04:05.006 UTC","user":"u","dbname":"d","pid":7,"session_id":"1.7","line_num":3,"session_start":"2026-01-02 03:04:00 UTC","txid":0,"error_severity":"ERROR","state_code":"42601","message":"syntax error at or near \"fee\"","statement":"fee fi","application_name":"psql","backend_type":"client backend","query_id":0}` + "\n"
	if js != wantJS {
		t.Errorf("json\n got %s\nwant %s", js, wantJS)
	}
}

func TestCheckLogrotateSignal(t *testing.T) {
	dir := t.TempDir()
	if CheckLogrotateSignal(dir) {
		t.Fatal("no logrotate file: want false")
	}
	if err := os.WriteFile(filepath.Join(dir, LogrotateSignalFile), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if !CheckLogrotateSignal(dir) {
		t.Fatal("logrotate file present: want true")
	}
	if _, err := os.Stat(filepath.Join(dir, LogrotateSignalFile)); !os.IsNotExist(err) {
		t.Fatalf("the logrotate file must be removed: %v", err)
	}
}
