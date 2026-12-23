package testport

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"
)

// startDDL runs q on conn and returns when it has ended or waits for another
// session.
func startDDL(t *testing.T, watcher, conn *sql.Conn, q string) (done chan error, waits bool) {
	t.Helper()
	ctx := context.Background()
	var pid int
	if err := conn.QueryRowContext(ctx, "select pg_backend_pid()").Scan(&pid); err != nil {
		t.Fatal(err)
	}
	done = make(chan error, 1)
	go func() {
		_, err := conn.ExecContext(ctx, q)
		done <- err
	}()
	for range 4000 {
		if len(done) > 0 {
			return done, false
		}
		var n int
		if err := watcher.QueryRowContext(ctx, fmt.Sprintf("select count(*) from pg_stat_activity where pid = %d and wait_event is not null and state = 'active'", pid)).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n == 1 {
			return done, true
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("%s: neither ends nor waits", q)
	return nil, false
}

// DDL outside a transaction block waits for the open transactions that use the
// relation, and takes what they committed into account.
func TestPort_DDLWaitsForOpenTransactions(t *testing.T) {
	conns := rowLockSessions(t, "ddl_waits", 3)
	ctx := context.Background()
	watcher, open, ddl := conns[0], conns[1], conns[2]
	exec := func(c *sql.Conn, q string) {
		t.Helper()
		if _, err := c.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	const reset = `drop table if exists w, f, p, p1, pa, par cascade;
		create table w (a int primary key, b int); insert into w values (1, 1);
		create table f (a int);
		create table p (a int, b int) partition by range (a);
		create table p1 partition of p for values from (0) to (10);
		create table pd partition of p default;
		create table pa (a int, b int);
		create table par (a int, b int); create table ch () inherits (par);
		insert into p values (1, 1)`
	insert, read := "insert into w values (2, 1)", "select * from p where a = 1"
	for _, tc := range []struct {
		held, ddl string
		code      string // SQLSTATE of ddl once held is committed
		check     string // a query and its result afterwards
		want      string
	}{
		{insert, "create index wi on w (b)", "", "set enable_seqscan = off; select count(*) from w where b = 1", "2"},
		{insert, "create unique index wi on w (b)", "23505", "select count(*) from w", "2"},
		{insert, "create index concurrently wi on w (b)", "", "set enable_seqscan = off; select count(*) from w where b = 1", "2"},
		{"insert into p values (2, 1)", "create index pi on p (b)", "", "set enable_seqscan = off; select count(*) from p where b = 1", "2"},
		{insert, "drop table w", "", "select to_regclass('w') is null", "true"},
		{insert, "alter table w add constraint k check (a < 2)", "23514", "select count(*) from w", "2"},
		{insert, "alter table w add constraint k unique (b)", "23505", "select count(*) from w", "2"},
		{insert, "alter table w rename to w2; alter table w2 rename to w", "", "select count(*) from w", "2"},
		{insert, "create trigger tg before insert on w for each row execute function suppress_redundant_updates_trigger()", "*", "select count(*) from w", "2"},
		{"insert into f values (7)", "alter table f add foreign key (a) references w", "23503", "select count(*) from f", "1"},
		{"delete from w", "insert into f values (1); alter table f add foreign key (a) references w", "23503", "select count(*) from w", "0"},
		{read, "drop table p1", "", "select count(*) from p", "0"},
		{read, "alter table p detach partition p1", "", "select count(*) from p", "0"},
		{"insert into p values (12, 1)", "create table p2 partition of p for values from (10) to (20)", "23514", "select count(*) from p", "2"},
		{"insert into p values (12, 1)", "alter table p attach partition pa for values from (10) to (20)", "23514", "select count(*) from p", "2"},
		{"insert into pa values (30, 1)", "alter table p attach partition pa for values from (10) to (20)", "23514", "select count(*) from pa", "1"},
		{"insert into ch values (1, 1)", "alter table par add constraint k check (a > 1)", "23514", "select count(*) from ch", "1"},
	} {
		t.Run(tc.ddl, func(t *testing.T) {
			exec(watcher, reset)
			exec(open, "begin; "+tc.held)
			done, waits := startDDL(t, watcher, ddl, tc.ddl)
			if !waits {
				t.Errorf("does not wait")
			}
			exec(open, "commit")
			if err := <-done; tc.code != "*" && sqlState(err) != tc.code {
				t.Errorf("error %v, want %q", err, tc.code)
			}
			setup, q, ok := strings.Cut(tc.check, "; ")
			if !ok {
				setup, q = "select 1", setup
			}
			exec(watcher, setup)
			var got string
			if err := watcher.QueryRowContext(ctx, q).Scan(&got); err != nil || got != tc.want {
				t.Errorf("%s: %s, %v, want %s", tc.check, got, err, tc.want)
			}
			exec(watcher, "reset enable_seqscan")
		})
	}

	t.Run("the waiting statement in pg_locks", func(t *testing.T) {
		exec(watcher, reset)
		exec(open, "begin; "+insert)
		done, _ := startDDL(t, watcher, ddl, "drop table w")
		var query string
		if err := watcher.QueryRowContext(ctx, `select a.query from pg_locks l join pg_stat_activity a on a.pid = l.pid
			where l.relation = 'w'::regclass and not l.granted`).Scan(&query); err != nil || query != "drop table w" {
			t.Errorf("waits: %q, %v", query, err)
		}
		exec(open, "commit")
		if err := <-done; err != nil {
			t.Error(err)
		}
	})

	// CREATE INDEX CONCURRENTLY waits for older transactions without a lock
	// that would stop them from writing.
	t.Run("writer during create index concurrently", func(t *testing.T) {
		exec(watcher, reset)
		exec(open, "begin isolation level repeatable read; select * from f")
		done, waits := startDDL(t, watcher, ddl, "create index concurrently wi on w (b)")
		if !waits {
			t.Errorf("does not wait")
		}
		exec(open, "set local lock_timeout = '20s'; insert into w values (3, 1); commit")
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		var n int
		exec(watcher, "set enable_seqscan = off")
		if err := watcher.QueryRowContext(ctx, "select count(*) from w where b = 1").Scan(&n); err != nil || n != 2 {
			t.Errorf("%d rows, %v", n, err)
		}
		exec(watcher, "reset enable_seqscan")
	})
}

// A partition that a transaction drops or detaches is there for the others
// until the transaction commits.
func TestPort_DDLOnPartitionIsHiddenUntilCommit(t *testing.T) {
	conns := rowLockSessions(t, "ddl_partition_hidden", 3)
	ctx := context.Background()
	watcher, other, ddl := conns[0], conns[1], conns[2]
	exec := func(c *sql.Conn, q string) {
		t.Helper()
		if _, err := c.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for _, q := range []string{"drop table p1", "alter table p detach partition p1", "create table p2 partition of p for values from (10) to (20)"} {
		for _, end := range []string{"commit", "rollback"} {
			t.Run(q+" "+end, func(t *testing.T) {
				exec(watcher, `drop table if exists p, p1; create table p (a int) partition by range (a);
					create table p1 partition of p for values from (0) to (10); insert into p values (1)`)
				exec(ddl, "begin; "+q)
				done, waits := startDDL(t, watcher, other, "insert into p values (2)")
				if !waits {
					t.Errorf("another session does not wait")
				}
				exec(ddl, end)
				gone := end == "commit" && !strings.HasPrefix(q, "create")
				if err := <-done; (sqlState(err) == "23514") != gone || !gone && err != nil {
					t.Errorf("insert: %v", err)
				}
				want := 2
				if gone {
					want = 0
				}
				var n int
				if err := watcher.QueryRowContext(ctx, "select count(*) from p").Scan(&n); err != nil || n != want {
					t.Errorf("%d rows, %v, want %d", n, err, want)
				}
			})
		}
	}
}

// What a statement locks, as pg_locks of PostgreSQL 18.3 shows it.
func TestPort_DDLRelationLocks(t *testing.T) {
	conns := rowLockSessions(t, "ddl_relation_locks", 1)
	ctx := context.Background()
	c := conns[0]
	if _, err := c.ExecContext(ctx, `create table t (a int primary key, b int); create index ti on t (b);
		create table u (a int, b int, constraint fk foreign key (b) references t);
		create table p (a int, b int) partition by range (a);
		create table p1 partition of p for values from (0) to (10);
		create table pd partition of p default;
		create table n (a int, b int); create view v as select a from t; create sequence sq;
		create table par (a int, b int); create table ch () inherits (par);
		create function tf() returns trigger language plpgsql as 'begin return new; end'`); err != nil {
		t.Fatal(err)
	}
	const (
		sue = " ShareUpdateExclusiveLock"
		s   = " ShareLock"
		sre = " ShareRowExclusiveLock"
		x   = " AccessExclusiveLock"
	)
	for _, tc := range []struct {
		q    string
		want []string
	}{
		{"drop table u", []string{"t" + x, "u" + x}},
		{"drop table t cascade", []string{"t" + x, "t_pkey" + x, "ti" + x, "u" + x, "v" + x}},
		{"drop table p1", []string{"p" + x, "p1" + x, "pd" + x}},
		{"drop view v", []string{"v" + x}},
		{"drop sequence sq", []string{"sq" + x}},
		{"alter table p detach partition p1", []string{"p" + x, "p1" + x, "pd" + x}},
		{"alter table p attach partition n for values from (30) to (40)", []string{"n" + x, "p" + sue, "pd" + x}},
		{"create table p4 partition of p for values from (40) to (50)", []string{"p" + x, "pd" + x}},
		{"create table c2 () inherits (par)", []string{"par" + sue}},
		{"create table z (a int references t)", []string{"t" + sre}},
		{"create index on t (b)", []string{"t" + s}},
		{"create index on p (b)", []string{"p" + s, "p1" + s, "pd" + s}},
		{"create index on only p (b)", []string{"p" + s}},
		{"alter table par alter column b set default 1", []string{"ch" + x, "par" + x}},
		{"alter table only par add constraint k check (a > 0) no inherit", []string{"par" + x}},
		{"alter table t rename to t9", []string{"t" + x}},
		{"alter table t rename constraint t_pkey to k", []string{"t" + x, "t_pkey" + sue}},
		{"alter index ti rename to ti9", []string{"ti" + sue}},
		{"alter table u drop constraint fk", []string{"t" + x, "u" + x}},
		{"alter table t drop constraint t_pkey cascade", []string{"t" + x, "t_pkey" + x, "u" + x}},
		{"alter table t set (fillfactor = 70)", []string{"t" + sue}},
		{"alter table t alter column b set statistics 5", []string{"t" + sue}},
		{"alter table t enable row level security", []string{"t" + x}},
		{"create policy pp on t", []string{"t" + x}},
		{"create trigger t2 after insert on p for each row execute function tf()", []string{"p" + sre, "p1" + sre, "pd" + sre}},
		{"create rule r as on insert to t do nothing", []string{"t" + x}},
		{"comment on table t is 'x'", []string{"t" + sue}},
		{"create statistics st on a, b from t", []string{"t" + sue}},
		{"create or replace view v as select a from t where a > 1", []string{"v" + x}},
		{"alter view v rename to v9", []string{"v" + x}},
		{"lock table p in share mode", []string{"p" + s, "p1" + s, "pd" + s}},
		{"lock table only p in share mode", []string{"p" + s}},
	} {
		for _, q := range []string{"create temp table nm as select oid, relname from pg_class where oid >= 16384", "begin", tc.q} {
			if _, err := c.ExecContext(ctx, q); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
		rows, err := c.QueryContext(ctx, `select n.relname || ' ' || l.mode from pg_locks l, nm n
			where l.locktype = 'relation' and l.relation = n.oid and l.mode <> 'AccessShareLock' and l.pid = pg_backend_pid() order by 1`)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			got = append(got, line)
		}
		if strings.Join(got, "\n") != strings.Join(tc.want, "\n") {
			t.Errorf("%s: %q, want %q", tc.q, got, tc.want)
		}
		if _, err := c.ExecContext(ctx, "rollback; drop table nm"); err != nil {
			t.Fatal(err)
		}
	}
}
