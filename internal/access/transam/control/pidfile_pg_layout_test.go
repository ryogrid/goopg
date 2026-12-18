package control

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestPIDFileIsPGLayout pins postmaster.pid to PostgreSQL's layout
// (pidfile.h LOCK_FILE_LINE_*), which pg_ctl -w and Cluster.pm read: pid,
// data directory, start time in epoch seconds, port, socket directory,
// listen address, shared-memory key, and the status padded to 8 characters
// ("ready   "), followed by goopg's host:port and control socket. A
// five-line file an older goopg wrote still parses (M0095-0004b1).
func TestPIDFileIsPGLayout(t *testing.T) {
	dir := t.TempDir()
	p := PIDFile{PID: 4242, DataDir: dir, StartedAt: time.Unix(1700000000, 0),
		ListenAddr: "127.0.0.1:5537", SocketPath: "/tmp/x.sock", Status: "ready"}
	if err := WritePIDFile(dir, p); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(filepath.Join(dir, PIDFileName))
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	want := []string{"4242", dir, "1700000000", "5537", "", "127.0.0.1", "        0         0", "ready   ", "127.0.0.1:5537", "/tmp/x.sock"}
	if len(lines) != len(want) {
		t.Fatalf("pidfile has %d lines, want %d:\n%s", len(lines), len(want), data)
	}
	for i := range want {
		if lines[i] != want[i] {
			t.Errorf("line %d = %q, want %q", i+1, lines[i], want[i])
		}
	}
	got, err := ParsePIDFile(dir)
	if err != nil || got.ListenAddr != p.ListenAddr || got.SocketPath != p.SocketPath || got.Status != "ready" || !got.StartedAt.Equal(p.StartedAt) {
		t.Fatalf("parse = %+v, %v", got, err)
	}
	// A pidfile written before the change: five lines, start in ms.
	legacy := "77\n" + dir + "\n1700000000123\n127.0.0.1:5432\n/tmp/old.sock\n"
	if err := os.WriteFile(filepath.Join(dir, PIDFileName), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err = ParsePIDFile(dir)
	if err != nil || got.PID != 77 || got.ListenAddr != "127.0.0.1:5432" || got.SocketPath != "/tmp/old.sock" || !got.StartedAt.Equal(time.UnixMilli(1700000000123)) {
		t.Fatalf("legacy parse = %+v, %v", got, err)
	}
	// Empty status is written as "starting" (the lock file before the
	// listener is up).
	p.Status = ""
	if !strings.Contains(string(p.Marshal()), "\nstarting\n") {
		t.Fatalf("empty status not written as starting:\n%s", p.Marshal())
	}
}
