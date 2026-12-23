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
			const mark = "@@next"
			answers := func(n *tapnode.Node) []string {
				cmd := n.PSQLCommandsCmd(n.ConnStr() + " dbname=postgres")
				cmd.Args = append(cmd.Args, "-A", "-q", "-f", "/dev/stdin")
				cmd.Stdin = strings.NewReader("\\echo " + mark + "\n" + strings.Join(stmts, "\n\\echo "+mark+"\n"))
				var out bytes.Buffer
				cmd.Stdout, cmd.Stderr = &out, &out
				if err := cmd.Run(); err != nil {
					t.Fatalf("psql: %v\n%s", err, &out)
				}
				return strings.Split(out.String(), mark+"\n")[1:]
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
		})
	}
}
