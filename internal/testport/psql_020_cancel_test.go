//go:build !windows

package testport

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_Psql020Cancel ports postgres/src/bin/psql/t/020_cancel.pl (the .pl
// skips on Windows, where SIGINT would end the test itself): psql runs
// `select pg_sleep(<timeout_default>)` from stdin with ON_ERROR_STOP; once
// pg_stat_activity shows the query, the test sends psql SIGINT, psql sends a
// CancelRequest, and the backend fails the statement with "canceling
// statement due to user request" — both of the .pl's assertions. It
// replaced TestPort_Psql020CancelAdapted, which killed an idle psql and
// checked the server still answered. M0095-0004e.
func TestPort_Psql020Cancel(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping client-tool TAP port in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)

	node := tapnode.NewGoopg(t, repo, "main")
	node.Start()

	// local %ENV = $node->_get_env(): psql reaches the node through PG*.
	var stdout, stderr bytes.Buffer
	cmd := exec.Command(filepath.Join(tapnode.BinDir(repo), "psql"), "--no-psqlrc", "--set", "ON_ERROR_STOP=1")
	cmd.Env = append(os.Environ(), "PGHOST="+node.Host(), "PGPORT="+node.Port(), "PGUSER="+node.User(),
		"PGDATABASE=postgres", "PGPASSWORD=", "LC_MESSAGES=C",
		"LD_LIBRARY_PATH="+filepath.Join(repo, "postgres", "local_install", "lib"))
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	exited := false
	defer func() {
		if !exited {
			_ = cmd.Process.Kill()
			<-done
		}
	}()

	// Send the sleep command (timeout_default is 180 s) and wait until the
	// server has registered it.
	if _, err := stdin.Write([]byte("select pg_sleep(180);\n")); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(180 * time.Second)
	for {
		out, _ := node.PSQL("postgres", "SELECT (SELECT count(*) FROM pg_stat_activity WHERE query ~ '^select pg_sleep') > 0;")
		if strings.TrimSpace(out) == "t" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for pg_sleep in pg_stat_activity")
		}
		time.Sleep(100 * time.Millisecond)
	}

	// Send cancel request.
	if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	// finish $h: psql runs on (stdin stays open, as IPC::Run's does until
	// finish) — with ON_ERROR_STOP the failed statement ends it.
	var result error
	select {
	case result = <-done:
	case <-time.After(60 * time.Second):
		_ = stdin.Close()
		select {
		case result = <-done:
		case <-time.After(30 * time.Second):
			t.Fatalf("psql did not exit after SIGINT; stderr %q", stderr.String())
		}
	}
	exited = true

	passed := 0
	if result != nil {
		passed++
	} else {
		t.Errorf("not ok 1: query failed as expected (psql exited 0); stdout %q", stdout.String())
	}
	if strings.Contains(stderr.String(), "canceling statement due to user request") {
		passed++
	} else {
		t.Errorf("not ok 2: query was canceled — stderr %q", stderr.String())
	}
	t.Logf("tap 020 %s: %d/2 assertions passed (2 reached)", t.Name(), passed)
}
