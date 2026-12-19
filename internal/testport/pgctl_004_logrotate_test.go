package testport

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// pgCtl004Assertions is the number of assertions
// postgres/src/bin/pg_ctl/t/004_logrotate.pl makes: two current_logfiles
// checks, plus a content match and a pg_current_logfile() check for each of
// stderr, csvlog and jsonlog, before and after the rotation.
const pgCtl004Assertions = 14

// TestPort_PgCtl004LogrotateWire is the M0095-0004h re-port of
// postgres/src/bin/pg_ctl/t/004_logrotate.pl. The steps:
// - a goopg node runs with logging_collector = on and
//   log_destination = 'stderr, csvlog, jsonlog'.
// - SELECT 1/0 must reach all three files that current_logfiles names, and
//   pg_current_logfile(format) must agree with each name.
// - `pg_ctl logrotate` switches to new files, and a syntax error must reach
//   each of those.
// Every assertion is made in order and counted ("tap pg_ctl 004: a/n").
//
// TestPort_PgCtl004LogrotateAdapted stays the must-pass function until this
// one passes and replaces it. Set GOOPG_TAP_PGCTL004=1 to run it.
func TestPort_PgCtl004LogrotateWire(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping client-tool TAP port in short mode")
	}
	if os.Getenv("GOOPG_TAP_PGCTL004") == "" {
		t.Skip("M0095-0004h re-port in progress; set GOOPG_TAP_PGCTL004=1 to run")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)

	passed, seen := 0, 0
	defer func() {
		t.Logf("tap pg_ctl 004 %s: %d/%d assertions passed (%d reached)", t.Name(), passed, pgCtl004Assertions, seen)
		if !t.Failed() && seen != pgCtl004Assertions {
			t.Errorf("reached %d assertions, the .pl makes %d", seen, pgCtl004Assertions)
		}
	}()
	ok := func(cond bool, name string, detail ...string) {
		t.Helper()
		seen++
		if cond {
			passed++
			return
		}
		t.Errorf("not ok %d: %s %q", seen, name, detail)
	}
	// $PostgreSQL::Test::Utils::timeout_default is 180 s; the .pl polls
	// 10 times a second.
	const maxAttempts = 10 * 180

	node := tapnode.NewGoopg(t, repo, "primary")
	for _, l := range []string{"logging_collector = on", "log_destination = 'stderr, csvlog, jsonlog'",
		"log_rotation_age = 0", "lc_messages = 'C'"} {
		node.AppendConf(l)
	}
	node.Start()
	defer node.Stop(tapnode.StopFast)

	// fetch_file_name: the last "<format> <name>" line of current_logfiles.
	fetchFileName := func(logfiles, format string) string {
		name := ""
		for _, line := range strings.Split(logfiles, "\n") {
			if m := regexp.MustCompile(regexp.QuoteMeta(format) + ` (.*)$`).FindStringSubmatch(line); m != nil {
				name = m[1]
			}
		}
		return name
	}
	checkLogPattern := func(format, logfiles, pattern string) {
		t.Helper()
		lfname := fetchFileName(logfiles, format)
		var contents string
		for i := 0; i < maxAttempts; i++ {
			b, _ := os.ReadFile(filepath.Join(node.DataDir(), lfname))
			contents = string(b)
			if strings.Contains(contents, pattern) {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		ok(strings.Contains(contents, pattern), "found expected log file content for "+format, lfname)
		got, _ := node.PSQL("postgres", "SELECT pg_current_logfile('"+format+"')")
		ok(got == lfname, "pg_current_logfile() gives correct answer with "+format, got, lfname)
	}
	// The .pl's qr|^stderr ...\ncsvlog ...\njsonlog ...$|: no /m, so ^ is the
	// start and $ the end (or before a final newline).
	sane := perlRegexp(`^stderr log/postgresql-.*log\ncsvlog log/postgresql-.*csv\njsonlog log/postgresql-.*json$`)

	_, _ = node.PSQL("postgres", "SELECT 1/0")
	var current string
	for i := 0; i < maxAttempts; i++ {
		b, err := os.ReadFile(filepath.Join(node.DataDir(), "current_logfiles"))
		if err == nil {
			current = string(b)
			break
		}
		if i == maxAttempts-1 {
			t.Fatalf("current_logfiles: %v", err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Logf("current_logfiles = %s", current)
	ok(sane.MatchString(current), "current_logfiles is sane", current)
	for _, f := range []string{"stderr", "csvlog", "jsonlog"} {
		checkLogPattern(f, current, "division by zero")
	}

	// Sleep so the rotated files get new names (the names have one-second
	// resolution), then $node->logrotate (pg_ctl logrotate).
	time.Sleep(2 * time.Second)
	cmd := exec.Command(filepath.Join(tapnode.BinDir(repo), "pg_ctl"), "logrotate", "-D", node.DataDir())
	cmd.Env = append(os.Environ(), "LD_LIBRARY_PATH="+filepath.Join(repo, "postgres", "local_install", "lib"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("pg_ctl logrotate: %v\n%s", err, out)
	}
	var newCurrent string
	for i := 0; i < maxAttempts; i++ {
		b, _ := os.ReadFile(filepath.Join(node.DataDir(), "current_logfiles"))
		newCurrent = string(b)
		if newCurrent != current {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Logf("now current_logfiles = %s", newCurrent)
	ok(sane.MatchString(newCurrent), "new current_logfiles is sane", newCurrent)

	_, _ = node.PSQL("postgres", "fee fi fo fum")
	for _, f := range []string{"stderr", "csvlog", "jsonlog"} {
		checkLogPattern(f, newCurrent, "syntax error")
	}
}
