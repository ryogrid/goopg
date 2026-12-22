package testport

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// pgCtl003Assertions is the number of assertions
// postgres/src/bin/pg_ctl/t/003_promote.pl makes. Each command_fails_like
// counts twice (exit status, then the stderr match).
const pgCtl003Assertions = 12

// TestPort_PgCtl003Promote is the faithful M0095-0004g port of
// postgres/src/bin/pg_ctl/t/003_promote.pl. The real pg_ctl promote runs
// against goopg nodes: the three failures (missing directory, server not
// running, primary not in standby mode), then a streaming standby promoted
// with --no-wait and polled, and a second standby promoted with the default
// wait. Every assertion is made in order and counted ("tap pg_ctl 003: a/n").
func TestPort_PgCtl003Promote(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping client-tool TAP port in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	pgCtl := filepath.Join(tapnode.BinDir(repo), "pg_ctl")
	env := append(os.Environ(), "LD_LIBRARY_PATH="+filepath.Join(repo, "postgres", "local_install", "lib"),
		"LC_MESSAGES=C")

	passed, seen := 0, 0
	defer func() {
		t.Logf("tap pg_ctl 003 %s: %d/%d assertions passed (%d reached)", t.Name(), passed, pgCtl003Assertions, seen)
		if !t.Failed() && seen != pgCtl003Assertions {
			t.Errorf("reached %d assertions, the .pl makes %d", seen, pgCtl003Assertions)
		}
	}()
	ok := func(cond bool, name string, detail ...string) {
		t.Helper()
		seen++
		if cond {
			passed++
			return
		}
		t.Errorf("not ok %d: %s %v", seen, name, detail)
	}
	run := func(args ...string) (stdout, stderr string, code int) {
		t.Helper()
		var o, e bytes.Buffer
		cmd := exec.Command(pgCtl, args...)
		cmd.Env = env
		cmd.Stdout, cmd.Stderr = &o, &e
		cmd.WaitDelay = 10e9
		err := cmd.Run()
		if ee, isExit := err.(*exec.ExitError); isExit {
			code = ee.ExitCode()
		} else if err != nil && err != exec.ErrWaitDelay {
			t.Fatalf("pg_ctl %v: %v", args, err)
		}
		return o.String(), e.String(), code
	}
	// command_fails_like: the command fails, and its stderr matches.
	commandFailsLike := func(re, name string, args ...string) {
		t.Helper()
		_, e, c := run(args...)
		ok(c != 0, name+": exit code not 0")
		ok(regexp.MustCompile(re).MatchString(e), name+": matches", e)
	}
	commandOK := func(name string, args ...string) {
		t.Helper()
		o, e, c := run(args...)
		ok(c == 0, name, o, e)
	}

	tempdir := t.TempDir()
	commandFailsLike(`directory .* does not exist`, "pg_ctl promote with nonexistent directory",
		"--pgdata", filepath.Join(tempdir, "nonexistent"), "promote")

	primary := tapnode.NewGoopg(t, repo, "primary")
	commandFailsLike(`PID file .* does not exist`, "pg_ctl promote of not running instance fails",
		"--pgdata", primary.DataDir(), "promote")

	primary.Start()
	commandFailsLike(`not in standby mode`, "pg_ctl promote of primary instance fails",
		"--pgdata", primary.DataDir(), "promote")

	bkp := primary.Backup("my_backup")
	standby := tapnode.InitFromBackupGoopg(t, repo, "standby", primary, bkp, true)
	standby.Start()
	got := standby.SafePSQL("postgres", "SELECT pg_is_in_recovery()")
	ok(got == "t", "standby is in recovery", got)
	commandOK("pg_ctl --no-wait promote of standby runs",
		"--pgdata", standby.DataDir(), "--no-wait", "promote")
	ok(standby.PollQueryUntil("postgres", "SELECT NOT pg_is_in_recovery()", "t"),
		"promoted standby is not in recovery")

	standby2 := tapnode.InitFromBackupGoopg(t, repo, "standby2", primary, bkp, true)
	standby2.Start()
	got = standby2.SafePSQL("postgres", "SELECT pg_is_in_recovery()")
	ok(got == "t", "standby is in recovery", got)
	commandOK("pg_ctl promote of standby runs", "--pgdata", standby2.DataDir(), "promote")
	got = standby2.SafePSQL("postgres", "SELECT pg_is_in_recovery()")
	ok(got == "f", "promoted standby is not in recovery", got)
}
