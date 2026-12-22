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
	const file = "testdata/postgres_fdw_loopback.txt"
	src, err := os.ReadFile("testdata/postgres_fdw_loopback.sql")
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
		reply := l.runAll(parts[0], parts[1:], len(parts) > 1)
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
