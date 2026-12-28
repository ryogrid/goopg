package testport

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/cluster"
	"github.com/lib/pq"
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
		{"advisory locks", []string{"select pg_advisory_xact_lock(1)", "select pg_advisory_xact_lock(2)"},
			[]string{"select pg_advisory_xact_lock_shared(2)", "select pg_advisory_xact_lock_shared(1)"}},
		{"shared advisory lock, then exclusive", []string{"select pg_advisory_xact_lock_shared(1)", "select pg_advisory_xact_lock_shared(1)"},
			[]string{"select pg_advisory_xact_lock(1)", "select pg_advisory_xact_lock(1)"}},
		{"advisory lock and row", []string{"select pg_advisory_xact_lock(1)", "update r set b = 1 where a = 1"},
			[]string{"update r set b = 1 where a = 1", "select pg_advisory_xact_lock(1)"}},
		{"row and advisory lock", []string{"update r set b = 1 where a = 1", "select pg_advisory_xact_lock(1)"},
			[]string{"select pg_advisory_xact_lock(1)", "update r set b = 1 where a = 1"}},
		{"advisory lock and table", []string{"select pg_advisory_xact_lock(1)", "lock table r"},
			[]string{"select count(*) from r", "select pg_advisory_xact_lock(1)"}},
		{"table and advisory lock", []string{"lock table r", "select pg_advisory_xact_lock(1)"},
			[]string{"select pg_advisory_xact_lock(1)", "lock table r in share mode"}},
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

// Statements on a partitioned table lock the partitions, too: VACUUM may cut off
// the end of one that nobody has locked, and TRUNCATE empties it.
func TestPort_PartitionLocks(t *testing.T) {
	conns := rowLockSessions(t, "partition_locks", 2)
	ctx := context.Background()
	exec := func(c *sql.Conn, q string) error {
		_, err := c.ExecContext(ctx, q)
		return err
	}
	for _, q := range []string{
		"create table p (a int primary key, b int) partition by range (a)",
		"create table p1 partition of p for values from (0) to (10) partition by range (a)",
		"create table p1a partition of p1 for values from (0) to (10)",
		"create table p2 partition of p for values from (10) to (20)",
		"create table i (a int, b int)",
		"create table i1 () inherits (i)",
		"create table i2 () inherits (i1)",
		"create table c (a int references p on update cascade on delete cascade)",
		"insert into p values (1, 0), (2, 0)",
		"create table k (a int primary key)",
		"create table kc (a int references k on delete cascade) partition by range (a)",
		"create table kc1 partition of kc for values from (0) to (10)",
		"insert into k values (1)",
	} {
		if err := exec(conns[0], q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	csv := filepath.Join(t.TempDir(), "p.csv")
	if err := os.WriteFile(csv, []byte("3,3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ statement, locked, free string }{
		{"update p set b = 1 where a = 1", "p, p1, p1a", "p2"},
		{"update p set b = r.b from r where r.a = p.a", "p, p1, p1a, p2", ""},
		{"update p set b = r.b from r where r.a = p.a and p.a = 1", "p, p1, p1a", "p2"},
		{"delete from p where a = 1", "p, p1, p1a, c", "p2"},
		{"insert into p values (3, 0)", "p, p1, p1a", "p2"},
		{"insert into p values (1, 0) on conflict (a) do update set b = 1", "p, p1, p1a", "p2"},
		{"merge into p using r on r.a = p.a when matched then update set b = 1", "p, p1, p1a, p2", ""},
		{"merge into p using r on r.a = p.a and p.a = 1 when matched then update set b = 1", "p, p1, p1a", "p2"},
		{"copy p from '" + csv + "' csv", "p, p1, p1a", "p2"},
		{"select from p where a = 1 for update", "p, p1, p1a", ""},
		{"select from p where a = 1", "p, p1, p1a", "p2"},
		{"prepare q (int) as update p set b = 1 where a = $1; execute q (1); deallocate q", "p, p1, p1a", "p2"},
		{"prepare q (int) as select from p where a = $1; execute q (1); deallocate q", "p, p1, p1a", "p2"},
		{"prepare q (int) as delete from p where a = $1 and b in (select 0); execute q (1); deallocate q", "p, p1, p1a, c", "p2"},
		{"insert into c values (2)", "c, p, p1a", "p2"},
		{"delete from k", "k, kc, kc1", ""},
		{"update i set b = 1", "i, i1, i2", ""},
		{"update only i set b = 1", "i", "i1, i2"},
	} {
		t.Run(tc.statement, func(t *testing.T) {
			if err := exec(conns[0], "begin; "+tc.statement); err != nil {
				t.Fatal(err)
			}
			try := func(tables, want string) {
				for _, tbl := range strings.Split(tables, ", ") {
					if tbl == "" {
						continue
					}
					err := exec(conns[1], "begin; lock table only "+tbl+" in access exclusive mode nowait; commit")
					if sqlState(err) != want {
						t.Errorf("the lock on %s: %v, want %q", tbl, err, want)
					}
					if err := exec(conns[1], "rollback"); err != nil {
						t.Fatal(err)
					}
				}
			}
			try(tc.locked, "55P03")
			try(tc.free, "")
			if err := exec(conns[0], "rollback"); err != nil {
				t.Fatal(err)
			}
		})
	}
	// A statement that waited for a partition sees what the other transaction
	// did to it, also with rows in a new file.
	for _, tc := range []struct{ other, statement, want string }{
		{"truncate p1a; insert into p1a values (1, 100)", "update p set b = b + 1 where a = 1", "1/101"},
		{"truncate p1a; insert into p1a values (1, 100)", "delete from p where a = 1", ""},
		{"truncate p1a; insert into p1a values (1, 100)", "merge into p using r on r.a = p.a and p.a = 1 when matched then update set b = p.b + 1", "1/101"},
		{"truncate p1a; insert into p1a values (1, 100)", "insert into p values (1, 1) on conflict (a) do update set b = p.b + 1", "1/101"},
		{"truncate p1a", "insert into p values (2, 2)", "2/2"},
	} {
		t.Run(tc.other+"/"+tc.statement, func(t *testing.T) {
			for _, q := range []string{"drop table c, p", "create table p (a int primary key, b int) partition by range (a)",
				"create table p1a partition of p for values from (0) to (10)", "create table c (a int)", "insert into p values (1, 0)", "begin; " + tc.other} {
				if err := exec(conns[0], q); err != nil {
					t.Fatalf("%s: %v", q, err)
				}
			}
			done := make(chan error, 1)
			go func() { done <- exec(conns[1], tc.statement) }()
			select {
			case err := <-done:
				t.Fatalf("it did not wait: %v", err)
			case <-time.After(300 * time.Millisecond):
			}
			if err := exec(conns[0], "commit"); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			var got string
			if err := conns[0].QueryRowContext(ctx, "select coalesce(string_agg(a || '/' || b, ' '), '') from p").Scan(&got); err != nil || got != tc.want {
				t.Errorf("got %q, %v, want %q", got, err, tc.want)
			}
		})
	}
}

// A KEY SHARE lock goes over to the new versions of the row: it ends with its own
// transaction, not with the one that updates the row.
func TestPort_KeyShareFollowsUpdates(t *testing.T) {
	conns := rowLockSessions(t, "key_share_updates", 3)
	ctx := context.Background()
	exec := func(i int, q string) error {
		_, err := conns[i].ExecContext(ctx, q)
		return err
	}
	must := func(i int, q string) {
		t.Helper()
		if err := exec(i, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	must(0, "create table ks (a int primary key, b int, c int); create index on ks (c); insert into ks select g, 0, 0 from generate_series(1, 5) g")
	for i := range conns {
		must(i, "set statement_timeout = '20s'")
	}
	for i, q := range []string{
		"update ks set b = b + 1 where a = %d",
		"update ks set c = c + 1 where a = %d",
		"insert into ks values (%d, 0, 0) on conflict (a) do update set c = ks.c + 1",
		"merge into ks using (values (%d)) v(x) on a = x when matched then update set c = c + 1",
		"update ks set c = c + 1 where a = %[1]d; update ks set c = c + 1 where a = %[1]d; update ks set b = 7 where a = %[1]d",
	} {
		update := fmt.Sprintf(q, i+1)
		must(0, fmt.Sprintf("begin; select from ks where a = %d for key share", i+1))
		must(1, "begin; "+update)
		var n int
		if err := conns[1].QueryRowContext(ctx, fmt.Sprintf("select count(*) from ks where a = %d", i+1)).Scan(&n); err != nil || n != 1 {
			t.Errorf("%s: its transaction sees %d rows, %v", update, n, err)
		}
		must(1, "commit")
		lock := fmt.Sprintf("select from ks where a = %d for update nowait", i+1)
		if err := exec(2, lock); sqlState(err) != "55P03" {
			t.Errorf("after %s: FOR UPDATE NOWAIT: %v, want 55P03", update, err)
		}
		must(2, fmt.Sprintf("select from ks where a = %d for no key update nowait", i+1))
		must(0, "commit")
		if err := exec(2, lock); err != nil {
			t.Errorf("after the end of the locker: %v", err)
		}
	}
}

// A row that is only locked is a conflict at once: ON CONFLICT DO NOTHING does not
// wait, and DO UPDATE waits only for locks that are in its way.
func TestPort_OnConflictOfLockedRow(t *testing.T) {
	conns := rowLockSessions(t, "on_conflict_locked", 2)
	ctx := context.Background()
	for _, tc := range []struct{ lock, insert, state string }{
		{"for update", "do nothing", ""},
		{"for key share", "do update set b = 1", ""},
		{"for share", "do update set b = 1", "57014"},
	} {
		if _, err := conns[0].ExecContext(ctx, "begin; select from r where a = 1 "+tc.lock); err != nil {
			t.Fatal(err)
		}
		_, err := conns[1].ExecContext(ctx, "set statement_timeout = '3s'; insert into r values (1, 0) on conflict (a) "+tc.insert)
		if sqlState(err) != tc.state {
			t.Errorf("%s of a row locked %s: %v, want %q", tc.insert, tc.lock, err, tc.state)
		}
		if _, err := conns[0].ExecContext(ctx, "commit"); err != nil {
			t.Fatal(err)
		}
	}
}
