package testport

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

// TestPort_AdvisoryLockWaitCancel: a session waiting for an advisory lock
// that is ended by lock_timeout, statement_timeout or pg_cancel_backend gets
// ProcSleep's error — 55P03 "canceling statement due to lock timeout", or
// 57014 "... due to statement timeout" / "... due to user request" — and no
// row. M0150-0103 found the wait returning NULL.
func TestPort_AdvisoryLockWaitCancel(t *testing.T) {
	conns := rowLockSessions(t, "advisory_wait_cancel", 3)
	ctx := context.Background()
	holder, waiter, watcher := conns[0], conns[1], conns[2]
	if _, err := holder.ExecContext(ctx, "select pg_advisory_lock(1)"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, set, q, state, msg string
	}{
		{"lock_timeout", "set lock_timeout = '300ms'", "select pg_advisory_lock(1)", "55P03", "canceling statement due to lock timeout"},
		{"lock_timeout shared", "set lock_timeout = '300ms'", "select pg_advisory_lock_shared(1)", "55P03", "canceling statement due to lock timeout"},
		{"statement_timeout", "set lock_timeout = 0; set statement_timeout = '300ms'", "select pg_advisory_xact_lock(1)", "57014", "canceling statement due to statement timeout"},
	} {
		if _, err := waiter.ExecContext(ctx, c.set); err != nil {
			t.Fatal(err)
		}
		var v any
		err := waiter.QueryRowContext(ctx, c.q).Scan(&v)
		if sqlState(err) != c.state || err == nil || !strings.Contains(err.Error(), c.msg) {
			t.Errorf("%s: err %v (state %s), value %v; want %s %q", c.name, err, sqlState(err), v, c.state, c.msg)
		}
		if _, err := waiter.ExecContext(ctx, "reset lock_timeout; reset statement_timeout"); err != nil {
			t.Fatal(err)
		}
	}
	var pid int
	if err := waiter.QueryRowContext(ctx, "select pg_backend_pid()").Scan(&pid); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		var v any
		done <- waiter.QueryRowContext(ctx, "select pg_advisory_lock(1)").Scan(&v)
	}()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var n int
		if err := watcher.QueryRowContext(ctx, fmt.Sprintf("select count(*) from pg_locks where locktype = 'advisory' and pid = %d and not granted", pid)).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the waiter does not wait")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := watcher.ExecContext(ctx, fmt.Sprintf("select pg_cancel_backend(%d)", pid)); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if sqlState(err) != "57014" || !strings.Contains(err.Error(), "canceling statement due to user request") {
			t.Errorf("pg_cancel_backend: err %v (state %s)", err, sqlState(err))
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the cancelled wait does not end")
	}
}

