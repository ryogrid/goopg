package testport

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/cluster"
	"github.com/lib/pq"
)

// TestPort_ActivityState reads the state that pg_stat_activity shows of another session
// while it runs statements of both protocols, after errors, and while the commit runs the
// query of a cursor WITH HOLD. PostgreSQL 18.3 shows the same.
func TestPort_ActivityState(t *testing.T) {
	c := newCluster(t, "activity-state")
	mustInitStart(t, c)
	defer func() { _ = c.Stop(cluster.ShutdownImmediate) }()
	db, err := sql.Open("postgres", c.DSN())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	observed, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer observed.Close()
	var pid int
	if err := observed.QueryRowContext(ctx, "select pg_backend_pid()").Scan(&pid); err != nil {
		t.Fatal(err)
	}
	expect := func(after, want string) {
		t.Helper()
		var got string
		for range 100 {
			if err := db.QueryRowContext(ctx, "select state from pg_stat_activity where pid = $1", pid).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got == want {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Errorf("%s: %q, want %q", after, got, want)
	}
	exec := func(want, code, query string, args ...any) {
		t.Helper()
		_, err := observed.ExecContext(ctx, query, args...)
		got := ""
		if e, ok := err.(*pq.Error); ok {
			got = string(e.Code)
		}
		if got != code {
			t.Fatalf("%s: %v", query, err)
		}
		expect(query, want)
	}
	running := func(query string, args ...any) {
		t.Helper()
		done := make(chan error, 1)
		go func() { _, err := observed.ExecContext(ctx, query, args...); done <- err }()
		expect(query, "active")
		// The state is active from Parse on. A cancel that comes before the next
		// message is read is lost, in PostgreSQL too, so it is repeated.
		var err error
		for ended := false; !ended; {
			if _, err := db.ExecContext(ctx, "select pg_cancel_backend($1)", pid); err != nil {
				t.Fatal(err)
			}
			select {
			case err = <-done:
				ended = true
			case <-time.After(time.Second):
			}
		}
		if e, ok := err.(*pq.Error); !ok || e.Code != "57014" {
			t.Errorf("%s: %v", query, err)
		}
		expect(query, "idle")
	}
	exec("idle", "22012", "select 1/0")
	exec("idle", "22012", "select (1/$1::int)::text", 0)
	exec("idle in transaction", "", "begin")
	exec("idle in transaction", "", "select $1::text", "1")
	exec("idle in transaction (aborted)", "22012", "select 1/0")
	exec("idle", "", "rollback")
	running("select pg_sleep(60)")
	running("select pg_sleep($1::int)", 60)
	running("declare c cursor with hold for select count(*) from generate_series(1, 100000) a, generate_series(1, 100000) b")
}
