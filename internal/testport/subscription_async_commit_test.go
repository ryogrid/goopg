package testport

import (
	"fmt"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// A subscription's worker commits with the subscription's synchronous_commit,
// off by default, so that each small transaction does not wait for the disk. The
// publisher must not take such a commit for flushed: after a crash of the
// subscriber it sends the lost ones again.
func TestSubscriptionAsyncCommitCrash(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	for _, pg := range []bool{false, true} {
		t.Run(fmt.Sprintf("pg publisher %v", pg), func(t *testing.T) {
			sub := tapnode.NewGoopg(t, repo, "subscriber")
			pub := tapnode.NewGoopg(t, repo, "publisher")
			if pg {
				pub = tapnode.NewPG(t, repo, "publisher")
			}
			pub.AppendConf("wal_level = logical")
			// Only a commit that wants it flushes the WAL.
			sub.AppendConf("wal_writer_delay = 10000")
			for _, n := range []*tapnode.Node{pub, sub} {
				n.Start()
				n.SafePSQL("postgres", "CREATE TABLE t (a int PRIMARY KEY)")
			}
			pub.SafePSQL("postgres", "CREATE PUBLICATION pub FOR TABLE t")
			sub.SafePSQL("postgres", "CREATE SUBSCRIPTION sub CONNECTION '"+pub.ConnStr()+"' PUBLICATION pub")
			waitForSubCatchup(t, pub, "sub")
			wantPoll(t, sub, "SELECT string_agg(srsubstate::text, '') FROM pg_subscription_rel", "r", "table copy")

			send := func(from, to int) {
				for a := from; a <= to; a++ {
					pub.SafePSQL("postgres", fmt.Sprintf("INSERT INTO t VALUES (%d)", a))
				}
				wantPoll(t, sub, "SELECT max(a) FROM t", fmt.Sprint(to), "applied")
			}
			flushed := func(want string) {
				t.Helper()
				wantPoll(t, pub, "SELECT replay_lsn > flush_lsn FROM pg_stat_replication WHERE application_name = 'sub'", want, "applied, not flushed")
			}
			send(1, 5)
			flushed("t")
			sub.Crash()
			sub.Start()
			wantPoll(t, sub, "SELECT count(*), max(a) FROM t", "5|5", "after the crash")

			// The one that wants the flush gets it, without a restart.
			sub.SafePSQL("postgres", "ALTER SUBSCRIPTION sub SET (synchronous_commit = local)")
			send(6, 8)
			flushed("f")
			sub.Crash()
			pub.Stop(tapnode.StopFast)
			sub.Start()
			wantPoll(t, sub, "SELECT count(*), max(a) FROM t", "8|8", "synchronous commits after the crash")
		})
	}
}

// RecordTransactionCommit flushes a commit that removes files, also with
// synchronous_commit = off: they are gone at once, so after a crash the table
// must not point at them.
func TestAsyncCommitOfTruncateCrash(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "node")
	n.AppendConf("wal_writer_delay = 10000")
	n.Start()
	n.SafePSQL("postgres", "CREATE TABLE t AS SELECT g AS a FROM generate_series(1, 1000) g; CREATE TABLE d (a int); CHECKPOINT")
	n.SafePSQL("postgres", "SET synchronous_commit = off; TRUNCATE t")
	n.Crash()
	n.Start()
	if got := n.SafePSQL("postgres", "SELECT count(*) FROM t"); got != "0" {
		t.Errorf("rows after TRUNCATE and a crash: %s, want 0", got)
	}
	n.SafePSQL("postgres", "SET synchronous_commit = off; DROP TABLE d")
	n.Crash()
	n.Start()
	if got := n.SafePSQL("postgres", "SELECT count(*) FROM pg_class WHERE relname = 'd'"); got != "0" {
		t.Error("the dropped table is back, without its file")
	}
}

// A DROP SUBSCRIPTION that is rolled back leaves the origin's progress: without
// it the worker starts where the publisher knows the last flush, applies the
// transactions after it again, and fails on the key for ever.
func TestSubscriptionDropRollbackKeepsProgress(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	pub, sub := tapnode.NewGoopg(t, repo, "publisher"), tapnode.NewGoopg(t, repo, "subscriber")
	pub.AppendConf("wal_level = logical")
	sub.AppendConf("wal_writer_delay = 10000") // the publisher learns of a flush late
	for _, n := range []*tapnode.Node{pub, sub} {
		n.Start()
		n.SafePSQL("postgres", "CREATE TABLE t (a int PRIMARY KEY)")
	}
	pub.SafePSQL("postgres", "CREATE PUBLICATION pub FOR TABLE t")
	sub.SafePSQL("postgres", "CREATE SUBSCRIPTION sub CONNECTION '"+pub.ConnStr()+"' PUBLICATION pub")
	waitForSubCatchup(t, pub, "sub")
	wantPoll(t, sub, "SELECT string_agg(srsubstate::text, '') FROM pg_subscription_rel", "r", "table copy")
	pub.SafePSQL("postgres", "INSERT INTO t VALUES (1)")
	wantPoll(t, sub, "SELECT count(*) FROM t", "1", "applied")

	sub.SafePSQL("postgres", "ALTER SUBSCRIPTION sub DISABLE")
	sub.SafePSQL("postgres", "BEGIN; ALTER SUBSCRIPTION sub SET (slot_name = NONE); DROP SUBSCRIPTION sub; ROLLBACK")
	sub.SafePSQL("postgres", "ALTER SUBSCRIPTION sub ENABLE")
	pub.SafePSQL("postgres", "INSERT INTO t VALUES (2)")
	wantPoll(t, sub, "SELECT count(*) FROM t", "2", "after the rolled-back DROP")
	if got := sub.SafePSQL("postgres", "SELECT apply_error_count FROM pg_stat_subscription_stats"); got != "0" {
		t.Errorf("apply errors: %s, want 0", got)
	}
}
