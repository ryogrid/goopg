package testport

import (
	"fmt"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_FailedDropSubscriptionKeepsReplicating: a DROP SUBSCRIPTION that
// fails, or that is rolled back, leaves the subscription with its table sync
// state, and replication goes on without a missing row, also after the
// subscriber restarts. The PG 18.3 subscriber is the oracle. M0149-0117.
func TestPort_FailedDropSubscriptionKeepsReplicating(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping replication test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	for _, tc := range []struct {
		name string
		new  func(t testing.TB, repo, name string, initArgs ...string) *tapnode.Node
	}{{"pg18-subscriber", tapnode.NewPG}, {"goopg-subscriber", tapnode.NewGoopg}} {
		t.Run(tc.name, func(t *testing.T) {
			pub, sub := tapnode.NewPG(t, repo, "pub"), tc.new(t, repo, "sub")
			pub.AppendConf("wal_level = logical")
			pub.Start()
			sub.Start()
			pub.SafePSQL("postgres", "CREATE TABLE t (a int PRIMARY KEY); INSERT INTO t VALUES (0); CREATE PUBLICATION p FOR TABLE t")
			sub.SafePSQL("postgres", "CREATE TABLE t (a int PRIMARY KEY)")
			sub.SafePSQL("postgres", fmt.Sprintf("CREATE SUBSCRIPTION s CONNECTION '%s' PUBLICATION p", pub.ConnStr()+" dbname=postgres"))
			const state = "SELECT string_agg(srrelid::regclass::text || ' ' || srsubstate::text, ',') FROM pg_subscription_rel"
			if !sub.PollQueryUntil("postgres", state, "t r") {
				t.Fatalf("table sync: %q", sub.SafePSQL("postgres", state))
			}

			n := 0
			check := func(what string) {
				t.Helper()
				if got := sub.SafePSQL("postgres", state); got != "t r" {
					t.Errorf("%s: table sync state %q, want t r", what, got)
				}
				n++
				pub.SafePSQL("postgres", fmt.Sprintf("INSERT INTO t VALUES (%d)", n))
				want := fmt.Sprintf("%d|%d", n+1, n)
				if !sub.PollQueryUntil("postgres", "SELECT count(*) || '|' || max(a) FROM t", want) {
					t.Fatalf("%s: subscriber has %s rows|max, want %s", what, sub.SafePSQL("postgres", "SELECT count(*) || '|' || max(a) FROM t"), want)
				}
			}
			dropFails := func(want string) {
				t.Helper()
				if out, err := sub.PSQL("postgres", "DROP SUBSCRIPTION s"); err == nil || !strings.Contains(err.Error()+out, want) {
					t.Errorf("DROP SUBSCRIPTION: err %v, output %s, want an error with %q", err, out, want)
				}
			}
			check("before")

			pub.Stop(tapnode.StopFast)
			dropFails(`could not connect to publisher when attempting to drop replication slot "s"`)
			pub.Start()
			check("unreachable publisher")
			sub.Restart()
			check("unreachable publisher, then a restart")

			sub.SafePSQL("postgres", "ALTER SUBSCRIPTION s DISABLE")
			sub.SafePSQL("postgres", `BEGIN; ALTER SUBSCRIPTION s SET (slot_name = NONE); DROP SUBSCRIPTION s; ROLLBACK`)
			sub.SafePSQL("postgres", "ALTER SUBSCRIPTION s ENABLE")
			check("rolled-back DROP")
			sub.Restart()
			check("rolled-back DROP, then a restart")

			pub.Stop(tapnode.StopFast)
			dropFails(`could not connect to publisher`)
			sub.Crash()
			sub.Start()
			pub.Start()
			check("unreachable publisher, then a crash")

			sub.SafePSQL("postgres", "DROP SUBSCRIPTION s")
			if got := sub.SafePSQL("postgres", "SELECT (SELECT count(*) FROM pg_subscription), (SELECT count(*) FROM pg_subscription_rel)"); got != "0|0" {
				t.Errorf("after DROP SUBSCRIPTION: subscriptions and table states = %s, want 0|0", got)
			}
			if got := pub.SafePSQL("postgres", "SELECT count(*) FROM pg_replication_slots"); got != "0" {
				t.Errorf("after DROP SUBSCRIPTION: %s slots on the publisher, want 0", got)
			}
			sub.Restart()
			if got := sub.SafePSQL("postgres", "SELECT (SELECT count(*) FROM pg_subscription), (SELECT count(*) FROM pg_subscription_rel)"); got != "0|0" {
				t.Errorf("after DROP SUBSCRIPTION and a restart: subscriptions and table states = %s, want 0|0", got)
			}
		})
	}
}
