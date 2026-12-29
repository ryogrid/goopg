package testport

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_SelectItems runs the statements of testdata/selectitems, one to a
// line and each file in one session, and compares rows, their order and the
// messages with PostgreSQL 18.3.
func TestPort_SelectItems(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	pg, g := tapnode.NewPG(t, repo, "pg"), tapnode.NewGoopg(t, repo, "goopg")
	pg.Start()
	g.Start()
	files, err := filepath.Glob(filepath.Join(repo, "internal/testport/testdata/selectitems/*.sql"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no statements: %v", err)
	}
	for _, file := range files {
		t.Run(strings.TrimSuffix(filepath.Base(file), ".sql"), func(t *testing.T) {
			compareAnswers(t, statementLines(t, file), pg, g)
			for _, n := range []*tapnode.Node{pg, g} {
				// The files use the same names.
				n.SafePSQL("postgres", "SET client_min_messages = warning; DROP SCHEMA public CASCADE; CREATE SCHEMA public")
			}
		})
	}
}

// statementLines reads a file of statements, one a line.
func statementLines(t *testing.T, file string) []string {
	t.Helper()
	text, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var stmts []string
	for _, l := range strings.Split(string(text), "\n") {
		if l != "" && !strings.HasPrefix(l, "--") {
			stmts = append(stmts, l)
		}
	}
	return stmts
}

// compareAnswers runs the statements in one session of each server.
func compareAnswers(t *testing.T, stmts []string, pg, g *tapnode.Node) {
	t.Helper()
	const mark = "@@next"
	split := func(out string) []string {
		if restartMode(t) != "" { // the lines of the script have other numbers
			out = psqlMessagePrefix.ReplaceAllString(out, "")
		}
		return strings.Split(out, mark+"\n")[1:]
	}
	answers := func(n *tapnode.Node) []string {
		cmd := n.PSQLCommandsCmd(n.ConnStr() + " dbname=postgres")
		cmd.Args = append(cmd.Args, "-A", "-q")
		script := "\\echo " + mark + "\n" + strings.Join(stmts, "\n\\echo "+mark+"\n")
		if n == g && restartMode(t) != "" {
			return split(withRestarts(t, n, cmd, script, false))
		}
		cmd.Args = append(cmd.Args, "-f", "/dev/stdin")
		cmd.Stdin = strings.NewReader(script)
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		if err := cmd.Run(); err != nil {
			t.Fatalf("psql: %v\n%s", err, &out)
		}
		return split(out.String())
	}
	want, got := answers(pg), answers(g)
	if len(want) != len(stmts) || len(got) != len(stmts) {
		t.Fatalf("%d statements, %d and %d answers", len(stmts), len(got), len(want))
	}
	for i, s := range stmts {
		if got[i] != want[i] {
			t.Errorf("%s\ngoopg:\n%s\nPG 18.3:\n%s", s, got[i], want[i])
		}
	}
}

// TestPort_CatalogStatements compares DDL that changes nothing but catalog
// rows, testdata/catalogstmts/*.sql. A line \restart restarts both servers.
func TestPort_CatalogStatements(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	files, err := filepath.Glob(filepath.Join(repo, "internal/testport/testdata/catalogstmts/*.sql"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no statements: %v", err)
	}
	for _, file := range files {
		name := strings.TrimSuffix(filepath.Base(file), ".sql")
		t.Run(name, func(t *testing.T) {
			pg, g := tapnode.NewPG(t, repo, "pg_"+name), tapnode.NewGoopg(t, repo, "goopg_"+name)
			pg.Start()
			g.Start()
			var part []string
			for _, l := range statementLines(t, file) {
				if l != "\\restart" {
					part = append(part, l)
					continue
				}
				compareAnswers(t, part, pg, g)
				part = nil
				pg.Restart()
				g.Restart()
			}
			compareAnswers(t, part, pg, g)
		})
	}
}
