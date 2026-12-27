package testport

import (
	"fmt"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_PgSubscriptionIsShared: pg_subscription is a shared catalog, so every
// database shows the subscriptions of all of them, told apart by subdbid. With
// only its own ones, pg_createsubscriber's TAP test skipped its waits for the
// catch-up. PG 18.3 is the oracle. P17-149.
func TestPort_PgSubscriptionIsShared(t *testing.T) {
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	const q = `SELECT string_agg(subname || ' ' || datname, ',' ORDER BY subname, datname)
FROM pg_subscription s JOIN pg_database d ON d.oid = s.subdbid`
	const want = "s1 db2,s1 postgres,s2 db2"
	for _, n := range []*tapnode.Node{tapnode.NewPG(t, repo, "pg"), tapnode.NewGoopg(t, repo, "goopg")} {
		n.Start()
		n.SafePSQL("postgres", "CREATE DATABASE db2")
		const create = "CREATE SUBSCRIPTION %s CONNECTION 'dbname=x' PUBLICATION p WITH (connect = false);"
		n.SafePSQL("postgres", "SET client_min_messages = error; "+fmt.Sprintf(create, "s1"))
		n.SafePSQL("db2", "SET client_min_messages = error; "+fmt.Sprintf(create, "s1")+fmt.Sprintf(create, "s2"))
		for _, db := range []string{"postgres", "db2", "template1"} {
			if got := n.SafePSQL(db, q); got != want {
				t.Errorf("%s, database %s: %q, want %q", n.Name(), db, got, want)
			}
		}
	}
}
