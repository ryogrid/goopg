package testport

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TRUNCATE and ANALYZE of several tables, local and foreign.
func TestPort_TruncateAnalyze(t *testing.T) {
	n := startLoopback(t)
	for _, name := range []string{"truncate", "analyze", "foreign"} {
		t.Run(name, func(t *testing.T) { runAsPostgreSQL(t, n, "truncate_analyze", name) })
	}
}

var psqlMessagePrefix = regexp.MustCompile(`(?m)^psql:[^ ]*: `)

// runAsPostgreSQL runs testdata/dir/name.sql in psql and compares with name.want,
// what PostgreSQL 18.3 prints: the rows, "--" and the messages.
func runAsPostgreSQL(t *testing.T, n *tapnode.Node, dir, name string) {
	t.Helper()
	file := filepath.Join("testdata", dir, name)
	script, err := os.ReadFile(file + ".sql")
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(file + ".want")
	if err != nil {
		t.Fatal(err)
	}
	conn := fmt.Sprintf("host=%s port=%s user=postgres dbname=postgres", n.Host(), n.Port())
	stdout, stderr, _ := n.PSQLConnstr(conn, string(script), false)
	got := strings.TrimSpace(stdout) + "\n--\n" + strings.TrimSpace(psqlMessagePrefix.ReplaceAllString(stderr, ""))
	if got != strings.TrimSpace(string(want)) {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}
