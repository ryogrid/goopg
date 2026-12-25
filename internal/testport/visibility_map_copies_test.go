package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

const indexOnlyCount = "SET enable_seqscan = off; SET enable_bitmapscan = off; SELECT count(*) FROM u WHERE a > 0;"

// TestPort_StandbyVisibilityMap: replay clears the bits of the map that the
// queries of a running standby read, not only those in the file, and a
// promoted standby goes on with the replayed map.
func TestPort_StandbyVisibilityMap(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping standby test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	for _, tc := range []struct {
		name string
		node func(t testing.TB, repo, name string, initArgs ...string) *tapnode.Node
	}{
		{"all-goopg", tapnode.NewGoopg},
		{"pg18-primary-goopg-standby", tapnode.NewPG},
	} {
		t.Run(tc.name, func(t *testing.T) {
			primary := tc.node(t, repo, "primary")
			primary.Start()
			primary.SafePSQL("postgres", "CREATE TABLE u (a int PRIMARY KEY); INSERT INTO u SELECT generate_series(1, 2000)")
			primary.SafePSQL("postgres", "VACUUM u")
			standby := tapnode.InitFromBackupGoopg(t, repo, "standby", primary, primary.Backup("b"), true)
			standby.Start()
			check := func(n *tapnode.Node, when, want string) {
				t.Helper()
				if got := n.SafePSQL("postgres", indexOnlyCount); got != want {
					t.Errorf("%s: %s rows, want %s", when, got, want)
				}
			}
			check(standby, "copied", "2000")
			// A restartpoint must leave the forks to replay.
			primary.SafePSQL("postgres", "CHECKPOINT")
			waitForCatchup(t, primary, standby)
			standby.SafePSQL("postgres", "CHECKPOINT")
			primary.SafePSQL("postgres", "DELETE FROM u WHERE a <= 500")
			waitForCatchup(t, primary, standby)
			check(standby, "after a replayed DELETE", "1500")
			primary.SafePSQL("postgres", "VACUUM u")
			waitForCatchup(t, primary, standby)

			standby.Promote()
			standby.SafePSQL("postgres", "DELETE FROM u WHERE a <= 600")
			check(standby, "promoted", "1400")
			standby.Restart()
			check(standby, "restarted", "1400")
		})
	}
}

// TestPort_FileCopyVisibilityMap: a change in a database made with STRATEGY
// FILE_COPY clears the bits that were copied with the files.
func TestPort_FileCopyVisibilityMap(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	node := tapnode.NewGoopg(t, repo, "main")
	node.Start()
	node.SafePSQL("postgres", "CREATE DATABASE src")
	node.SafePSQL("src", "CREATE TABLE u (a int PRIMARY KEY); INSERT INTO u SELECT generate_series(1, 2000)")
	node.SafePSQL("src", "VACUUM u")
	node.SafePSQL("postgres", "CREATE DATABASE dst TEMPLATE src STRATEGY file_copy")
	node.SafePSQL("dst", "DELETE FROM u WHERE a <= 500")
	node.Restart()
	for db, want := range map[string]string{"src": "2000", "dst": "1500"} {
		if got := node.SafePSQL(db, indexOnlyCount); got != want {
			t.Errorf("%s: %s rows, want %s", db, got, want)
		}
	}
}
