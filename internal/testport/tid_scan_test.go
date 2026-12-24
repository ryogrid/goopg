package testport

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

// TestPort_TidScan compares Tid Scans, their conditions and their rows with
// PostgreSQL.
func TestPort_TidScan(t *testing.T) {
	comparePlans(t, "tid_scan")
}

// A row that changed while a Tid Scan waited for its lock is at another place, so
// the condition no longer holds (TidRecheck).
func TestPort_TidScanLocks(t *testing.T) {
	conns := rowLockSessions(t, "tid_scan_locks", 3)
	writer, reader, watcher := conns[0], conns[1], conns[2]
	ctx := context.Background()
	var pid int
	if err := reader.QueryRowContext(ctx, "select pg_backend_pid()").Scan(&pid); err != nil {
		t.Fatal(err)
	}
	if _, err := reader.ExecContext(ctx, "set enable_seqscan = off"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ change, end, where, want string }{
		{"update r set b = 1 where a = 1", "commit", "ctid = '(0,1)'", ""},
		{"update r set b = 1 where a = 2", "commit", `ctid = any('{"(0,2)","(0,3)"}')`, "3|(0,3) "},
		{"update r set b = 1 where a = 3", "rollback", "ctid = '(0,3)'", "3|(0,3) "},
		{"select from r where a = 3 for update", "commit", "ctid = '(0,3)' and b = 0", "3|(0,3) "},
		{"delete from r where a = 4", "commit", "ctid = '(0,4)'", ""},
	} {
		sql := "select a, ctid from r where " + tc.where + " for update"
		var plan, line string
		rows, err := reader.QueryContext(ctx, "explain "+sql)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			plan += line + "\n"
		}
		if !strings.Contains(plan, "Tid Scan on r") {
			t.Fatalf("%s: no Tid Scan:\n%s", sql, plan)
		}
		for _, s := range []string{"begin", tc.change} {
			if _, err := writer.ExecContext(ctx, s); err != nil {
				t.Fatalf("%s: %v", s, err)
			}
		}
		got := make(chan string, 1)
		go func() {
			out := ""
			rows, err := reader.QueryContext(ctx, sql)
			if err != nil {
				got <- err.Error()
				return
			}
			defer rows.Close()
			for rows.Next() {
				var a int
				var at string
				if err := rows.Scan(&a, &at); err != nil {
					got <- err.Error()
					return
				}
				out += fmt.Sprintf("%d|%s ", a, at)
			}
			if err := rows.Err(); err != nil {
				out += err.Error()
			}
			got <- out
		}()
		for waits, tries := 0, 0; waits == 0; tries++ {
			if tries == 4000 {
				t.Fatalf("%s does not wait", sql)
			}
			time.Sleep(5 * time.Millisecond)
			if err := watcher.QueryRowContext(ctx, fmt.Sprintf("select count(*) from pg_stat_activity where pid = %d and wait_event_type = 'Lock'", pid)).Scan(&waits); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := writer.ExecContext(ctx, tc.end); err != nil {
			t.Fatal(err)
		}
		if g := <-got; g != tc.want {
			t.Errorf("%s; %s: %s gives %q, want %q", tc.change, tc.end, sql, g, tc.want)
		}
	}
}

// Two transactions that read by ctid what the other one changes: one of them
// has to fail.
func TestPort_TidScanSerializable(t *testing.T) {
	conns := rowLockSessions(t, "tid_scan_serializable", 2)
	ctx := context.Background()
	var err error
	for step := range 4 {
		for i, c := range conns {
			sql := []string{
				"begin isolation level serializable",
				fmt.Sprintf("select b from r where ctid = '(0,%d)'", i+1),
				fmt.Sprintf("update r set b = 7 where a = %d", 2-i),
				"commit",
			}[step]
			if _, e := c.ExecContext(ctx, sql); e != nil && err == nil {
				err = e
			}
		}
	}
	if sqlState(err) != "40001" {
		t.Errorf("both transactions went through: %v", err)
	}
}
