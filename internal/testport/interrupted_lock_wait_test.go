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
// another session and is interrupted there. TT is the case's own table
// (k int primary key, v text) with the row (1,'a').
type interruptedWait struct {
	name   string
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
	sub := func(s string) string { return strings.ReplaceAll(s, "TT", tbl) }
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
	exec(holder, "CREATE TABLE TT (k int PRIMARY KEY, v text)")
	exec(holder, "INSERT INTO TT VALUES (1, 'a')")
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
	if err := db.QueryRowContext(ctx, sub("SELECT coalesce(string_agg(k || v, ' ' ORDER BY k, v), '') FROM TT")).Scan(&got); err != nil {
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
		{"updated", "UPDATE TT SET v = 'b' WHERE k = 1", "1b"},
		{"deleted", "DELETE FROM TT WHERE k = 1", ""},
		{"inserted", "DELETE FROM TT; INSERT INTO TT VALUES (1, 'c')", "1c"},
		{"moved", "UPDATE TT SET k = 2 WHERE k = 1", "2a"},
	} {
		for _, a := range []struct{ name, sql string }{
			{"nothing", "DO NOTHING"},
			{"update", "DO UPDATE SET v = TT.v || '+'"},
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
						stmt: "INSERT INTO TT VALUES (1, 'new') ON CONFLICT (k) " + a.sql, want: want,
					})
				}
			}
		}
	}
	cases = append(cases, interruptedWait{
		name: "repeatable_read", holder: "UPDATE TT SET v = 'b' WHERE k = 1", commit: true, how: "lock_timeout",
		begin: "BEGIN ISOLATION LEVEL REPEATABLE READ",
		stmt:  "INSERT INTO TT VALUES (1, 'new') ON CONFLICT (k) DO NOTHING", want: "1b",
	})
	runInterruptedWaits(t, cases)
}
