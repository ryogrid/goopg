package testport

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/cluster"
)

// interruptedWait is one statement that waits for the open transaction of
// another session and is interrupted there. {T} is the case's own table
// (k int primary key, v text) with the row (1,'a').
type interruptedWait struct {
	name   string
	setup  string // committed before
	holder string // what the other session has done, uncommitted
	commit bool   // how the other session ends, after the interruption
	how    string // lock_timeout, statement_timeout or cancel
	begin  string // the waiting session's BEGIN, if it opens a block
	stmt   string
	want   string // the rows afterwards
}

// runInterruptedWait checks that the statement fails with PostgreSQL's message
// while the other transaction is still open, and that it has left nothing.
func runInterruptedWait(t *testing.T, db *sql.DB, tc interruptedWait, tbl string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	sub := func(s string) string { return strings.ReplaceAll(s, "{T}", tbl) }
	exec := func(c *sql.Conn, s string) {
		t.Helper()
		if _, err := c.ExecContext(ctx, sub(s)); err != nil {
			t.Fatalf("%s: %v", sub(s), err)
		}
	}
	conn := func() *sql.Conn {
		t.Helper()
		c, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	holder, waiter := conn(), conn()
	defer holder.Close()
	defer waiter.Close()
	exec(holder, "CREATE TABLE {T} (k int PRIMARY KEY, v text)")
	exec(holder, "INSERT INTO {T} VALUES (1, 'a')")
	if tc.setup != "" {
		exec(holder, tc.setup)
	}
	exec(holder, "BEGIN")
	exec(holder, tc.holder)

	var pid int
	if err := waiter.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
		t.Fatal(err)
	}
	want := "canceling statement due to user request"
	switch tc.how {
	case "lock_timeout":
		exec(waiter, "SET lock_timeout = '300ms'")
		want = "canceling statement due to lock timeout"
	case "statement_timeout":
		want = "canceling statement due to statement timeout"
	}
	if tc.begin != "" {
		exec(waiter, tc.begin)
	}
	if tc.how == "statement_timeout" {
		exec(waiter, "SET statement_timeout = '300ms'")
	}
	done := make(chan error, 1)
	go func() {
		_, err := waiter.ExecContext(ctx, sub(tc.stmt))
		done <- err
	}()
	if tc.how == "cancel" {
		for waiting := false; !waiting; {
			if err := db.QueryRowContext(ctx, "SELECT coalesce(wait_event_type = 'Lock', false) FROM pg_stat_activity WHERE pid = $1", pid).Scan(&waiting); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				t.Fatalf("the statement did not wait: %v", err)
			case <-time.After(20 * time.Millisecond):
			}
		}
		if _, err := db.ExecContext(ctx, "SELECT pg_cancel_backend($1)", pid); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("error = %v, want %q", err, want)
		}
	case <-time.After(10 * time.Second):
		t.Errorf("still waiting 10 s after the interruption")
	}
	if tc.commit {
		exec(holder, "COMMIT")
	} else {
		exec(holder, "ROLLBACK")
	}
	if tc.begin != "" {
		_, _ = waiter.ExecContext(ctx, "COMMIT")
	}
	exec(waiter, "RESET ALL") // the connection goes back to the pool
	var got string
	if err := db.QueryRowContext(ctx, sub("SELECT coalesce(string_agg(k || v, ' ' ORDER BY k, v), '') FROM {T}")).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != tc.want {
		t.Errorf("rows afterwards = %q, want %q", got, tc.want)
	}
}

func runInterruptedWaits(t *testing.T, cases []interruptedWait) {
	c := newCluster(t, "interrupted_lock_wait")
	mustInitStart(t, c)
	defer func() { _ = c.Stop(cluster.ShutdownImmediate) }()
	db, err := sql.Open("postgres", buildDSN(t, c))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	t.Run("group", func(t *testing.T) {
		for i, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				runInterruptedWait(t, db, tc, fmt.Sprintf("iw%d", i))
			})
		}
	})
}

// TestPort_InterruptedUpsertWait: an INSERT ... ON CONFLICT interrupted while
// it waits for the holder of the key stored a second row with that key.
func TestPort_InterruptedUpsertWait(t *testing.T) {
	var cases []interruptedWait
	for _, h := range []struct{ name, sql, committed string }{
		{"updated", "UPDATE {T} SET v = 'b' WHERE k = 1", "1b"},
		{"deleted", "DELETE FROM {T} WHERE k = 1", ""},
		{"inserted", "DELETE FROM {T}; INSERT INTO {T} VALUES (1, 'c')", "1c"},
		{"moved", "UPDATE {T} SET k = 2 WHERE k = 1", "2a"},
	} {
		for _, a := range []struct{ name, sql string }{
			{"nothing", "DO NOTHING"},
			{"update", "DO UPDATE SET v = {T}.v || '+'"},
		} {
			for _, how := range []string{"lock_timeout", "statement_timeout", "cancel"} {
				for _, commit := range []bool{true, false} {
					want := "1a"
					if commit {
						want = h.committed
					}
					cases = append(cases, interruptedWait{
						name:   fmt.Sprintf("%s/%s/%s/commit=%v", h.name, a.name, how, commit),
						holder: h.sql, commit: commit, how: how,
						stmt: "INSERT INTO {T} VALUES (1, 'new') ON CONFLICT (k) " + a.sql, want: want,
					})
				}
			}
		}
	}
	cases = append(cases, interruptedWait{
		name: "repeatable_read", holder: "UPDATE {T} SET v = 'b' WHERE k = 1", commit: true, how: "lock_timeout",
		begin: "BEGIN ISOLATION LEVEL REPEATABLE READ",
		stmt:  "INSERT INTO {T} VALUES (1, 'new') ON CONFLICT (k) DO NOTHING", want: "1b",
	})
	runInterruptedWaits(t, cases)
}

// TestPort_InterruptedLockWait: a cancelled wait counted as the end of the
// other transaction, so the statement changed or returned the row, or reported
// another error, while that transaction was still open.
func TestPort_InterruptedLockWait(t *testing.T) {
	const upd = "UPDATE {T} SET v = 'b' WHERE k = 1"
	const kid = "INSERT INTO {T} VALUES (3, 'x'); CREATE TABLE {T}_c (k int REFERENCES {T})"
	var cases []interruptedWait
	for _, s := range []struct{ name, setup, holder, sql, committed, rolledBack string }{
		{"update", "", upd, "UPDATE {T} SET v = 'U' WHERE k = 1", "1b", "1a"},
		{"update_seq", "", upd, "UPDATE {T} SET v = 'U' WHERE v = 'a'", "1b", "1a"},
		{"update_key", "", upd, "UPDATE {T} SET k = 4 WHERE k = 1", "1b", "1a"},
		{"update_from", "", upd, "UPDATE {T} SET v = 'U' FROM (VALUES (1)) s(x) WHERE s.x = k", "1b", "1a"},
		{"delete", "", upd, "DELETE FROM {T} WHERE k = 1", "1b", "1a"},
		{"delete_using", "", upd, "DELETE FROM {T} USING (VALUES (1)) s(x) WHERE s.x = k", "1b", "1a"},
		{"merge_update", "", upd, "MERGE INTO {T} USING (VALUES (1)) s(x) ON k = s.x WHEN MATCHED THEN UPDATE SET v = 'M'", "1b", "1a"},
		{"merge_delete", "", upd, "MERGE INTO {T} USING (VALUES (1)) s(x) ON k = s.x WHEN MATCHED THEN DELETE", "1b", "1a"},
		{"for_update", "", upd, "SELECT * FROM {T} WHERE k = 1 FOR UPDATE", "1b", "1a"},
		{"for_share", "", upd, "SELECT * FROM {T} WHERE k = 1 FOR SHARE", "1b", "1a"},
		{"for_no_key_update", "", upd, "SELECT * FROM {T} WHERE k = 1 FOR NO KEY UPDATE", "1b", "1a"},
		{"for_key_share", "", "DELETE FROM {T}", "SELECT * FROM {T} WHERE k = 1 FOR KEY SHARE", "", "1a"},
		{"for_key_share_moved", "", "UPDATE {T} SET k = 2", "SELECT * FROM {T} WHERE k = 1 FOR KEY SHARE", "2a", "1a"},
		{"for_update_locked", "", "SELECT * FROM {T} FOR SHARE", "SELECT * FROM {T} WHERE k = 1 FOR UPDATE", "1a", "1a"},
		{"update_locked", "", "SELECT * FROM {T} FOR SHARE", "UPDATE {T} SET v = 'U' WHERE k = 1", "1a", "1a"},
		{"insert_updated", "", upd, "INSERT INTO {T} VALUES (1, 'n')", "1b", "1a"},
		{"insert_deleted", "", "DELETE FROM {T}", "INSERT INTO {T} VALUES (1, 'n')", "", "1a"},
		{"insert_inserted", "", "INSERT INTO {T} VALUES (2, 'h')", "INSERT INTO {T} VALUES (2, 'n')", "1a 2h", "1a"},
		{"fk_child", kid, "DELETE FROM {T} WHERE k = 1", "INSERT INTO {T}_c VALUES (1)", "3x", "1a 3x"},
		{"fk_parent", kid, "INSERT INTO {T}_c VALUES (1)", "DELETE FROM {T} WHERE k = 1", "1a 3x", "1a 3x"},
	} {
		for _, how := range []string{"lock_timeout", "statement_timeout", "cancel"} {
			for _, commit := range []bool{true, false} {
				want := s.rolledBack
				if commit {
					want = s.committed
				}
				cases = append(cases, interruptedWait{
					name:  fmt.Sprintf("%s/%s/commit=%v", s.name, how, commit),
					setup: s.setup, holder: s.holder, commit: commit, how: how, stmt: s.sql, want: want,
				})
			}
		}
	}
	// EXECUTE locks the tables of its plan before the statement itself starts.
	for _, how := range []string{"lock_timeout", "statement_timeout", "cancel"} {
		cases = append(cases, interruptedWait{
			name: "execute/" + how, holder: "LOCK TABLE {T}", how: how, begin: "PREPARE p_{T} AS SELECT * FROM {T}; BEGIN",
			stmt: "EXECUTE p_{T}", want: "1a",
		})
	}
	runInterruptedWaits(t, cases)
}

// TestPort_InsertWaitsForDeleter: an INSERT of a key whose row another open
// transaction deletes or changes waits for the outcome; it failed at once.
func TestPort_InsertWaitsForDeleter(t *testing.T) {
	c := newCluster(t, "insert_waits_for_deleter")
	mustInitStart(t, c)
	defer func() { _ = c.Stop(cluster.ShutdownImmediate) }()
	db, err := sql.Open("postgres", buildDSN(t, c))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const dup = "duplicate key value"
	n := 0
	for _, iso := range []string{"READ COMMITTED", "REPEATABLE READ", "SERIALIZABLE"} {
		for _, tc := range []struct{ holder, end, err, rows string }{
			{"DELETE FROM {T} WHERE k = 1", "COMMIT", "", "1n"},
			{"DELETE FROM {T} WHERE k = 1", "ROLLBACK", dup, "1a"},
			{"UPDATE {T} SET k = 5 WHERE k = 1", "COMMIT", "", "1n 5a"},
			{"UPDATE {T} SET k = 5 WHERE k = 1", "ROLLBACK", dup, "1a"},
			{"UPDATE {T} SET v = 'b' WHERE k = 1", "COMMIT", dup, "1b"},
			{"DELETE FROM {T} WHERE k = 1; INSERT INTO {T} VALUES (1, 'c')", "COMMIT", dup, "1c"},
		} {
			n++
			tbl := fmt.Sprintf("iwd%d", n)
			t.Run(iso+"/"+tc.holder+"/"+tc.end, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
				defer cancel()
				sub := func(s string) string { return strings.ReplaceAll(s, "{T}", tbl) }
				holder, err := db.Conn(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer holder.Close()
				for _, s := range []string{"CREATE TABLE {T} (k int PRIMARY KEY, v text)", "INSERT INTO {T} VALUES (1, 'a')", "BEGIN", tc.holder} {
					if _, err := holder.ExecContext(ctx, sub(s)); err != nil {
						t.Fatal(err)
					}
				}
				waiter, err := db.Conn(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer waiter.Close()
				done := make(chan error, 1)
				go func() {
					_, err := waiter.ExecContext(ctx, sub("BEGIN ISOLATION LEVEL "+iso+"; INSERT INTO {T} VALUES (1, 'n'); COMMIT"))
					done <- err
				}()
				select {
				case err := <-done:
					t.Fatalf("did not wait: %v", err)
				case <-time.After(200 * time.Millisecond):
				}
				if _, err := holder.ExecContext(ctx, tc.end); err != nil {
					t.Fatal(err)
				}
				err = <-done
				_, _ = waiter.ExecContext(ctx, "ROLLBACK")
				if (tc.err == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), tc.err) {
					t.Errorf("error = %v, want %q", err, tc.err)
				}
				var got string
				if err := holder.QueryRowContext(ctx, sub("SELECT string_agg(k || v, ' ' ORDER BY k) FROM {T}")).Scan(&got); err != nil {
					t.Fatal(err)
				}
				if got != tc.rows {
					t.Errorf("rows = %q, want %q", got, tc.rows)
				}
			})
		}
	}
}
