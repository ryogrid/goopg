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

// TestPort_PostgresFdwMixedShards runs bench/sharding/mixed.sh: tables over a goopg
// shard and a PostgreSQL shard give the same rows, messages and remote statements as
// over two PostgreSQL shards, behind a goopg coordinator as behind a PostgreSQL one,
// also when a shard is killed in a query, in a write and at COMMIT.
func TestPort_PostgresFdwMixedShards(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	bin := postgresFdwBin(t, repo)
	dir := t.TempDir()
	goopg := filepath.Join(dir, "goopg")
	build := exec.Command("go", "build", "-o", goopg, "./cmd/goopg")
	build.Dir = repo
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	var ports []string
	for range 4 {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		_, port, _ := net.SplitHostPort(ln.Addr().String())
		ports = append(ports, port)
		ln.Close()
	}
	run := func(args ...string) string {
		cmd := exec.Command(filepath.Join(repo, "bench/sharding/mixed.sh"), args...)
		cmd.Env = append(os.Environ(), "DATA="+filepath.Join(dir, "data"), "GOOPG="+goopg, "PGBIN="+bin, "PORTS="+strings.Join(ports, " "),
			"PG_OPTIONS=-c fsync=off -c max_prepared_transactions=2 -c shared_buffers=32MB", "GOMEMLIMIT=2GiB")
		log, err := os.Create(filepath.Join(dir, args[0]+".log")) // no pipe that a server could keep open
		if err != nil {
			t.Fatal(err)
		}
		defer log.Close()
		cmd.Stdout, cmd.Stderr = log, log
		err = cmd.Run()
		out, _ := os.ReadFile(log.Name())
		if err != nil {
			t.Fatalf("mixed.sh %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	t.Cleanup(func() { run("down") })
	run("up")
	for _, c := range []struct {
		command, victim, how string
		least                int
	}{{"sql", "", "", 13}, {"failures", "1", "false-second", 1}, {"failures", "2", "true-first", 2}} {
		t.Setenv("VICTIMS", c.victim)
		t.Setenv("HOW", c.how)
		n := 0
		for _, line := range strings.Split(strings.TrimSpace(run(c.command)), "\n") {
			name, result, _ := strings.Cut(line, ": ")
			if n++; result != "equal" {
				diff, _ := os.ReadFile(filepath.Join(dir, "data/out", name+".diff"))
				t.Errorf("%s\n%s", line, diff)
			}
		}
		if n < c.least {
			t.Errorf("%s %s has compared only %d outputs", c.command, c.victim, n)
		}
	}
}
