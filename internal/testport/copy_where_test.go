package testport

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_CopyWhere compares copy_where.sql with what PostgreSQL 18.3 prints for
// it: the WHERE of COPY FROM, and COPY TO of a partitioned table.
func TestPort_CopyWhere(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "copywhere", "--encoding=UTF8", "--locale=C")
	n.Start()
	defer n.Stop("fast")
	script, err := os.Open("testdata/copy_where.sql")
	if err != nil {
		t.Fatal(err)
	}
	defer script.Close()
	want, err := os.ReadFile("testdata/copy_where.txt")
	if err != nil {
		t.Fatal(err)
	}
	install := filepath.Join(repo, "postgres", "local_install")
	cmd := exec.Command(filepath.Join(install, "bin", "psql"), "-X", "-q", "-A", "-t", "-d", n.ConnStr())
	cmd.Env = append(os.Environ(), "LC_ALL=C", "LD_LIBRARY_PATH="+filepath.Join(install, "lib"))
	cmd.Stdin = script
	got, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("psql: %v\n%s", err, got)
	}
	g, w := strings.Split(string(got), "\n"), strings.Split(string(want), "\n")
	for i := range max(len(g), len(w)) {
		if i >= len(g) || i >= len(w) || g[i] != w[i] {
			t.Fatalf("line %d of the output differs from copy_where.txt\ngot  %q\nwant %q", i+1,
				strings.Join(g[min(i, len(g)):min(i+5, len(g))], "\n"), strings.Join(w[min(i, len(w)):min(i+5, len(w))], "\n"))
		}
	}
}
