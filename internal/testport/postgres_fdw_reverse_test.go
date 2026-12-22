package testport

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/cluster"
	"github.com/goopg/goopg/internal/testutil/pgcluster"
)

// fdwReverseDiffers are the statements of testdata/fdwreverse/steps.sql that
// answer differently when goopg is the remote server, and why.
var fdwReverseDiffers = map[string]string{}

// TestPort_PostgresFdwRemote: goopg is the remote server of the original
// postgres_fdw in PostgreSQL 18.3. The same statements run with PostgreSQL as
// the remote server, and every answer has to be the same.
func TestPort_PostgresFdwRemote(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	bin := postgresFdwBin(t, repo)
	setup, err := os.ReadFile("testdata/fdwreverse/remote.sql")
	if err != nil {
		t.Fatal(err)
	}
	steps, err := os.ReadFile("testdata/fdwreverse/steps.sql")
	if err != nil {
		t.Fatal(err)
	}
	const rule = "host all pwuser 127.0.0.1/32 scram-sha-256"

	pg := func(name string) *pgcluster.Cluster {
		c, err := pgcluster.New(name, pgcluster.Options{BinDir: bin, User: "postgres", DataDir: filepath.Join(t.TempDir(), name),
			ExtraConf: []string{"autovacuum = off", "unix_socket_directories = ''"}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Kill() })
		hba := filepath.Join(c.DataDir(), "pg_hba.conf")
		rules, err := os.ReadFile(hba)
		if err == nil {
			err = os.WriteFile(hba, append([]byte(rule+"\n"), rules...), 0o600)
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		return c
	}
	local, remotePG := pg("local"), pg("remote")

	g, err := cluster.New("fdwreverse", cluster.Options{RepoRoot: repo, DataDir: filepath.Join(t.TempDir(), "goopg")})
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Init(); err != nil {
		t.Fatal(err)
	}
	hba := filepath.Join(g.DataDir(), "pg_hba.conf")
	rules, err := os.ReadFile(hba)
	if err == nil {
		err = os.WriteFile(hba, append([]byte(rule+"\n"), rules...), 0o600)
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Kill() })
	_, port, err := net.SplitHostPort(g.ListenAddr())
	if err != nil {
		t.Fatal(err)
	}

	psql := func(port, db, script string) (stdout, stderr string) {
		cmd := exec.Command(filepath.Join(bin, "psql"), "-X", "-q", "-h", "127.0.0.1", "-p", port, "-U", "postgres", "-d", db, "-f", "-")
		cmd.Env = append(os.Environ(), "PGOPTIONS=", "PGCLIENTENCODING=UTF8")
		cmd.Stdin = strings.NewReader(script)
		var out, errs strings.Builder
		cmd.Stdout, cmd.Stderr = &out, &errs
		if err := cmd.Run(); err != nil {
			t.Fatalf("psql: %v\n%s", err, errs.String())
		}
		return out.String(), errs.String()
	}
	run := func(db, remotePort string) []fdwReverseStep {
		if _, errs := psql(remotePort, "postgres", "SET client_min_messages = warning;\n"+string(setup)); errs != "" {
			t.Fatalf("setup of the remote server for %s: %s", db, errs)
		}
		psql(strconv.Itoa(local.Port()), "postgres", "CREATE DATABASE "+db)
		head := "CREATE EXTENSION postgres_fdw;\n"
		for _, s := range []string{"s1", "s2"} {
			head += fmt.Sprintf("CREATE SERVER %s FOREIGN DATA WRAPPER postgres_fdw OPTIONS (host '127.0.0.1', port '%s', dbname 'postgres');\n"+
				"CREATE USER MAPPING FOR postgres SERVER %[1]s OPTIONS (user 'postgres');\n", s, remotePort)
		}
		for i := 1; i <= 4; i++ {
			head += fmt.Sprintf("CREATE SCHEMA imp%d;\n", i)
		}
		out, errs := psql(strconv.Itoa(local.Port()), db, head+"\\set VERBOSITY verbose\n"+markFdwSteps(string(steps)))
		return fdwReverseSteps(string(steps), strings.ReplaceAll(out, remotePort, "PORT"), strings.ReplaceAll(errs, remotePort, "PORT"))
	}
	psql(strconv.Itoa(local.Port()), "postgres", "CREATE ROLE hubuser")
	want := run("with_pg", strconv.Itoa(remotePG.Port()))
	got := run("with_goopg", port)
	psql(strconv.Itoa(local.Port()), "postgres", "DROP DATABASE with_pg; DROP DATABASE with_goopg; DROP ROLE hubuser")
	if len(got) != len(want) {
		t.Fatalf("%d answers with goopg, %d with PostgreSQL", len(got), len(want))
	}
	seen := map[string]bool{}
	if f := os.Getenv("GOOPG_FDW_REVERSE_OUT"); f != "" { // what PostgreSQL answers
		var b strings.Builder
		for _, s := range want {
			b.WriteString(s.sql + "\n" + s.reply)
		}
		if err := os.WriteFile(f, []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for i := range want {
		why, listed := fdwReverseDiffers[want[i].sql]
		seen[want[i].sql] = true
		switch same := got[i] == want[i]; {
		case same && listed:
			t.Errorf("listed as different (%s) but it is not: %s", why, want[i].sql)
		case !same && !listed:
			t.Errorf("%s\n--- goopg as the remote server\n%s--- PostgreSQL as the remote server\n%s", want[i].sql, got[i].reply, want[i].reply)
		}
	}
	for sql := range fdwReverseDiffers {
		if !seen[sql] {
			t.Errorf("listed as different but not run: %s", sql)
		}
	}
}

// postgresFdwBin finds the installation that scripts/pgfdw-oracle.sh builds; a
// git worktree has it next to the sources that its postgres link points to.
func postgresFdwBin(t *testing.T, repo string) string {
	t.Helper()
	dirs := []string{os.Getenv("GOOPG_PGFDW_ORACLE"), filepath.Join(repo, "tmp/pgfdw/inst/bin")}
	if src, err := filepath.EvalSymlinks(filepath.Join(repo, "postgres")); err == nil {
		dirs = append(dirs, filepath.Join(filepath.Dir(src), "tmp/pgfdw/inst/bin"))
	}
	for _, dir := range dirs {
		for _, lib := range []string{"../lib", "../lib/postgresql"} {
			if _, err := os.Stat(filepath.Join(dir, lib, "postgres_fdw.so")); dir != "" && err == nil {
				return dir
			}
		}
	}
	t.Skip("no PostgreSQL with postgres_fdw; build one with scripts/pgfdw-oracle.sh build")
	return ""
}

type fdwReverseStep struct{ sql, reply string }

const fdwStepMark = "@@@@ "

// markFdwSteps announces every statement. A statement is one line, but for the
// data of COPY.
func markFdwSteps(script string) string {
	var b strings.Builder
	data := false
	for n, line := range strings.Split(strings.TrimSpace(script), "\n") {
		if !data && !strings.HasPrefix(line, "#") {
			fmt.Fprintf(&b, "\\echo '%s%d'\n", fdwStepMark, n)
			fmt.Fprintf(&b, "\\warn '%s%d'\n", fdwStepMark, n)
		}
		if data || !strings.HasPrefix(line, "#") {
			b.WriteString(line + "\n")
		}
		if strings.HasPrefix(line, "COPY ") && strings.Contains(line, "FROM STDIN") {
			data = true
		} else if line == `\.` {
			data = false
		}
	}
	return b.String()
}

var fdwErrorPlaceRE = regexp.MustCompile(`(?m)^LOCATION: .*\n|^psql:<stdin>:\d+: `)

// fdwReverseSteps puts what psql wrote to its two outputs together by statement.
func fdwReverseSteps(script string, outputs ...string) []fdwReverseStep {
	replies := map[int]string{}
	for _, out := range outputs {
		for _, part := range strings.Split(out, fdwStepMark)[1:] {
			num, reply, _ := strings.Cut(part, "\n")
			if n, err := strconv.Atoi(num); err == nil {
				replies[n] += fdwErrorPlaceRE.ReplaceAllString(reply, "")
			}
		}
	}
	var steps []fdwReverseStep
	for n, line := range strings.Split(strings.TrimSpace(script), "\n") {
		if reply, ok := replies[n]; ok {
			steps = append(steps, fdwReverseStep{line, reply})
		}
	}
	return steps
}
