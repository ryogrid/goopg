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
