package testport

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// compareScript runs testdata/NAME.sql in psql and compares the output with
// testdata/NAME.txt, which PostgreSQL 18.3 has printed for it.
func compareScript(t *testing.T, dsn, name string) {
	t.Helper()
	script, err := os.Open("testdata/" + name + ".sql")
	if err != nil {
		t.Fatal(err)
	}
	defer script.Close()
	want, err := os.ReadFile("testdata/" + name + ".txt")
	if err != nil {
		t.Fatal(err)
	}
	install := filepath.Join(repoRoot(t), "postgres", "local_install")
	cmd := exec.Command(filepath.Join(install, "bin", "psql"), "-X", "-q", "-A", "-t", "-d", dsn)
	cmd.Env = append(os.Environ(), "LC_ALL=C", "LD_LIBRARY_PATH="+filepath.Join(install, "lib"))
	cmd.Stdin = script
	got, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("psql: %v\n%s", err, got)
	}
	g, w := strings.Split(string(got), "\n"), strings.Split(string(want), "\n")
	for i := range max(len(g), len(w)) {
		if i >= len(g) || i >= len(w) || g[i] != w[i] {
			t.Fatalf("line %d of the output differs from %s.txt\ngot  %q\nwant %q", i+1, name,
				strings.Join(g[min(i, len(g)):min(i+5, len(g))], "\n"), strings.Join(w[min(i, len(w)):min(i+5, len(w))], "\n"))
		}
	}
}

// TestPort_Cursors: FETCH and MOVE in every direction, the options of DECLARE,
// pg_cursors, and what a cursor sees of later changes.
func TestPort_Cursors(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "cursors", "--encoding=UTF8", "--locale=C")
	n.Start()
	defer n.Stop("fast")
	compareScript(t, n.ConnStr(), "cursors")
}
