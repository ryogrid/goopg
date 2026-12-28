package testport

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPgCtlDrivesGoopgAsPostgres pins M0095-0004b1: PostgreSQL 18.3's own
// pg_ctl starts, reports, restarts and stops goopg when goopg is the
// `postgres` beside it. pg_ctl resolves its own symlinks to find that
// postgres (find_my_exec), so the tool directory holds real copies of
// pg_ctl, psql and pg_controldata and a `postgres` link to goopg — the
// arrangement pg_createsubscriber and the pg_ctl TAP tests need. pg_ctl -w
// reads postmaster.pid's PG layout (status "ready" on line 8), restart
// replays postmaster.opts, and an immediate stop leaves the cluster "in
// production" as PG's does. Last, it starts sockets-only with
// pg_createsubscriber's options and connects through the Unix socket
// (M0095-0004b2).
func TestPgCtlDrivesGoopgAsPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("builds goopg and runs a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	bin := filepath.Join(t.TempDir(), "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	goopgBin := filepath.Join(bin, "goopg")
	build := exec.Command("go", "build", "-o", goopgBin, "./cmd/goopg")
	build.Dir = repo
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	if err := os.Symlink(goopgBin, filepath.Join(bin, "postgres")); err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"pg_ctl", "psql", "pg_controldata"} {
		data, err := os.ReadFile(filepath.Join(tapnode.BinDir(repo), tool))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bin, tool), data, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	env := append(os.Environ(), "LD_LIBRARY_PATH="+filepath.Join(repo, "postgres", "local_install", "lib"))
	run := func(name string, args ...string) (string, int) {
		t.Helper()
		cmd := exec.Command(filepath.Join(bin, name), args...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		code := 0
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else if err != nil {
			t.Fatalf("%s %v: %v", name, args, err)
		}
		return string(out), code
	}

	if out, _ := run("postgres", "-V"); out != "postgres (PostgreSQL) 18.3\n" {
		t.Fatalf("postgres -V = %q", out)
	}
	data := filepath.Join(t.TempDir(), "data")
	if out, code := run("goopg", "init", "--locale=C", "-D", data); code != 0 {
		t.Fatalf("goopg init: %d\n%s", code, out)
	}
	_, port, _ := net.SplitHostPort(reserveLoopbackPort(t))
	f, err := os.OpenFile(filepath.Join(data, "postgresql.conf"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("port = " + port + "\n")
	_ = f.Close()
	logf := filepath.Join(t.TempDir(), "server.log")
	t.Cleanup(func() { run("pg_ctl", "-D", data, "-m", "immediate", "-w", "stop") })
	psql := func() string {
		t.Helper()
		out, code := run("psql", "-h", "127.0.0.1", "-p", port, "-U", "postgres", "-d", "postgres", "-XAtc", "SELECT 41 + 1")
		if code != 0 {
			t.Fatalf("psql: %d %s", code, out)
		}
		return strings.TrimSpace(out)
	}
	state := func() string {
		t.Helper()
		out, _ := run("pg_controldata", "-D", data)
		for _, l := range strings.Split(out, "\n") {
			if strings.HasPrefix(l, "Database cluster state:") {
				return strings.TrimSpace(strings.TrimPrefix(l, "Database cluster state:"))
			}
		}
		return "?"
	}

	if out, code := run("pg_ctl", "-D", data, "-l", logf, "-w", "-t", "120", "start"); code != 0 || !strings.Contains(out, "server started") {
		t.Fatalf("pg_ctl start: %d\n%s", code, out)
	}
	if got := psql(); got != "42" {
		t.Fatalf("query after pg_ctl start = %q", got)
	}
	addresses := "SELECT inet_client_addr(), inet_server_addr(), inet_server_port(), inet_client_port() > 0"
	if out, code := run("psql", "-h", "127.0.0.1", "-p", port, "-U", "postgres", "-d", "postgres", "-XAtc", addresses); code != 0 || strings.TrimSpace(out) != "127.0.0.1|127.0.0.1|"+port+"|t" {
		t.Fatalf("addresses of a connection: %d %q", code, out)
	}
	if out, code := run("pg_ctl", "-D", data, "status"); code != 0 || !strings.Contains(out, "server is running") || !strings.Contains(out, filepath.Join(bin, "postgres")) {
		t.Fatalf("pg_ctl status: %d\n%s", code, out)
	}
	if out, code := run("pg_ctl", "-D", data, "-l", logf, "-w", "-t", "120", "restart"); code != 0 || !strings.Contains(out, "server started") {
		t.Fatalf("pg_ctl restart: %d\n%s", code, out)
	}
	if got := psql(); got != "42" {
		t.Fatalf("query after pg_ctl restart = %q", got)
	}
	if out, code := run("pg_ctl", "-D", data, "-w", "-t", "60", "stop"); code != 0 || !strings.Contains(out, "server stopped") {
		t.Fatalf("pg_ctl stop: %d\n%s", code, out)
	}
	if _, err := os.Stat(filepath.Join(data, "postmaster.pid")); !os.IsNotExist(err) {
		t.Fatalf("postmaster.pid left after stop: %v", err)
	}
	if s := state(); s != "shut down" {
		t.Fatalf("cluster state after fast stop = %q, want shut down", s)
	}
	if out, code := run("pg_ctl", "-D", data, "status"); code != 3 {
		t.Fatalf("pg_ctl status on a stopped server = %d (want 3)\n%s", code, out)
	}
	if out, code := run("pg_ctl", "-D", data, "-l", logf, "-w", "-t", "120", "start"); code != 0 {
		t.Fatalf("second pg_ctl start: %d\n%s", code, out)
	}
	if out, code := run("pg_ctl", "-D", data, "-m", "immediate", "-w", "-t", "60", "stop"); code != 0 {
		t.Fatalf("pg_ctl stop -m immediate: %d\n%s", code, out)
	}
	if s := state(); s != "in production" {
		t.Fatalf("cluster state after immediate stop = %q, want in production", s)
	}

	// Sockets only, as pg_createsubscriber's start_standby_server starts its
	// target (M0095-0004b2): no TCP listener, one Unix-domain socket in the
	// given directory, postmaster.pid naming that directory on line 5.
	sockDir, err := os.MkdirTemp("", "gpgctl")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(sockDir)
	opts := "-c listen_addresses='' -c unix_socket_permissions=0700 -c unix_socket_directories='" + sockDir + "'"
	if out, code := run("pg_ctl", "-D", data, "-l", logf, "-w", "-t", "120", "-o", "-p "+port, "-o", opts, "start"); code != 0 {
		t.Fatalf("pg_ctl start (sockets only): %d\n%s", code, out)
	}
	if out, code := run("psql", "-h", sockDir, "-p", port, "-U", "postgres", "-d", "postgres", "-XAtc", "SELECT 41 + 1"); code != 0 || strings.TrimSpace(out) != "42" {
		t.Fatalf("psql over the Unix socket: %d %q", code, out)
	}
	addresses = "SELECT inet_client_addr() IS NULL, inet_client_port() IS NULL, inet_server_addr() IS NULL, inet_server_port() IS NULL"
	if out, code := run("psql", "-h", sockDir, "-p", port, "-U", "postgres", "-d", "postgres", "-XAtc", addresses); code != 0 || strings.TrimSpace(out) != "t|t|t|t" {
		t.Fatalf("addresses of a Unix socket: %d %q", code, out)
	}
	if _, code := run("psql", "-h", "127.0.0.1", "-p", port, "-U", "postgres", "-d", "postgres", "-XAtc", "SELECT 1"); code == 0 {
		t.Fatal("TCP connection accepted with listen_addresses = ''")
	}
	pid, _ := os.ReadFile(filepath.Join(data, "postmaster.pid"))
	if lines := strings.Split(string(pid), "\n"); len(lines) < 6 || lines[4] != sockDir || lines[5] != "" {
		t.Fatalf("postmaster.pid socket/listen lines = %q", lines)
	}
	if fi, err := os.Stat(filepath.Join(sockDir, ".s.PGSQL."+port)); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("socket file: %v %v", fi, err)
	}
	if out, code := run("pg_ctl", "-D", data, "-w", "-t", "60", "stop"); code != 0 {
		t.Fatalf("pg_ctl stop (sockets only): %d\n%s", code, out)
	}
	if entries, _ := os.ReadDir(sockDir); len(entries) != 0 {
		t.Fatalf("socket directory not cleaned at stop: %v", entries)
	}
}
