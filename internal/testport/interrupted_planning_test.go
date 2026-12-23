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

// TestPort_InterruptedPlanning: statement_timeout and a cancel end a statement
// that is still being planned.
func TestPort_InterruptedPlanning(t *testing.T) {
	c := newCluster(t, "interrupted_planning")
	mustInitStart(t, c)
	defer func() { _ = c.Stop(cluster.ShutdownImmediate) }()
	db, err := sql.Open("postgres", buildDSN(t, c))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	exec := func(s string) {
		t.Helper()
		if _, err := conn.ExecContext(ctx, s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	exec("create table lp (a int, b int); create index on lp (a); create index on lp (b)")
	exec("insert into lp select g, g from generate_series(1, 100) g")
	exec("set geqo = off; set join_collapse_limit = 100; set from_collapse_limit = 100")
	// Its join search takes minutes.
	var from, where []string
	for i := range 17 {
		from = append(from, fmt.Sprintf("lp t%d", i))
		if i > 0 {
			where = append(where, fmt.Sprintf("t%d.a = t%d.a", i-1, i))
		}
	}
	q := "select count(*) from " + strings.Join(from, ", ") + " where " + strings.Join(where, " and ")
	exec("create function lpf() returns int language plpgsql as $$ begin perform " + strings.TrimPrefix(q, "select ") + "; return 1; end $$")
	var pid int
	if err := conn.QueryRowContext(ctx, "select pg_backend_pid()").Scan(&pid); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, stmt string
		args       []any
	}{
		{"simple", q, nil},
		{"extended", q + " and t0.b = $1", []any{1}},
		{"explain", "explain " + q, nil},
		{"prepare", "prepare p as " + q, nil},
		{"ctas", "create table lpx as " + q, nil},
		{"cursor", "begin; declare c cursor for " + q, nil},
		{"plpgsql", "select lpf()", nil},
	} {
		for _, how := range []string{"statement timeout", "user request"} {
			t.Run(tc.name+"/"+how, func(t *testing.T) {
				if how == "statement timeout" {
					exec("set statement_timeout = '300ms'")
				}
				done := make(chan error, 1)
				go func() {
					_, err := conn.ExecContext(ctx, tc.stmt, tc.args...)
					done <- err
				}()
				if how == "user request" {
					time.Sleep(300 * time.Millisecond)
					if _, err := db.ExecContext(ctx, "select pg_cancel_backend($1)", pid); err != nil {
						t.Fatal(err)
					}
				}
				select {
				case err := <-done:
					if err == nil || !strings.Contains(err.Error(), "canceling statement due to "+how) {
						t.Errorf("error = %v", err)
					}
				case <-time.After(20 * time.Second):
					t.Fatal("still planning 20 s after the interruption")
				}
				exec("rollback; reset statement_timeout")
			})
		}
	}
}
