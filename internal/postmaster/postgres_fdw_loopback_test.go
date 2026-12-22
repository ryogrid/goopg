package postmaster

import (
	"os"
	"strconv"
	"strings"
	"testing"
)

// TestPostgresFdwLoopback: goopg is its own remote server, as PostgreSQL is in
// the upstream regression test. testdata/postgres_fdw_loopback.txt is what
// PostgreSQL answers; see TestPostgresFdwScan for how to record it.
func TestPostgresFdwLoopback(t *testing.T) {
	runFdwLoopback(t, "testdata/postgres_fdw_loopback")
}

// TestPostgresFdwCore has statements on local tables, whose defects the upstream
// regression test of postgres_fdw showed.
func TestPostgresFdwCore(t *testing.T) {
	runFdwLoopback(t, "testdata/postgres_fdw_core")
}

func runFdwLoopback(t *testing.T, base string) {
	t.Helper()
	file := base + ".txt"
	src, err := os.ReadFile(base + ".sql")
	if err != nil {
		t.Fatal(err)
	}
	oracle := os.Getenv("GOOPG_PGFDW_ORACLE")
	addr := ""
	if oracle != "" {
		addr = startFdwOracle(t, oracle)
	} else {
		addr = startFdwCluster(t)
	}
	l := connectLocal(t, addr)
	port, err := strconv.Atoi(l.port)
	if err != nil {
		t.Fatal(err)
	}
	createServer(l, port, "s1", "", false)
	var steps []fdwStep
	section := ""
	for _, step := range strings.Split(strings.TrimSpace(string(src)), "\n") {
		if strings.HasPrefix(step, "#") {
			section = step
			continue
		}
		parts := strings.Split(step, " | ")
		var reply string
		if arg, ok := strings.CutPrefix(step, `\copy `); ok {
			reply = l.copyFrom(arg)
		} else {
			reply = l.runAll(parts[0], parts[1:], len(parts) > 1)
		}
		steps = append(steps, fdwStep{section, step, strings.ReplaceAll(reply, l.port, "PORT")})
	}
	if oracle != "" {
		if err := os.WriteFile(file, []byte(formatFdwSteps(steps)), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	compareFdwSteps(t, steps, file, nil)
}
