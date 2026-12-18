package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestPostgresPersonality pins goopg's `postgres` entry point
// (M0095-0004b1): `-V` prints PG_BACKEND_VERSIONSTR, which pg_ctl's
// find_other_exec compares; the postmaster command line maps -D, -c,
// --name=value, -p, -h, -k onto settings, with the command line ahead of
// postgresql.auto.conf and postgresql.conf; the listen address follows port
// and listen_addresses, and `-C` prints a parameter without starting.
func TestPostgresPersonality(t *testing.T) {
	if !invokedAsPostgres("/x/y/postgres") || invokedAsPostgres("/x/goopg") {
		t.Fatal("argv[0] dispatch")
	}
	var out, errOut bytes.Buffer
	if rc := runAsPostgres([]string{"-V"}, &out, &errOut); rc != 0 || out.String() != "postgres (PostgreSQL) 18.3\n" {
		t.Fatalf("postgres -V = %d %q %q", rc, out.String(), errOut.String())
	}

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "postgresql.conf"), []byte("port = 6001\nlisten_addresses = 'localhost'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "postgresql.auto.conf"), []byte("port = 6002\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	o, err := parsePostgresArgs([]string{"-D", dir, "-c", "work_mem=8MB", "--cluster-name=node_a", "-k/tmp/s"})
	if err != nil {
		t.Fatal(err)
	}
	if o.dataDir != dir {
		t.Fatalf("dataDir = %q", o.dataDir)
	}
	want := [][2]string{{"work_mem", "8MB"}, {"cluster_name", "node_a"}, {"unix_socket_directories", "/tmp/s"}}
	if len(o.settings) != len(want) {
		t.Fatalf("settings = %v", o.settings)
	}
	for i := range want {
		if o.settings[i] != want[i] {
			t.Fatalf("settings[%d] = %v, want %v", i, o.settings[i], want[i])
		}
	}
	if addr, err := postgresListenAddr(o); err != nil || addr != "127.0.0.1:6002" {
		t.Fatalf("listen from conf files = %q, %v; want 127.0.0.1:6002 (auto.conf over postgresql.conf)", addr, err)
	}
	o2, _ := parsePostgresArgs([]string{"-D", dir, "-p", "6003", "-h", "*"})
	if addr, _ := postgresListenAddr(o2); addr != "0.0.0.0:6003" {
		t.Fatalf("listen from argv = %q, want 0.0.0.0:6003", addr)
	}
	o3, _ := parsePostgresArgs([]string{"-D", dir, "-c", "listen_addresses="})
	if _, err := postgresListenAddr(o3); err == nil || !strings.Contains(err.Error(), "Unix-domain") {
		t.Fatalf("empty listen_addresses: err = %v, want the Unix-domain refusal", err)
	}
	out.Reset()
	if rc := runAsPostgres([]string{"-D", dir, "-C", "port"}, &out, &errOut); rc != 0 || out.String() != "6002\n" {
		t.Fatalf("postgres -C port = %d %q", rc, out.String())
	}
	if _, err := parsePostgresArgs([]string{"-Q"}); err == nil {
		t.Fatal("unknown option accepted")
	}
}
