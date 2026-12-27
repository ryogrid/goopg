package testport

import (
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/cluster"
)

// TestMissingColumnMessages compares the errors for columns and tables that a
// statement cannot reference, with their hints and positions.
func TestMissingColumnMessages(t *testing.T) { comparePsqlOutput(t, "missing_column") }

// TestConflictPredicate has partial unique indexes as the arbiters of ON CONFLICT:
// the WHERE of the conflict target must imply the predicate of the index.
func TestConflictPredicate(t *testing.T) { comparePsqlOutput(t, "conflict_predicate") }

// comparePsqlOutput runs testdata/name.sql. testdata/name.expected is the
// output of PostgreSQL 18.3.
func comparePsqlOutput(t *testing.T, name string) {
	t.Helper()
	c := newCluster(t, name)
	mustInitStart(t, c)
	defer func() { _ = c.Stop(cluster.ShutdownImmediate) }()
	want, err := os.ReadFile("testdata/" + name + ".expected")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(clientToolBin(t, "psql"), "-Xa", "-d", c.DSN(), "-f", "testdata/"+name+".sql")
	cmd.Env = append(os.Environ(), "PGCLIENTENCODING=UTF8")
	raw, _ := cmd.CombinedOutput() // the statements fail
	got := regexp.MustCompile(`(?m)^psql:[^ ]*: `).ReplaceAllString(string(raw), "")
	g, w := strings.Split(got, "\n"), strings.Split(string(want), "\n")
	for i := range min(len(g), len(w)) {
		if g[i] != w[i] {
			t.Fatalf("line %d differs\n got: %s\nwant: %s", i+1,
				strings.Join(g[max(0, i-3):min(len(g), i+3)], "\n      "), strings.Join(w[max(0, i-3):min(len(w), i+3)], "\n      "))
		}
	}
	if len(g) != len(w) {
		t.Fatalf("%d lines, want %d", len(g), len(w))
	}
}
