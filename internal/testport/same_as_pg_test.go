package testport

import (
	"fmt"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// answers runs script on n, without stopping at errors, and returns the output
// of each statement with its error, one string per statement. A statement ends
// with a line that ends in ";", COPY FROM stdin with its "\.".
func answers(t *testing.T, n *tapnode.Node, script string) (statements, out []string) {
	t.Helper()
	const mark = "@@"
	var sb strings.Builder
	var cur []string
	for _, line := range strings.Split(strings.TrimSpace(script), "\n") {
		cur = append(cur, line)
		copyIn := strings.HasPrefix(strings.ToLower(cur[0]), "copy ") && strings.Contains(strings.ToLower(cur[0]), "from stdin")
		if copyIn && line != `\.` || !copyIn && !strings.HasSuffix(line, ";") {
			continue
		}
		st := strings.Join(cur, "\n")
		statements, cur = append(statements, st), nil
		fmt.Fprintf(&sb, "%s\n\\if :ERROR\n\\echo :SQLSTATE :LAST_ERROR_MESSAGE\n\\endif\n\\echo %s\n", st, mark)
	}
	if cur != nil {
		t.Fatalf("unfinished statement %q", cur)
	}
	stdout, stderr, _ := n.PSQLConnstr(n.ConnStr(), sb.String(), false)
	out = strings.Split(stdout+"\n", mark+"\n")
	out = out[:len(out)-1]
	if len(out) != len(statements) {
		t.Fatalf("%s: %d answers for %d statements\n%s", n.Name(), len(out), len(statements), stderr)
	}
	return statements, out
}

// sameAsPG runs script on a new cluster of each server and compares the answer
// to every statement, errors with SQLSTATE and message included. initdb has
// options for both.
func sameAsPG(t *testing.T, script string, initdb ...string) {
	t.Helper()
	if testing.Short() {
		t.Skip("starts servers")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	var got [2][]string
	var statements []string
	for i, kind := range pgAndGoopg {
		n := kind.new(t, repo, kind.name, initdb...)
		n.Start()
		statements, got[i] = answers(t, n, script)
		n.Stop("fast")
	}
	for i, st := range statements {
		if pg, g := got[0][i], got[1][i]; pg != g {
			t.Errorf("%s\ngoopg:\n%s\nPostgreSQL:\n%s", st, g, pg)
		}
	}
}
