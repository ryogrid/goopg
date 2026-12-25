package testport

import (
	"fmt"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

const (
	toastTable  = "CREATE TABLE b (i int, v text); ALTER TABLE b ALTER v SET STORAGE EXTERNAL"
	toastInsert = "INSERT INTO b SELECT i, repeat(chr(64 + i), 5000) FROM generate_series(%, %+2) i"
	toastRight  = "SELECT count(*) || ' of ' || (SELECT count(*) FROM b) FROM b WHERE v = repeat(chr((64 + i)::int), 5000)"
)

// addToastValues stores three more large values and checks all of them.
func addToastValues(t *testing.T, node *tapnode.Node, db, when string, first int) {
	t.Helper()
	node.SafePSQL(db, strings.ReplaceAll(toastInsert, "%", fmt.Sprint(first)))
	want := fmt.Sprintf("%d of %[1]d", first+2)
	if got := node.SafePSQL(db, toastRight); got != want {
		t.Errorf("%s, database %s: %s values are right, want %s", when, db, got, want)
	}
}

// No value gets the chunk_id of another one in any database: after a restart, a
// crash, in a copy of the database and in a new file of the table.
func TestToastValuesAfterRestart(t *testing.T) {
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	node := tapnode.NewGoopg(t, repo, "node")
	node.Start()
	node.SafePSQL("postgres", "CREATE DATABASE other")
	node.SafePSQL("other", toastTable)
	addToastValues(t, node, "other", "at first", 1)
	node.Restart()
	addToastValues(t, node, "other", "after a restart", 4)
	node.Crash()
	node.Start()
	node.SafePSQL("postgres", "CREATE DATABASE copy TEMPLATE other")
	addToastValues(t, node, "copy", "in a copy", 7)
	addToastValues(t, node, "other", "after a crash", 7)
	node.Restart()
	node.SafePSQL("other", "VACUUM FULL b")
	addToastValues(t, node, "other", "after VACUUM FULL", 10)
	node.Restart()
	node.SafePSQL("other", "ALTER TABLE b ALTER i TYPE bigint")
	addToastValues(t, node, "other", "after ALTER TYPE", 13)
	addToastValues(t, node, "copy", "after restarts", 10)
}

// The same on a standby that becomes a primary while it runs.
func TestToastValuesAfterPromotion(t *testing.T) {
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	primary := tapnode.NewGoopg(t, repo, "primary")
	primary.Start()
	primary.SafePSQL("postgres", toastTable)
	primary.SafePSQL("postgres", "CREATE DATABASE other")
	primary.SafePSQL("other", toastTable)
	standby := tapnode.InitFromBackupGoopg(t, repo, "standby", primary, primary.Backup("b"), true)
	standby.Start()
	for _, db := range []string{"postgres", "other"} {
		addToastValues(t, primary, db, "on the primary", 1)
	}
	waitForReplayOf(t, primary, standby)
	primary.Stop(tapnode.StopFast)
	standby.Promote()
	// In the order of the primary, so that a counter that starts again gives
	// the same chunk_ids.
	for _, db := range []string{"postgres", "other"} {
		addToastValues(t, standby, db, "after the promotion", 4)
	}
}
