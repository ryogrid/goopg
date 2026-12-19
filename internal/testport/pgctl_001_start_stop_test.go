//go:build !windows

package testport

import (
	"bytes"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// pgCtl001Assertions is the number of assertions
// postgres/src/bin/pg_ctl/t/001_start_stop.pl makes on a non-Windows host:
// 9 from program_help_ok (4), program_version_ok (3) and
// program_options_handling_ok (2); command_exit_is on a nonexistent pgdata;
// pg_ctl initdb; pg_regress --config-auth; command_like for pg_ctl start (3:
// exit code, no stderr, matches); the second start, stop and second stop;
// restart with the server not running; the -f / check_mode_recursive pair
// for 0700/0600; the group-access start and its -f / 0750/0640 pair; and
// restart with the server running: 25.
const pgCtl001Assertions = 25

// TestPort_PgCtl001StartStopWire is the M0095-0004f re-port of
// postgres/src/bin/pg_ctl/t/001_start_stop.pl: the real pg_ctl (a copy, as
// pg_ctl resolves its own symlink before finding siblings) with `postgres`
// and `initdb` in its directory being goopg, so pg_ctl initdb, start, stop
// and restart drive goopg as they drive PostgreSQL. Every assertion is made
// in order and counted ("tap pg_ctl 001: a/n").
//
// TestPort_PgCtl001StartStop stays the must-pass function until this one
// passes and replaces it. Set GOOPG_TAP_PGCTL001=1 to run it.
func TestPort_PgCtl001StartStopWire(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping client-tool TAP port in short mode")
	}
	if os.Getenv("GOOPG_TAP_PGCTL001") == "" {
		t.Skip("M0095-0004f re-port in progress; set GOOPG_TAP_PGCTL001=1 to run")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)

	bin := filepath.Join(t.TempDir(), "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	build := exec.Command("go", "build", "-o", filepath.Join(bin, "goopg"), "./cmd/goopg")
	build.Dir = repo
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	for _, name := range []string{"postgres", "initdb"} {
		if err := os.Symlink(filepath.Join(bin, "goopg"), filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	for src, dst := range map[string]string{
		filepath.Join(tapnode.BinDir(repo), "pg_ctl"):                                                     "pg_ctl",
		filepath.Join(repo, "postgres", "local_install", "lib", "pgxs", "src", "test", "regress", "pg_regress"): "pg_regress",
	} {
		data, err := os.ReadFile(src)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bin, dst), data, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	env := append(os.Environ(), "LD_LIBRARY_PATH="+filepath.Join(repo, "postgres", "local_install", "lib"),
		"LC_MESSAGES=C", "PGPORT=", "PGHOST=")

	passed, seen := 0, 0
	defer func() {
		t.Logf("tap pg_ctl 001 %s: %d/%d assertions passed (%d reached)", t.Name(), passed, pgCtl001Assertions, seen)
		if !t.Failed() && seen != pgCtl001Assertions {
			t.Errorf("reached %d assertions, the .pl makes %d", seen, pgCtl001Assertions)
		}
	}()
	ok := func(cond bool, name string, detail ...string) {
		t.Helper()
		seen++
		if cond {
			passed++
			return
		}
		t.Errorf("not ok %d: %s %s", seen, name, strings.Join(detail, " "))
	}
	run := func(tool string, args ...string) (stdout, stderr string, code int) {
		t.Helper()
		var o, e bytes.Buffer
		cmd := exec.Command(filepath.Join(bin, tool), args...)
		cmd.Env = env
		cmd.Stdout, cmd.Stderr = &o, &e
		// pg_ctl start leaves the server holding inherited pipes; do not
		// wait on them once pg_ctl itself has exited.
		cmd.WaitDelay = 10e9
		err := cmd.Run()
		if ee, isExit := err.(*exec.ExitError); isExit {
			code = ee.ExitCode()
		} else if err != nil && err != exec.ErrWaitDelay {
			t.Fatalf("%s %v: %v", tool, args, err)
		}
		return o.String(), e.String(), code
	}
	commandOK := func(name, tool string, args ...string) {
		t.Helper()
		o, e, c := run(tool, args...)
		ok(c == 0, name, fmt.Sprintf("exit %d stdout %q stderr %q", c, o, e))
	}
	commandFails := func(name, tool string, args ...string) {
		t.Helper()
		_, _, c := run(tool, args...)
		ok(c != 0, name)
	}

	// program_help_ok / program_version_ok / program_options_handling_ok.
	out, errOut, code := run("pg_ctl", "--help")
	ok(code == 0, "pg_ctl --help exit code 0", errOut)
	ok(out != "", "pg_ctl --help goes to stdout")
	ok(errOut == "", "pg_ctl --help nothing to stderr", errOut)
	var long []string
	for _, l := range strings.Split(out, "\n") {
		if len(l) > 95 {
			long = append(long, l)
		}
	}
	ok(len(long) == 0, "pg_ctl --help maximum line length", strings.Join(long, "\n"))
	out, errOut, code = run("pg_ctl", "--version")
	ok(code == 0, "pg_ctl --version exit code 0", errOut)
	ok(out != "", "pg_ctl --version goes to stdout")
	ok(errOut == "", "pg_ctl --version nothing to stderr", errOut)
	_, errOut, code = run("pg_ctl", "--not-a-valid-option")
	ok(code != 0, "pg_ctl with invalid option nonzero exit code")
	ok(errOut != "", "pg_ctl with invalid option prints error message")

	tempdir := t.TempDir()
	tempdirShort, err := os.MkdirTemp("", "pgctl")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(tempdirShort) })
	data := filepath.Join(tempdir, "data")
	t.Cleanup(func() { _, _, _ = run("pg_ctl", "stop", "--pgdata", data, "--mode", "immediate") })

	_, _, code = run("pg_ctl", "start", "--pgdata", filepath.Join(tempdir, "nonexistent"))
	ok(code == 1, "pg_ctl start with nonexistent directory", fmt.Sprintf("exit %d", code))

	commandOK("pg_ctl initdb", "pg_ctl", "initdb", "--pgdata", data, "--options", "--no-sync")
	commandOK("configure authentication", "pg_regress", "--config-auth", data)

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	conf, err := os.OpenFile(filepath.Join(data, "postgresql.conf"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("postgresql.conf: %v", err)
	}
	fmt.Fprintf(conf, "fsync = off\nport = %d\nlisten_addresses = ''\nunix_socket_directories = '%s'\n", port, tempdirShort)
	conf.Close()

	out, errOut, code = run("pg_ctl", "start", "--pgdata", data, "--log", filepath.Join(tempdir, "001_start_stop_server.log"))
	ok(code == 0, "pg_ctl start: exit code 0", fmt.Sprintf("exit %d stderr %q", code, errOut))
	ok(errOut == "", "pg_ctl start: no stderr", errOut)
	ok(regexp.MustCompile(`(?s)done.*server started`).MatchString(out), "pg_ctl start: matches", out)

	commandFails("second pg_ctl start fails", "pg_ctl", "start", "--pgdata", data)
	commandOK("pg_ctl stop", "pg_ctl", "stop", "--pgdata", data)
	commandFails("second pg_ctl stop fails", "pg_ctl", "stop", "--pgdata", data)

	logFile := filepath.Join(data, "perm-test-600.log")
	commandOK("pg_ctl restart with server not running", "pg_ctl", "restart", "--pgdata", data, "--log", logFile)
	_, statErr := os.Stat(logFile)
	ok(statErr == nil, "-f "+logFile)
	ok(checkModeRecursive(t, data, 0o700, 0o600), "check_mode_recursive 0700 0600")

	logFile = filepath.Join(data, "perm-test-640.log")
	if _, e, c := run("pg_ctl", "stop", "--pgdata", data); c != 0 {
		t.Fatalf("system_or_bail pg_ctl stop: exit %d %q", c, e)
	}
	chmodRecursive(t, data, 0o750, 0o640)
	commandOK("start server to check group permissions", "pg_ctl", "start", "--pgdata", data, "--log", logFile)
	_, statErr = os.Stat(logFile)
	ok(statErr == nil, "-f "+logFile)
	ok(checkModeRecursive(t, data, 0o750, 0o640), "check_mode_recursive 0750 0640")

	commandOK("pg_ctl restart with server running", "pg_ctl", "restart", "--pgdata", data)
	if _, e, c := run("pg_ctl", "stop", "--pgdata", data); c != 0 {
		t.Fatalf("system_or_bail pg_ctl stop: exit %d %q", c, e)
	}
}

// checkModeRecursive is PostgreSQL::Test::Utils::check_mode_recursive: every
// directory under dir has dirMode and every regular file fileMode (the
// postmaster.pid and postmaster.opts included); a mismatch is reported.
func checkModeRecursive(t *testing.T, dir string, dirMode, fileMode fs.FileMode) bool {
	t.Helper()
	good := true
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // a file removed while walking, as the .pl tolerates
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		want := fileMode
		if info.IsDir() {
			want = dirMode
		} else if !info.Mode().IsRegular() {
			return nil
		}
		if info.Mode().Perm() != want {
			t.Logf("check_mode_recursive: %s has mode %04o, expected %04o", path, info.Mode().Perm(), want)
			good = false
		}
		return nil
	})
	return good
}

// chmodRecursive is PostgreSQL::Test::Utils::chmod_recursive.
func chmodRecursive(t *testing.T, dir string, dirMode, fileMode fs.FileMode) {
	t.Helper()
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			return os.Chmod(path, dirMode)
		}
		if d.Type().IsRegular() {
			return os.Chmod(path, fileMode)
		}
		return nil
	})
}
