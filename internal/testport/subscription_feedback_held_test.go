package testport

import (
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// A goopg subscriber must not report a transaction flushed or replayed before
// it has applied it: the publisher moves confirmed_flush_lsn to that position
// and never sends the transaction again, so a crash of the subscriber would
// lose it. Each test holds the apply with a row lock, lets the publisher's
// WAL and its keepalives go on, watches the reported positions, kills the
// subscriber with SIGKILL and checks that every row arrives exactly once.

var heldApplyPublishers = []struct {
	name string
	node func(t *testing.T, repo string) *tapnode.Node
}{
	{"goopg-publisher", func(t *testing.T, repo string) *tapnode.Node { return tapnode.NewGoopg(t, repo, "publisher") }},
	{"pg18-publisher", func(t *testing.T, repo string) *tapnode.Node { return tapnode.NewPG(t, repo, "publisher") }},
}

// checkNotConfirmed watches the subscription's positions for a while: neither
// may reach end, a position at or past the end of an unapplied commit.
func checkNotConfirmed(t *testing.T, pub *tapnode.Node, end string) {
	t.Helper()
	q := "SELECT s.confirmed_flush_lsn, r.replay_lsn, s.confirmed_flush_lsn >= '" + end + "' OR coalesce(r.replay_lsn >= '" + end + "', false)" +
		" FROM pg_replication_slots s LEFT JOIN pg_stat_replication r ON r.application_name = 'sub' WHERE s.slot_name = 'sub'"
	for deadline := time.Now().Add(4 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		out := pub.SafePSQL("postgres", q)
		if !strings.HasSuffix(out, "|f") {
			t.Errorf("subscriber confirmed a transaction it has not applied: end %s, confirmed|replay|bad = %s", end, out)
			return
		}
	}
}

func heldApplyNodes(t *testing.T, repo string, mk func(*testing.T, string) *tapnode.Node, immediate bool) (pub, sub *tapnode.Node) {
	pub, sub = mk(t, repo), tapnode.NewGoopg(t, repo, "subscriber")
	for _, l := range []string{"wal_level = logical", "max_prepared_transactions = 10", "autovacuum = off"} {
		pub.AppendConf(l)
	}
	if immediate {
		pub.AppendConf("debug_logical_replication_streaming = immediate")
	}
	sub.AppendConf("max_prepared_transactions = 10")
	pub.Start()
	sub.Start()
	for _, n := range []*tapnode.Node{pub, sub} {
		// log has no key: a transaction applied twice shows as extra rows.
		n.SafePSQL("postgres", "CREATE TABLE t (a int PRIMARY KEY, b text); CREATE TABLE log (a int); CREATE TABLE other (a int)")
	}
	return pub, sub
}

func TestSubscriptionFeedbackHeldApply(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	for _, p := range heldApplyPublishers {
		for _, m := range []struct {
			name, options       string
			immediate, prepared bool
		}{
			{"simple", "streaming = off", false, false},
			{"prepared", "streaming = off, two_phase = on", false, true},
			{"streamed", "streaming = on", true, false},
			{"streamed-prepared", "streaming = on, two_phase = on", true, true},
			{"parallel", "streaming = parallel", true, false},
			{"parallel-prepared", "streaming = parallel, two_phase = on", true, true},
		} {
			t.Run(p.name+"/"+m.name, func(t *testing.T) {
				pub, sub := heldApplyNodes(t, repo, p.node, m.immediate)
				pub.SafePSQL("postgres", "CREATE PUBLICATION pub FOR ALL TABLES")
				sub.SafePSQL("postgres", "CREATE SUBSCRIPTION sub CONNECTION '"+pub.ConnStr()+"' PUBLICATION pub WITH ("+m.options+")")
				waitForSubCatchup(t, pub, "sub")
				if m.prepared && !sub.PollQueryUntil("postgres", "SELECT subtwophasestate FROM pg_subscription", "e") {
					t.Fatal("two_phase was not enabled")
				}

				// The apply waits for this transaction at row 10.
				holder := sub.BackgroundPSQL("postgres", true)
				holder.QuerySafe("BEGIN; INSERT INTO t VALUES (10, 'held')")

				tx := pub.BackgroundPSQL("postgres", true)
				tx.QuerySafe("BEGIN; INSERT INTO t SELECT i, 'x' FROM generate_series(1, 20) i; INSERT INTO log SELECT generate_series(1, 20)")
				// A transaction that commits while the held one is open.
				pub.SafePSQL("postgres", "INSERT INTO other VALUES (1)")
				if !sub.PollQueryUntil("postgres", "SELECT count(*) FROM other", "1") {
					t.Fatal("the transaction committed first did not arrive")
				}
				if m.prepared {
					tx.QuerySafe("PREPARE TRANSACTION 'g'")
				} else {
					tx.QuerySafe("COMMIT")
				}
				end := tx.QuerySafe("SELECT pg_current_wal_lsn()")
				pub.SafePSQL("postgres", "INSERT INTO other VALUES (2)")

				checkNotConfirmed(t, pub, end)
				if got := sub.SafePSQL("postgres", "SELECT (SELECT count(*) FROM log), (SELECT count(*) FROM other), (SELECT count(*) FROM pg_prepared_xacts)"); got != "0|1|0" {
					t.Fatalf("the apply was not held: log|other|prepared = %s", got)
				}

				sub.Crash()
				sub.Start()
				if m.prepared {
					if !sub.PollQueryUntil("postgres", "SELECT count(*) FROM pg_prepared_xacts", "1") {
						t.Fatal("the prepared transaction was lost by the crash")
					}
					pub.SafePSQL("postgres", "COMMIT PREPARED 'g'")
				}
				waitForSubCatchup(t, pub, "sub")
				const q = "SELECT (SELECT count(*) FROM t WHERE b = 'x'), (SELECT count(*) || '/' || count(DISTINCT a) FROM log), (SELECT count(*) || '/' || count(DISTINCT a) FROM other)"
				if got := sub.SafePSQL("postgres", q); got != "20|20/20|2/2" {
					t.Errorf("after the crash: t|log|other = %s, want 20|20/20|2/2", got)
				}
			})
		}
	}
}

// The same with the copy of a newly published table held: changes to it and
// to a table already replicated must wait for the copy or survive the crash.
func TestSubscriptionFeedbackHeldTableSync(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	for _, p := range heldApplyPublishers {
		t.Run(p.name, func(t *testing.T) {
			pub, sub := heldApplyNodes(t, repo, p.node, false)
			pub.SafePSQL("postgres", "CREATE PUBLICATION pub FOR TABLE log")
			sub.SafePSQL("postgres", "CREATE SUBSCRIPTION sub CONNECTION '"+pub.ConnStr()+"' PUBLICATION pub")
			waitForSubCatchup(t, pub, "sub")
			pub.SafePSQL("postgres", "INSERT INTO t SELECT i, 'x' FROM generate_series(1, 20) i")
			pub.SafePSQL("postgres", "ALTER PUBLICATION pub ADD TABLE t")
			waitForSubCatchup(t, pub, "sub")

			holder := sub.BackgroundPSQL("postgres", true)
			holder.QuerySafe("BEGIN; INSERT INTO t VALUES (10, 'held')")
			refresh := sub.BackgroundPSQL("postgres", true)
			refresh.Send("ALTER SUBSCRIPTION sub REFRESH PUBLICATION;\n")
			if !pub.PollQueryUntil("postgres", "SELECT count(*) FROM pg_replication_slots WHERE slot_name LIKE 'pg_%_sync_%'", "1") {
				t.Fatal("the table synchronisation did not start")
			}

			tx := pub.BackgroundPSQL("postgres", true)
			tx.QuerySafe("BEGIN; INSERT INTO t SELECT i, 'x' FROM generate_series(21, 40) i; INSERT INTO log SELECT generate_series(1, 20); COMMIT")
			end := tx.QuerySafe("SELECT pg_current_wal_lsn()")
			pub.SafePSQL("postgres", "INSERT INTO other VALUES (1)")
			checkNotConfirmed(t, pub, end)

			sub.Crash()
			sub.Start()
			// The refresh had not finished, so it is repeated.
			sub.SafePSQL("postgres", "ALTER SUBSCRIPTION sub REFRESH PUBLICATION")
			waitForSubCatchup(t, pub, "sub")
			if !sub.PollQueryUntil("postgres", "SELECT count(*) FROM pg_subscription_rel WHERE srsubstate <> 'r'", "0") {
				t.Fatal("a table did not become ready")
			}
			const q = "SELECT (SELECT count(*) FROM t WHERE b = 'x'), (SELECT count(*) || '/' || count(DISTINCT a) FROM log)"
			if got := sub.SafePSQL("postgres", q); got != "40|20/20" {
				t.Errorf("after the crash: t|log = %s, want 40|20/20", got)
			}
		})
	}
}
