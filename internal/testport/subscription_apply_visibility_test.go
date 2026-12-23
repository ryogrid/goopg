package testport

import "testing"

// A replicated change clears the all-visible bit of its page (heap_delete,
// heap_update, heap_insert). Otherwise an index-only scan on the subscriber
// returns deleted rows, and VACUUM skips the page.
func TestSubscriptionApplyClearsAllVisible(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	for _, m := range []struct{ name, options, conf string }{
		{"simple", "streaming = off", ""},
		{"parallel", "streaming = parallel", "logical_decoding_work_mem = 64kB"},
		{"prepared", "streaming = off, two_phase = on", ""},
	} {
		t.Run(m.name, func(t *testing.T) {
			var conf []string
			if m.conf != "" {
				conf = []string{m.conf}
			}
			pub, sub := applyLockNodes(t, "CREATE TABLE t (a int PRIMARY KEY, b text); CREATE TABLE big (a int, b text)", m.options, conf...)
			pub.SafePSQL("postgres", "INSERT INTO t SELECT i, 'x' FROM generate_series(1, 2000) i")
			waitForSubCatchup(t, pub, "sub")
			sub.SafePSQL("postgres", "VACUUM t")
			if got := sub.SafePSQL("postgres", "SELECT relallvisible > 5 FROM pg_class WHERE relname = 't'"); got != "t" {
				t.Fatal("VACUUM set no all-visible bits")
			}
			tx := pub.BackgroundPSQL("postgres", true)
			tx.QuerySafe("BEGIN; DELETE FROM t WHERE a <= 500; UPDATE t SET a = a + 10000 WHERE a <= 1000; INSERT INTO big SELECT i, repeat('y', 200) FROM generate_series(1, 2000) i")
			if m.name == "prepared" {
				tx.QuerySafe("PREPARE TRANSACTION 'g'; COMMIT PREPARED 'g'")
			} else {
				tx.QuerySafe("COMMIT")
			}
			waitForSubCatchup(t, pub, "sub")
			const q = "SELECT count(*), sum(a) FROM t WHERE a > 0"
			want := pub.SafePSQL("postgres", "SET enable_indexonlyscan = off; SET enable_indexscan = off; "+q)
			if got := sub.SafePSQL("postgres", "SET enable_seqscan = off; SET enable_bitmapscan = off; "+q); got != want {
				t.Errorf("index-only scan on the subscriber: %s, want %s", got, want)
			}
			// VACUUM must look at the changed pages.
			sub.SafePSQL("postgres", "VACUUM t")
			if got := sub.SafePSQL("postgres", "SET enable_seqscan = off; SET enable_bitmapscan = off; "+q); got != want {
				t.Errorf("index-only scan after VACUUM: %s, want %s", got, want)
			}
			size := sub.SafePSQL("postgres", "SELECT pg_relation_size('t')")
			pub.SafePSQL("postgres", "INSERT INTO t SELECT i, 'x' FROM generate_series(1, 900) i")
			waitForSubCatchup(t, pub, "sub")
			if got := sub.SafePSQL("postgres", "SELECT pg_relation_size('t')"); got != size {
				t.Errorf("new rows did not go into the space that VACUUM freed: %s bytes, before %s", got, size)
			}
		})
	}
}
