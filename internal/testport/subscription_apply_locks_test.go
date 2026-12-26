package testport

import (
	"fmt"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// The logical replication workers lock the relations they change, as
// logicalrep_rel_open and LogicalRepSyncTableStart do, to the end of their
// transaction. See internal/executor/applyworker_locks.go.

func applyLockNodes(t *testing.T, ddl, options string, conf ...string) (pub, sub *tapnode.Node) {
	t.Helper()
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	pub, sub = tapnode.NewGoopg(t, repo, "publisher"), tapnode.NewGoopg(t, repo, "subscriber")
	for _, l := range append([]string{"wal_level = logical", "max_prepared_transactions = 10", "autovacuum = off"}, conf...) {
		pub.AppendConf(l)
		sub.AppendConf(l)
	}
	pub.Start()
	sub.Start()
	pub.SafePSQL("postgres", ddl)
	sub.SafePSQL("postgres", ddl)
	pub.SafePSQL("postgres", "CREATE PUBLICATION pub FOR ALL TABLES WITH (publish_via_partition_root = true)")
	sub.SafePSQL("postgres", "CREATE SUBSCRIPTION sub CONNECTION '"+pub.ConnStr()+"' PUBLICATION pub WITH ("+options+")")
	waitForSubCatchup(t, pub, "sub")
	if strings.Contains(options, "two_phase") && !sub.PollQueryUntil("postgres", "SELECT subtwophasestate FROM pg_subscription", "e") {
		t.Fatal("two_phase was not enabled")
	}
	return pub, sub
}

const (
	workerLocksQ = "SELECT string_agg(DISTINCT l.relation::regclass || ':' || l.mode, ',' ORDER BY l.relation::regclass || ':' || l.mode) FROM pg_locks l JOIN pg_stat_activity a ON a.pid = l.pid" +
		" WHERE a.backend_type LIKE 'logical replication%' AND l.locktype = 'relation' AND l.granted AND l.relation IN (SELECT oid FROM pg_class WHERE relkind IN ('r', 'p') AND relnamespace = 'public'::regnamespace)"
	workerWaitQ = "SELECT a.backend_type || '|' || a.wait_event_type || '|' || a.wait_event || '|' || a.datname FROM pg_stat_activity a JOIN pg_locks l ON a.pid = l.pid WHERE a.backend_type LIKE 'logical replication%' AND NOT l.granted"
)

func wantPoll(t *testing.T, n *tapnode.Node, q, want, what string) {
	t.Helper()
	if !n.PollQueryUntil("postgres", q, want) {
		t.Fatalf("%s: got %q, want %q", what, n.SafePSQL("postgres", q), want)
	}
}

// Each kind of worker holds its locks while its transaction is open, and none
// afterwards; a prepared transaction keeps them, over a restart too.
func TestSubscriptionApplyLocksHeld(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	const ddl = "CREATE TABLE t (a int PRIMARY KEY, b text); CREATE TABLE gate (a int PRIMARY KEY);" +
		"CREATE TABLE p (a int, b int) PARTITION BY RANGE (a); CREATE TABLE p1 PARTITION OF p FOR VALUES FROM (0) TO (100) PARTITION BY RANGE (b);" +
		"CREATE TABLE p11 PARTITION OF p1 FOR VALUES FROM (0) TO (100); CREATE TABLE p2 PARTITION OF p FOR VALUES FROM (100) TO (200)"
	const held = "gate:RowExclusiveLock,p11:RowExclusiveLock,p1:RowExclusiveLock,p:RowExclusiveLock,t:RowExclusiveLock"
	for _, m := range []struct {
		name, options, worker string
		conf                  []string
		prepared              bool
	}{
		{"simple", "streaming = off", "logical replication apply worker", nil, false},
		{"streamed", "streaming = on", "logical replication apply worker", []string{"logical_decoding_work_mem = 64kB"}, false},
		{"parallel", "streaming = parallel", "logical replication parallel worker", []string{"logical_decoding_work_mem = 64kB"}, false},
		{"prepared", "streaming = off, two_phase = on", "logical replication apply worker", nil, true},
	} {
		t.Run(m.name, func(t *testing.T) {
			pub, sub := applyLockNodes(t, ddl, m.options, m.conf...)
			gate := sub.BackgroundPSQL("postgres", true)
			gate.QuerySafe("BEGIN; INSERT INTO gate VALUES (1)")
			tx := pub.BackgroundPSQL("postgres", true)
			tx.QuerySafe("BEGIN; INSERT INTO t VALUES (1, 'x'); INSERT INTO p VALUES (5, 5); INSERT INTO gate VALUES (1); INSERT INTO t SELECT i, repeat('y', 200) FROM generate_series(2, 3000) i")
			if m.name == "simple" || m.name == "streamed" {
				tx.QuerySafe("COMMIT")
			} else if m.prepared {
				tx.QuerySafe("PREPARE TRANSACTION 'g'")
			}
			wantPoll(t, sub, "SELECT backend_type || '|' || wait_event_type || '|' || wait_event FROM pg_stat_activity WHERE backend_type LIKE 'logical replication%' AND wait_event_type = 'Lock'",
				m.worker+"|Lock|transactionid", "the worker's wait for the row")
			wantPoll(t, sub, workerLocksQ, held, "locks of the open transaction")
			for _, rel := range []string{"t", "p", "p11"} {
				if _, err := sub.PSQL("postgres", "BEGIN; LOCK TABLE "+rel+" IN SHARE MODE NOWAIT"); err == nil {
					t.Errorf("LOCK %s succeeded during the apply", rel)
				}
			}
			gate.QuerySafe("ROLLBACK")
			if m.name == "parallel" {
				tx.QuerySafe("COMMIT")
			}
			if m.prepared {
				wantPoll(t, sub, "SELECT count(*) FROM pg_prepared_xacts", "1", "prepared transaction")
				for _, when := range []string{"after PREPARE", "after a crash"} {
					q := "SELECT count(*) FROM pg_locks WHERE locktype = 'relation' AND granted AND mode = 'RowExclusiveLock' AND relation IN ('t'::regclass, 'gate'::regclass, 'p'::regclass, 'p1'::regclass, 'p11'::regclass)"
					if got := sub.SafePSQL("postgres", q); got != "5" {
						t.Errorf("%s: %s locks, want 5", when, got)
					}
					if _, err := sub.PSQL("postgres", "BEGIN; LOCK TABLE t IN SHARE MODE NOWAIT"); err == nil {
						t.Errorf("%s: LOCK succeeded", when)
					}
					if when == "after PREPARE" {
						sub.Crash()
						sub.Start()
					}
				}
				tx.QuerySafe("COMMIT PREPARED 'g'")
			}
			waitForSubCatchup(t, pub, "sub")
			if got := sub.SafePSQL("postgres", "SELECT (SELECT count(*) FROM t), (SELECT count(*) FROM p11)"); got != "3000|1" {
				t.Errorf("rows = %s, want 3000|1", got)
			}
			if got := sub.SafePSQL("postgres", "BEGIN; LOCK TABLE t, p, gate IN ACCESS EXCLUSIVE MODE NOWAIT; COMMIT; SELECT 'free'"); got != "free" {
				t.Errorf("locks stay after the commit: %q", got)
			}
		})
	}
}

// waitWhileApplying waits until the subscriber has applied all WAL. How fast it
// does depends on the host, so only a stop of the progress is a failure.
func waitWhileApplying(t *testing.T, pub, sub *tapnode.Node) {
	t.Helper()
	const stalled = 90 * time.Second
	target := pub.SafePSQL("postgres", "SELECT pg_current_wal_lsn()")
	last, start, moved, shown := "", time.Now(), time.Now(), time.Now()
	for {
		// No row while the worker restarts.
		got := pub.SafePSQL("postgres", "SELECT replay_lsn >= '"+target+"', replay_lsn FROM pg_stat_replication WHERE application_name = 'sub' AND replay_lsn IS NOT NULL")
		if strings.HasPrefix(got, "t|") {
			t.Logf("caught up after %v", time.Since(start).Round(time.Second))
			return
		}
		if got != "" && got != last {
			last, moved = got, time.Now()
		}
		if time.Since(shown) > 20*time.Second {
			t.Logf("%v: replayed %s of %s", time.Since(start).Round(time.Second), got, target)
			shown = time.Now()
		}
		if time.Since(moved) > stalled {
			t.Fatalf("no progress for %v at %q, target %s; workers: %s; locks: %s", stalled, last, target,
				sub.SafePSQL("postgres", "SELECT backend_type, state, wait_event_type, wait_event FROM pg_stat_activity WHERE backend_type LIKE 'logical replication%'"),
				sub.SafePSQL("postgres", "SELECT pid, relation::regclass, locktype, mode, granted FROM pg_locks"))
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// A worker that waits for a lock shows it, can be stopped, obeys lock_timeout,
// and sees a table as it is after the wait.
func TestSubscriptionApplyLockWait(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	const waiting = "logical replication apply worker|Lock|relation|postgres"
	pub, sub := applyLockNodes(t, "CREATE TABLE t (a int PRIMARY KEY, b text); INSERT INTO t VALUES (-1, 'old'); CREATE TABLE other (a int)", "copy_data = false")

	holder := sub.BackgroundPSQL("postgres", true)
	holder.QuerySafe("BEGIN; LOCK TABLE t IN ACCESS EXCLUSIVE MODE")
	pub.SafePSQL("postgres", "INSERT INTO t VALUES (1, 'x')")
	wantPoll(t, sub, workerWaitQ, waiting, "wait of an INSERT")
	at := sub.LogSize()
	start := time.Now()
	sub.SafePSQL("postgres", "ALTER SUBSCRIPTION sub DISABLE")
	wantPoll(t, sub, "SELECT count(*) FROM pg_stat_activity WHERE backend_type LIKE 'logical replication%'", "0", "worker after DISABLE")
	if d := time.Since(start); d > 20*time.Second {
		t.Errorf("DISABLE took %v while the worker waited", d)
	}
	if !strings.Contains(sub.LogFrom(at), "terminating logical replication worker due to administrator command") {
		t.Error("the stopped worker logged nothing")
	}
	// The definition changes under the lock that the worker waits for.
	sub.SafePSQL("postgres", "ALTER SUBSCRIPTION sub ENABLE")
	wantPoll(t, sub, workerWaitQ, waiting, "wait after ENABLE")
	holder.QuerySafe("ALTER TABLE t ADD COLUMN c int DEFAULT 7; ALTER TABLE t ALTER COLUMN a TYPE bigint; COMMIT")
	waitForSubCatchup(t, pub, "sub")
	if got := sub.SafePSQL("postgres", "SELECT a, b, c FROM t WHERE a = 1"); got != "1|x|7" {
		t.Errorf("row applied after the wait = %q, want 1|x|7", got)
	}

	// TRUNCATE waits for a reader, and removes what was committed meanwhile.
	holder.QuerySafe("BEGIN; INSERT INTO t VALUES (50, 'local')")
	pub.SafePSQL("postgres", "TRUNCATE t")
	wantPoll(t, sub, workerWaitQ, waiting, "wait of a TRUNCATE")
	holder.QuerySafe("COMMIT")
	waitForSubCatchup(t, pub, "sub")
	if got := sub.SafePSQL("postgres", "SELECT count(*) FROM t"); got != "0" {
		t.Errorf("%s rows after the replicated TRUNCATE, want 0", got)
	}

	at = sub.LogSize()
	sub.AppendConf("lock_timeout = '300ms'")
	sub.Reload()
	holder.QuerySafe("SET lock_timeout = 0; BEGIN; LOCK TABLE t IN ACCESS EXCLUSIVE MODE")
	pub.SafePSQL("postgres", "INSERT INTO t VALUES (2, 'y')")
	for deadline := time.Now().Add(60 * time.Second); !strings.Contains(sub.LogFrom(at), "canceling statement due to lock timeout"); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("lock_timeout did not end the worker's wait")
		}
	}
	holder.QuerySafe("COMMIT")
	waitForSubCatchup(t, pub, "sub")
	if got := sub.SafePSQL("postgres", "SELECT a FROM t"); got != "2" {
		t.Errorf("rows after the lock timeout = %q, want 2", got)
	}

	sub.AppendConf("lock_timeout = 0")
	sub.Reload()
	holder.QuerySafe("BEGIN; LOCK TABLE t IN ACCESS EXCLUSIVE MODE")
	pub.SafePSQL("postgres", "INSERT INTO t VALUES (3, 'z')")
	wantPoll(t, sub, workerWaitQ, waiting, "wait before DROP SUBSCRIPTION")
	start = time.Now()
	sub.SafePSQL("postgres", "DROP SUBSCRIPTION sub")
	if d := time.Since(start); d > 20*time.Second {
		t.Errorf("DROP SUBSCRIPTION took %v while the worker waited", d)
	}
	holder.QuerySafe("COMMIT")
	if got := sub.SafePSQL("postgres", "SELECT (SELECT string_agg(a::text, ',') FROM t), (SELECT count(*) FROM pg_stat_activity WHERE backend_type LIKE 'logical replication%')"); got != "2|0" {
		t.Errorf("rows|workers after DROP SUBSCRIPTION = %s, want 2|0", got)
	}
}

// A session waits for the worker's relation lock, and the worker for the
// session's row lock: PostgreSQL's deadlock detector ends one of them.
func TestSubscriptionApplyLockDeadlock(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	for _, first := range []string{"worker", "session"} {
		t.Run(first+"-waits-first", func(t *testing.T) {
			pub, sub := applyLockNodes(t, "CREATE TABLE t (a int PRIMARY KEY); CREATE TABLE gate (a int PRIMARY KEY); CREATE TABLE g0 (a int PRIMARY KEY)", "streaming = off")
			at := sub.LogSize()
			s := sub.BackgroundPSQL("postgres", false)
			s.QuerySafe("BEGIN; INSERT INTO gate VALUES (1)")
			if first == "worker" {
				pub.SafePSQL("postgres", "BEGIN; INSERT INTO t VALUES (1); INSERT INTO gate VALUES (1); COMMIT")
				wantPoll(t, sub, "SELECT count(*) FROM pg_stat_activity WHERE backend_type LIKE 'logical replication%' AND wait_event = 'transactionid'", "1", "wait of the worker")
				s.Send("LOCK TABLE t IN ACCESS EXCLUSIVE MODE;\n")
			} else {
				g := sub.BackgroundPSQL("postgres", true)
				g.QuerySafe("BEGIN; INSERT INTO g0 VALUES (1)")
				pub.SafePSQL("postgres", "BEGIN; INSERT INTO t VALUES (1); INSERT INTO g0 VALUES (1); INSERT INTO gate VALUES (1); COMMIT")
				wantPoll(t, sub, "SELECT count(*) FROM pg_stat_activity WHERE backend_type LIKE 'logical replication%' AND wait_event = 'transactionid'", "1", "wait of the worker")
				s.Send("LOCK TABLE t IN ACCESS EXCLUSIVE MODE;\n")
				wantPoll(t, sub, "SELECT count(*) FROM pg_locks WHERE relation = 't'::regclass AND NOT granted", "1", "wait of the session")
				g.QuerySafe("ROLLBACK")
			}
			found := regexp.MustCompile("deadlock detected")
			for deadline := time.Now().Add(30 * time.Second); !found.MatchString(sub.LogFrom(at)) && !found.MatchString(s.Stderr()); time.Sleep(100 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("the deadlock was not detected")
				}
			}
			s.Query("ROLLBACK")
			waitForSubCatchup(t, pub, "sub")
			if got := sub.SafePSQL("postgres", "SELECT (SELECT count(*) FROM t), (SELECT count(*) FROM gate)"); got != "1|1" {
				t.Errorf("rows = %s, want 1|1", got)
			}
		})
	}
}

// The statement that starts the initial copy does not wait for a lock on the
// table, which its own transaction can have. The copy comes when the lock is
// free.
func TestSubscriptionTableSyncLock(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	pub, sub := applyLockNodes(t, "CREATE TABLE other (a int)", "copy_data = true", "wal_retrieve_retry_interval = '500ms'")
	pub.SafePSQL("postgres", "CREATE TABLE t (a int, b int); INSERT INTO t SELECT i, i FROM generate_series(1, 1000) i")
	sub.SafePSQL("postgres", "CREATE TABLE t (a int)")
	// The apply worker also locks t to see that it is not to be applied.
	waitForSubCatchup(t, pub, "sub")
	at := sub.LogSize()
	holder := sub.BackgroundPSQL("postgres", true)
	holder.QuerySafe("BEGIN; LOCK TABLE t IN SHARE MODE")
	sub.SafePSQL("postgres", "SET statement_timeout = '60s'; ALTER SUBSCRIPTION sub REFRESH PUBLICATION")
	wantPoll(t, sub, workerWaitQ, "logical replication tablesync worker|Lock|relation|postgres", "wait of the table synchronization")
	// The other tables go on.
	pub.SafePSQL("postgres", "INSERT INTO other VALUES (1)")
	wantPoll(t, sub, "SELECT count(*) FROM other", "1", "another table during the wait")
	if got := sub.SafePSQL("postgres", "SELECT count(*) FROM t"); got != "0" {
		t.Errorf("%s rows were copied into a locked table", got)
	}
	if log := sub.LogFrom(at); strings.Contains(log, "level=ERROR") || strings.Contains(log, "ERROR:") {
		t.Errorf("the wait was logged as an error")
	}
	holder.QuerySafe("ALTER TABLE t ADD COLUMN b int; COMMIT")
	wantPoll(t, sub, "SELECT count(*) || '|' || coalesce(sum(b), 0) FROM t", "1000|500500", "copy after the wait")
	pub.SafePSQL("postgres", "INSERT INTO t VALUES (1001, 0)")
	wantPoll(t, sub, "SELECT count(*) FROM t", "1001", "changes after the copy")
}

// Replication while the subscriber runs VACUUM, TRUNCATE and ALTER TABLE on the
// same tables.
//
//   - q grows and shrinks at its end, so VACUUM truncates pages that the worker
//     is about to write to; pq is the same as a partition;
//   - r gets new files all the time;
//   - u1 and u2 get the same rows, and the subscriber truncates both at once, so
//     they must stay equal.
func TestSubscriptionApplyLocksUnderLoad(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	const ddl = "CREATE TABLE q (a int, n int, b text, PRIMARY KEY (a, n)); CREATE TABLE r (a int PRIMARY KEY, b text);" +
		"CREATE TABLE p (a int, n int, b text, PRIMARY KEY (a, n)) PARTITION BY RANGE (a); CREATE TABLE pq PARTITION OF p FOR VALUES FROM (0) TO (100000000);" +
		"CREATE TABLE u1 (a int); CREATE TABLE u2 (a int); CREATE TABLE tr (a int, n int, b text)"
	for _, m := range []struct{ name, options, conf string }{
		{"simple", "streaming = off", ""},
		{"parallel", "streaming = parallel", "logical_decoding_work_mem = 64kB"},
		{"prepared", "streaming = off, two_phase = on", ""},
	} {
		t.Run(m.name, func(t *testing.T) {
			var conf []string
			if m.conf != "" {
				conf = append(conf, m.conf)
			}
			pub, sub := applyLockNodes(t, ddl, m.options, conf...)
			stop := make(chan struct{})
			var load sync.WaitGroup
			for _, stmts := range []string{
				"VACUUM q; VACUUM pq; VACUUM tr",
				"ALTER TABLE r ALTER COLUMN b TYPE varchar; ALTER TABLE r ALTER COLUMN b TYPE text; VACUUM FULL r",
				"BEGIN; LOCK TABLE u1, u2 IN ACCESS EXCLUSIVE MODE; TRUNCATE u1, u2; COMMIT",
			} {
				load.Add(1)
				go func() {
					defer load.Done()
					for {
						select {
						case <-stop:
							return
						default:
						}
						// A deadlock with the worker ends the statement, as in PG.
						if out, err := sub.PSQL("postgres", stmts); err != nil && !strings.Contains(err.Error()+out, "deadlock") {
							t.Errorf("%s: %v %s", stmts, err, out)
							return
						}
					}
				}()
			}
			const pad = "repeat('x', 500)"
			w := pub.BackgroundPSQL("postgres", true)
			i := 0
			for end := time.Now().Add(25 * time.Second); time.Now().Before(end); i++ {
				rows := "generate_series(1, 40) n"
				w.QuerySafe(fmt.Sprintf("BEGIN; INSERT INTO q SELECT %d, n, %s FROM %s; INSERT INTO p SELECT %d, n, %s FROM %s; INSERT INTO r VALUES (%d, 'a');"+
					"INSERT INTO u1 VALUES (%d); INSERT INTO tr SELECT %d, n, %s FROM %s; UPDATE r SET b = 'b' WHERE a = %d; INSERT INTO u2 VALUES (%d)",
					i, pad, rows, i, pad, rows, i, i, i, pad, rows, i-1, i))
				if m.name == "prepared" {
					w.QuerySafe("PREPARE TRANSACTION 'g'; COMMIT PREPARED 'g'")
				} else {
					w.QuerySafe("COMMIT")
				}
				if i%2 == 1 { // all but the newest rows go, the last pages are empty
					w.QuerySafe(fmt.Sprintf("DELETE FROM q WHERE a < %d OR n > 1; DELETE FROM p WHERE a < %d OR n > 1", i-20, i-20))
				}
				if i%7 == 0 {
					w.QuerySafe("TRUNCATE tr")
				}
			}
			t.Logf("%d rounds", i)
			waitWhileApplying(t, pub, sub)
			close(stop)
			load.Wait()
			for _, tbl := range []string{"q", "p", "r", "tr"} {
				q := "SELECT count(*), coalesce(sum(a), 0), coalesce(sum(length(b)), 0) FROM " + tbl
				if got, want := sub.SafePSQL("postgres", q), pub.SafePSQL("postgres", q); got != want {
					t.Errorf("%s: subscriber has %s, publisher %s", tbl, got, want)
				}
			}
			if got := sub.SafePSQL("postgres", "SELECT (SELECT count(*) FROM (SELECT a FROM u1 EXCEPT ALL SELECT a FROM u2) x), (SELECT count(*) FROM (SELECT a FROM u2 EXCEPT ALL SELECT a FROM u1) x)"); got != "0|0" {
				t.Errorf("u1 and u2 differ by %s rows", got)
			}
			if got := sub.SafePSQL("postgres", "SET enable_seqscan = off; SELECT count(*) FROM r a WHERE EXISTS (SELECT FROM r b WHERE b.a = a.a AND b.a >= 0)"); got != pub.SafePSQL("postgres", "SELECT count(*) FROM r") {
				t.Errorf("r by its index: %s rows", got)
			}
		})
	}
}

// The apply worker waits for the transactions that are changing its rows, and
// then looks for the row again. It wrote over their xmax, and the subscriber had
// both versions, in spite of the primary key. The results are PostgreSQL's.
func TestSubscriptionApplyWaitsForRows(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	for _, m := range []struct{ name, ddl string }{
		{"index", "CREATE TABLE t (a int PRIMARY KEY, n int, b text)"},
		{"heap", "CREATE TABLE t (a int, n int, b text); ALTER TABLE t REPLICA IDENTITY FULL"},
		{"partition", "CREATE TABLE t (a int PRIMARY KEY, n int, b text) PARTITION BY RANGE (a); CREATE TABLE t1 PARTITION OF t FOR VALUES FROM (0) TO (100)"},
	} {
		t.Run(m.name, func(t *testing.T) {
			pub, sub := applyLockNodes(t, m.ddl, "copy_data = false")
			pub.SafePSQL("postgres", "INSERT INTO t SELECT i, 0, 'old' FROM generate_series(1, 6) i")
			waitForSubCatchup(t, pub, "sub")
			local := sub.BackgroundPSQL("postgres", true)
			local.QuerySafe("BEGIN; UPDATE t SET b = 'local' WHERE a IN (1, 2, 3); DELETE FROM t WHERE a = 4; SELECT * FROM t WHERE a = 6 FOR UPDATE; INSERT INTO t VALUES (7, 0, 'old')")
			pub.SafePSQL("postgres", "BEGIN; UPDATE t SET n = 1 WHERE a IN (1, 2); DELETE FROM t WHERE a = 3; UPDATE t SET n = 1 WHERE a >= 4; COMMIT")
			wantPoll(t, sub, "SELECT wait_event_type || '|' || wait_event FROM pg_stat_activity WHERE backend_type LIKE 'logical replication%' AND wait_event_type = 'Lock'", "Lock|transactionid", "the wait for the row")
			local.QuerySafe("COMMIT")
			waitForSubCatchup(t, pub, "sub")
			want := "1:1 2:1 5:1 6:1 7:0"
			if m.name == "heap" { // the changed rows are not found any more
				want = "1:0 2:0 3:0 5:1 6:1 7:0"
			}
			const q = "SELECT string_agg(a || ':' || n, ' ' ORDER BY a, n) FROM t"
			for _, set := range []string{"", "SET enable_seqscan = off; "} {
				if got := sub.SafePSQL("postgres", set+q); got != want {
					t.Errorf("%srows = %s, want %s", set, got, want)
				}
			}
			// Row 8 is still being inserted when its update arrives.
			local.QuerySafe("BEGIN; INSERT INTO t VALUES (8, 0, 'old')")
			pub.SafePSQL("postgres", "ALTER PUBLICATION pub SET (publish = 'update'); INSERT INTO t VALUES (8, 0, 'old'); UPDATE t SET n = 2 WHERE a = 8")
			wantPoll(t, sub, "SELECT count(*) FROM pg_stat_activity WHERE backend_type LIKE 'logical replication%' AND wait_event = 'transactionid'", "1", "the wait for the inserter")
			local.QuerySafe("COMMIT")
			waitForSubCatchup(t, pub, "sub")
			if got := sub.SafePSQL("postgres", "SELECT n FROM t WHERE a = 8"); got != "2" {
				t.Errorf("row 8: n = %s, want 2", got)
			}
		})
	}
}

// The rows are found, also through the indexes, after updates that made no index
// entries (HOT) and others, and after several changes by one transaction.
func TestSubscriptionApplyHotUpdates(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	pub, sub := applyLockNodes(t, "CREATE TABLE t (a int PRIMARY KEY, n int, d date, b text); CREATE INDEX ON t (d) WHERE n < 100", "copy_data = false")
	pub.SafePSQL("postgres", "INSERT INTO t VALUES (1, 0, '2020-01-01', 'x'), (2, 0, '2020-01-02', 'x')")
	for i := 0; i < 10; i++ {
		pub.SafePSQL("postgres", "UPDATE t SET b = b || 'y' WHERE a = 1")
	}
	waitForSubCatchup(t, pub, "sub")
	if got := sub.SafePSQL("postgres", "SELECT ctid, b FROM t WHERE a = 1"); got != "(0,12)|xyyyyyyyyyy" {
		t.Errorf("row 1 = %s", got)
	}
	pub.SafePSQL("postgres", "BEGIN; INSERT INTO t VALUES (3, 0, '2020-01-03', 'x'); UPDATE t SET b = 'z' WHERE a = 3; UPDATE t SET d = '2021-01-01' WHERE a = 3; UPDATE t SET n = 100 WHERE a = 2; UPDATE t SET a = 4 WHERE a = 3; DELETE FROM t WHERE a = 1; INSERT INTO t VALUES (1, 5, '2022-01-01', 'new'); COMMIT")
	waitForSubCatchup(t, pub, "sub")
	for _, q := range []string{
		"SELECT string_agg(t::text, ' ' ORDER BY a) FROM t",
		"SET enable_seqscan = off; SET enable_bitmapscan = off; SELECT string_agg(a::text, ' ' ORDER BY d) FROM t WHERE d > '2019-01-01' AND n < 100",
		"SET enable_seqscan = off; SELECT string_agg(a::text, ' ' ORDER BY a) FROM t WHERE a > 0",
	} {
		if got, want := sub.SafePSQL("postgres", q), pub.SafePSQL("postgres", q); got != want {
			t.Errorf("%s\n got %s\nwant %s", q, got, want)
		}
	}
}
