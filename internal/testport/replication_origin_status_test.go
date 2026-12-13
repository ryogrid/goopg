package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_ReplicationOriginStatus checks pg_replication_origin_status on a
// goopg subscriber through an origin's life, as compared with PG 18.3
// (M0149-0081b). Its progress moves when a remote transaction, PREPARE,
// COMMIT PREPARED or ROLLBACK PREPARED is applied, but not for a local
// transaction (also one after a remote PREPARE, which used to keep the
// origin) or a failed apply. DROP SUBSCRIPTION removes the row. Reading the
// view takes SELECT on it and EXECUTE on its function. The test also follows
// the subscription's statistics entry: made by CREATE, counting the failed
// apply, removed by DROP (M0149-0082a).
func TestPort_ReplicationOriginStatus(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping replication test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	pub, sub := tapnode.NewGoopg(t, repo, "publisher"), tapnode.NewGoopg(t, repo, "subscriber")
	pub.AppendConf("wal_level = logical")
	for _, n := range []*tapnode.Node{pub, sub} {
		n.AppendConf("max_prepared_transactions = 10")
		n.Start()
	}
	P := func(sql string) string { t.Helper(); return pub.SafePSQL("postgres", sql) }
	S := func(sql string) string { t.Helper(); return sub.SafePSQL("postgres", sql) }
	wait := func(n *tapnode.Node, query, what string) {
		t.Helper()
		if !n.PollQueryUntil("postgres", query, "t") {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
	const view = "pg_replication_origin_status"
	P("CREATE TABLE t (a int PRIMARY KEY)")
	S("CREATE TABLE t (a int PRIMARY KEY)")
	P("CREATE PUBLICATION p FOR TABLE t")
	S("CREATE SUBSCRIPTION s CONNECTION '" + pub.ConnStr() + "' PUBLICATION p WITH (copy_data = false, two_phase = true)")
	// The subscription's statistics entry exists until DROP SUBSCRIPTION, so
	// the check after the drop means something (M0149-0082a).
	subOID := S("SELECT oid FROM pg_subscription")
	haveStats := func() string { return S("SELECT pg_stat_have_stats('subscription', 0, " + subOID + ")") }
	if got := haveStats(); got != "t" {
		t.Errorf("after CREATE SUBSCRIPTION: pg_stat_have_stats = %s, want t", got)
	}
	wait(sub, "SELECT subtwophasestate = 'e' FROM pg_subscription", "two_phase to be enabled")
	wait(sub, "SELECT count(*) = 1 FROM "+view, "the origin's row")
	if got := S("SELECT s.external_id = 'pg_' || u.oid, s.local_id::text = o.roident::text, s.remote_lsn, s.local_lsn FROM " + view + " s, pg_subscription u, pg_replication_origin o"); got != "t|t|0/0|0/0" {
		t.Errorf("before any transaction: %q, want t|t|0/0|0/0", got)
	}

	state := func() string { return S("SELECT remote_lsn || ' ' || local_lsn FROM " + view) }
	last := state()
	moved := func(what, sql string) {
		t.Helper()
		P(sql)
		l := strings.Fields(last)
		wait(sub, "SELECT remote_lsn > '"+l[0]+"' AND local_lsn > '"+l[1]+"' AND local_lsn <= pg_current_wal_lsn() FROM "+view, "progress after "+what)
		last = state()
	}
	same := func(what string) {
		t.Helper()
		if got := state(); got != last {
			t.Errorf("%s moved the progress from %s to %s", what, last, got)
		}
	}
	moved("an insert", "INSERT INTO t VALUES (1)")
	S("INSERT INTO t VALUES (100)")
	same("a local insert")
	moved("PREPARE", "BEGIN; INSERT INTO t VALUES (2); PREPARE TRANSACTION 'g1'")
	for _, v := range []string{"101", "102", "103"} {
		S("INSERT INTO t VALUES (" + v + ")")
	}
	same("local inserts after a remote PREPARE")
	moved("COMMIT PREPARED", "COMMIT PREPARED 'g1'")
	moved("the second PREPARE", "BEGIN; INSERT INTO t VALUES (3); PREPARE TRANSACTION 'g2'")
	moved("ROLLBACK PREPARED", "ROLLBACK PREPARED 'g2'")
	if got := S("SELECT string_agg(a::text, ',' ORDER BY a) FROM t"); got != "1,2,100,101,102,103" {
		t.Errorf("rows = %q", got)
	}

	// The conflicting row makes the apply fail until it is deleted.
	S("INSERT INTO t VALUES (50)")
	offset := sub.LogSize()
	P("INSERT INTO t VALUES (50)")
	failed := false
	for i := 0; i < 100 && !failed; i++ {
		failed = strings.Contains(sub.LogFrom(offset), "insert_exists")
		S("SELECT pg_sleep(0.1)")
	}
	if !failed {
		t.Fatal("the conflicting insert did not fail")
	}
	same("a failed apply")
	wait(sub, "SELECT apply_error_count > 0 AND confl_insert_exists > 0 AND sync_error_count = 0 AND stats_reset IS NULL FROM pg_stat_subscription_stats", "the failed apply to be counted")
	S("DELETE FROM t WHERE a = 50")
	// pg_stat_reset_subscription_stats zeroes the counters, and a later reset
	// is newer even when the two times are shown in different time zones
	// (M0149-0082c).
	wait(sub, "SELECT pg_stat_reset_subscription_stats("+subOID+") IS NOT NULL", "the reset")
	reset1 := S("SET timezone = 'Asia/Tokyo'; SELECT stats_reset FROM pg_stat_subscription_stats WHERE stats_reset IS NOT NULL")
	S("SELECT pg_sleep(0.01)")
	S("SELECT pg_stat_reset_subscription_stats(NULL)")
	if got := S("SET timezone = 'America/New_York'; SELECT stats_reset > '" + reset1 + "'::timestamptz, stats_reset <= clock_timestamp() FROM pg_stat_subscription_stats"); got != "t|t" {
		t.Errorf("second reset newer than %q and not in the future = %q, want t|t", reset1, got)
	}
	moved("the retried apply", "SELECT 1")

	// Permissions, also through a wrapped session catalog in another
	// database.
	S("CREATE ROLE plain")
	denied := func(want string) {
		t.Helper()
		if _, stderr, _ := sub.PSQLExit("postgres", "SET ROLE plain; SELECT count(*) FROM "+view); !strings.Contains(stderr, "permission denied for "+want) {
			t.Errorf("stderr = %q, want permission denied for %s", stderr, want)
		}
	}
	denied("view " + view)
	S("GRANT pg_read_all_data TO plain")
	denied("function pg_show_replication_origin_status")
	S("CREATE DATABASE other")
	if got := sub.SafePSQL("other", "SET search_path = pg_catalog, public; SELECT count(*) FROM "+view); got != "1" {
		t.Errorf("a superuser in another database sees %q rows, want 1", got)
	}

	S("DROP SUBSCRIPTION s")
	if got := S("SELECT count(*) FROM " + view); got != "0" {
		t.Errorf("after DROP SUBSCRIPTION: %s rows, want 0", got)
	}
	if got := haveStats(); got != "f" {
		t.Errorf("after DROP SUBSCRIPTION: pg_stat_have_stats = %s, want f", got)
	}
}
