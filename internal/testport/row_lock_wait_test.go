package testport

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/lib/pq"

	"github.com/goopg/goopg/internal/testutil/cluster"
)

// rowLockSessions gives a table r with the rows 1 to 4 and n connections to it.
func rowLockSessions(t *testing.T, name string, n int) []*sql.Conn {
	c := newCluster(t, name)
	mustInitStart(t, c)
	t.Cleanup(func() { _ = c.Stop(cluster.ShutdownImmediate) })
	db, err := sql.Open("postgres", buildDSNForDB(t, c, "postgres"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec("create table r (a int primary key, b int); insert into r select g, 0 from generate_series(1, 4) g"); err != nil {
		t.Fatal(err)
	}
	conns := make([]*sql.Conn, n)
	for i := range conns {
		if conns[i], err = db.Conn(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	return conns
}

func sqlState(err error) string {
	var pe *pq.Error
	if errors.As(err, &pe) {
		return string(pe.Code)
	}
	if err != nil {
		return err.Error()
	}
	return ""
}

// Row lockers that wait for each other are a deadlock, whatever they wait with:
// one of them gets an error and the others go on.
func TestPort_RowLockDeadlock(t *testing.T) {
	conns := rowLockSessions(t, "row_lock_deadlock", 3)
	ctx := context.Background()
	// waiting returns when conn's statement waits for a lock.
	waiting := func(t *testing.T, watcher *sql.Conn, pid int) {
		t.Helper()
		for range 4000 {
			var n int
			if err := watcher.QueryRowContext(ctx, fmt.Sprintf("select count(*) from pg_stat_activity where pid = %d and wait_event_type = 'Lock'", pid)).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if n == 1 {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatal("the statement does not wait")
	}
	pids := make([]int, len(conns))
	for i, c := range conns {
		if err := c.QueryRowContext(ctx, "select pg_backend_pid()").Scan(&pids[i]); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name string
		held []string // what the sessions do first
		want []string // and then: each waits for the one after it, the last for the first
	}{
		{"for update", []string{"select from r where a = 1 for update", "select from r where a = 2 for update"},
			[]string{"select from r where a = 2 for update", "select from r where a = 1 for update"}},
		{"for share of one row, then update", []string{"select from r where a = 1 for share", "select from r where a = 1 for share"},
			[]string{"update r set b = 1 where a = 1", "update r set b = 1 where a = 1"}},
		{"update and for no key update", []string{"update r set b = 1 where a = 1", "update r set b = 1 where a = 2"},
			[]string{"select from r where a = 2 for no key update", "select from r where a = 1 for no key update"}},
		{"update in a savepoint", []string{"savepoint s; update r set b = 1 where a = 1", "savepoint s; update r set b = 1 where a = 2"},
			[]string{"select from r where a = 2 for update", "select from r where a = 1 for update"}},
		// Session 1 queues for row 1 behind session 0, which has to wait for
		// session 2.
		{"behind another waiter", []string{"select from r where a = 3 for update", "select from r where a = 2 for update", "select from r where a = 1 for update"},
			[]string{"select from r where a = 1 for update", "select from r where a = 1 for update", "select from r where a = 2 for update"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for i, q := range tc.held {
				if _, err := conns[i].ExecContext(ctx, "begin; "+q); err != nil {
					t.Fatal(err)
				}
			}
			type result struct {
				i   int
				err error
			}
			done := make(chan result, len(tc.want))
			last := len(tc.want) - 1
			for i, q := range tc.want {
				go func() {
					_, err := conns[i].ExecContext(ctx, q)
					done <- result{i, err}
				}()
				if i < last {
					waiting(t, conns[last], pids[i])
				}
			}
			deadlocks := 0
			for range tc.want {
				var r result
				select {
				case r = <-done:
				case <-time.After(30 * time.Second):
					t.Fatal("the sessions wait for ever")
				}
				switch sqlState(r.err) {
				case "":
				case "40P01":
					deadlocks++
				default:
					t.Errorf("session %d: %v", r.i, r.err)
				}
				if _, err := conns[r.i].ExecContext(ctx, "rollback"); err != nil {
					t.Fatal(err)
				}
			}
			if deadlocks != 1 {
				t.Errorf("%d sessions had a deadlock, want 1", deadlocks)
			}
		})
	}
}

// A row lock that a transaction asks for does not weaken the one it has.
func TestPort_WeakerRowLockKeepsStronger(t *testing.T) {
	conns := rowLockSessions(t, "weaker_row_lock", 2)
	ctx := context.Background()
	exec := func(c *sql.Conn, q string) error {
		_, err := c.ExecContext(ctx, q)
		return err
	}
	const row = "select from r where a = 1 "
	for _, tc := range []struct {
		name, held, other string
		free              bool
	}{
		{"update, key share", row + "for update; " + row + "for key share", "for no key update", false},
		{"update, share", row + "for update; " + row + "for share", "for key share", false},
		{"no key update, key share", row + "for no key update; " + row + "for key share", "for share", false},
		{"no key update, key share, others' key share", row + "for no key update; " + row + "for key share", "for key share", true},
		{"share, key share", row + "for share; " + row + "for key share", "for no key update", false},
		{"changed, key share", "update r set b = 1 where a = 1; " + row + "for key share", "for share", false},
		{"weaker in a savepoint", row + "for update; savepoint s; " + row + "for key share", "for no key update", false},
		{"weaker in a savepoint, rolled back", row + "for update; savepoint s; " + row + "for key share; rollback to s", "for key share", false},
		{"stronger in a savepoint", "savepoint s; " + row + "for update; release s; " + row + "for key share", "for key share", false},
		{"stronger in a savepoint, rolled back", row + "for key share; savepoint s; " + row + "for update; rollback to s", "for share", true},
		{"stronger in a savepoint, rolled back, others' update", row + "for key share; savepoint s; " + row + "for update; rollback to s", "for update", false},
		{"key share after a rolled back update", "savepoint s; " + row + "for update; rollback to s; " + row + "for key share", "for update", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := exec(conns[0], "begin; "+tc.held); err != nil {
				t.Fatal(err)
			}
			want := "55P03"
			if tc.free {
				want = ""
			}
			if err := exec(conns[1], row+tc.other+" nowait"); sqlState(err) != want {
				t.Errorf("%s nowait: %v, want %q", tc.other, err, want)
			}
			if err := exec(conns[0], "rollback"); err != nil {
				t.Fatal(err)
			}
		})
	}
}
