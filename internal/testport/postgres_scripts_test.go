package testport

import (
	"fmt"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_ScriptsOfPostgres compares scripts with the output of PostgreSQL 18.3,
// each in a database of its own.
func TestPort_ScriptsOfPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "scripts", "--encoding=UTF8", "--locale=C")
	n.Start()
	defer n.Stop("fast")
	for _, name := range []string{"json_build", "window_exprs", "partition_tid"} {
		t.Run(name, func(t *testing.T) {
			if _, err := n.PSQL("postgres", "CREATE DATABASE "+name); err != nil {
				t.Fatal(err)
			}
			compareScript(t, fmt.Sprintf("host=%s port=%s user=%s dbname=%s", n.Host(), n.Port(), n.User(), name), name)
		})
	}
}
