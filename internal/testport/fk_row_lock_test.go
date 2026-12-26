package testport

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/cluster"
	"github.com/lib/pq"
)

// The checks of a foreign key lock the row that they find FOR KEY SHARE until the
// transaction ends, and the actions see the rows that a REPEATABLE READ
// transaction does not. The expected lines are what PostgreSQL 18 says, which
// also runs this test with GOOPG_FK_DSN.
func TestPort_ForeignKeyRowLocks(t *testing.T) {
	dsn := os.Getenv("GOOPG_FK_DSN")
	if dsn == "" {
		c := newCluster(t, "fk_row_locks")
		mustInitStart(t, c)
		t.Cleanup(func() { _ = c.Stop(cluster.ShutdownImmediate) })
		dsn = buildDSNForDB(t, c, "postgres")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const setup = `drop table if exists c, p, q;
		create table p (a int primary key, b int); insert into p select g, 0 from generate_series(1, 3) g;
		create table c (i int, a int, constraint fk foreign key (a) references p `
	for _, tc := range []struct {
		name, options string
		// steps are "session: statement". A statement that has to wait has its
		// result when it ends.
		steps, want string
	}{
		{"insert keeps others from locking the parent", "", `
			1: begin
			1: insert into c values (1, 1)
			2: update p set b = 1 where a = 1
			2: select from p where a = 1 for no key update
			2: select from p where a = 1 for update nowait
			2: delete from p where a = 1
			1: commit
			2: update p set a = 9 where a = 1`, `
			2: 55P03 could not obtain lock on row in relation "p"
			2 waits
			2: 23503 update or delete on table "p" violates foreign key constraint "fk" on table "c"
			2: 23503 update or delete on table "p" violates foreign key constraint "fk" on table "c"`},
		{"the lock goes with a savepoint", "", `
			1: begin
			1: savepoint s
			1: insert into c values (1, 1)
			1: rollback to s
			2: delete from p where a = 1
			1: insert into c values (1, 1)
			1: rollback`, `
			1: 23503 insert or update on table "c" violates foreign key constraint "fk"`},
		{"insert waits for a delete", "", `
			1: begin
			1: delete from p where a = 1
			2: insert into c values (1, 1)
			1: rollback
			2: delete from c
			1: begin
			1: update p set a = 5 where a = 1
			2: insert into c values (1, 1)
			1: commit
			2: insert into c values (1, 5)`, `
			2 waits
			2 waits
			2: 23503 insert or update on table "c" violates foreign key constraint "fk"`},
		{"a key that is deleted and inserted again", "", `
			1: begin
			1: delete from p where a = 1
			1: insert into p values (1, 7)
			2: insert into c values (1, 1)
			1: commit
			2: insert into c values (1, 1)`, `
			2 waits
			2: 23503 insert or update on table "c" violates foreign key constraint "fk"`},
		{"repeatable read: delete of a row that got a reference", "", `
			1: begin isolation level repeatable read
			1: select count(*) from c
			2: insert into c values (1, 1)
			1: delete from p where a = 1
			1: rollback
			2: select count(*) from p where a = 1`, `
			1: 23503 update or delete on table "p" violates foreign key constraint "fk" on table "c"`},
		{"repeatable read: cascade to a row that is not seen", "on delete cascade on update cascade", `
			1: begin isolation level repeatable read
			1: select count(*) from c
			2: insert into c values (1, 1)
			1: delete from p where a = 1
			1: rollback
			1: begin isolation level repeatable read
			1: select count(*) from c
			2: insert into c values (2, 2)
			1: update p set a = 8 where a = 1
			1: update p set a = 9 where a = 2
			1: rollback`, `
			1: 40001 could not serialize access due to concurrent update
			1: 40001 could not serialize access due to concurrent update`},
		{"repeatable read: insert with a parent that is not seen", "", `
			1: begin isolation level repeatable read
			1: select count(*) from p
			2: insert into p values (4)
			1: insert into c values (1, 4)
			1: rollback`, `
			1: 23503 insert or update on table "c" violates foreign key constraint "fk"`},
		{"repeatable read: insert with a parent that is deleted", "", `
			1: begin isolation level repeatable read
			1: select count(*) from p
			2: begin
			2: delete from p where a = 1
			1: insert into c values (1, 1)
			2: commit
			1: rollback`, `
			1 waits
			1: 40001 could not serialize access due to concurrent update`},
		{"deferred", "deferrable initially deferred", `
			1: begin
			1: insert into c values (1, 1)
			2: select from p where a = 1 for update nowait
			1: set constraints all immediate
			2: select from p where a = 1 for update nowait
			1: commit
			1: begin
			1: insert into c values (1, 7)
			1: update c set a = 2 where a = 7
			1: commit
			1: begin
			1: insert into c values (1, 7)
			1: delete from c where a = 7
			1: commit
			1: begin
			1: insert into c values (1, 7)
			1: commit
			1: begin
			1: delete from p where a = 1
			1: commit
			1: begin
			1: delete from p where a = 1
			1: insert into p values (1)
			1: commit`, `
			2: 55P03 could not obtain lock on row in relation "p"
			1: 23503 insert or update on table "c" violates foreign key constraint "fk"
			1: 23503 update or delete on table "p" violates foreign key constraint "fk" on table "c"`},
		{"deferred, repeatable read", "deferrable initially deferred", `
			1: begin isolation level repeatable read
			1: insert into c values (1, 4)
			2: insert into p values (4)
			1: commit`, `
			1: 23503 insert or update on table "c" violates foreign key constraint "fk"`},
		{"deferred, savepoint", "deferrable initially deferred", `
			1: begin
			1: savepoint s
			1: insert into c values (1, 7)
			1: rollback to s
			1: insert into c values (1, 3)
			1: commit
			2: delete from p where a = 3`, `
			2: 23503 update or delete on table "p" violates foreign key constraint "fk" on table "c"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := db.Exec(setup + tc.options + ")"); err != nil {
				t.Fatal(err)
			}
			if got, want := runLockSteps(t, db, tc.steps), strings.Join(strings.Fields(tc.want), " "); strings.Join(strings.Fields(got), " ") != want {
				t.Errorf("got:\n%s\nwant:\n%s", got, tc.want)
			}
		})
	}
}

// runLockSteps runs the steps, each in the connection of its session, and returns
// the errors and which steps had to wait.
func runLockSteps(t *testing.T, db *sql.DB, steps string) string {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	type session struct {
		conn *sql.Conn
		pid  int
		done chan error // while a statement waits
	}
	sessions := map[string]*session{}
	var out strings.Builder
	report := func(name string, err error) {
		var pe *pq.Error
		if errors.As(err, &pe) {
			fmt.Fprintf(&out, "%s: %s %s\n", name, pe.Code, pe.Message)
		} else if err != nil {
			t.Fatal(err)
		}
	}
	finish := func(name string, s *session) {
		if s.done != nil {
			report(name, <-s.done)
			s.done = nil
		}
	}
	for _, line := range strings.Split(strings.TrimSpace(steps), "\n") {
		name, stmt, _ := strings.Cut(strings.TrimSpace(line), ": ")
		s := sessions[name]
		if s == nil {
			conn, err := db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			s = &session{conn: conn}
			if err := conn.QueryRowContext(ctx, "select pg_backend_pid()").Scan(&s.pid); err != nil {
				t.Fatal(err)
			}
			sessions[name] = s
		}
		finish(name, s)
		done := make(chan error, 1)
		go func() {
			_, err := s.conn.ExecContext(ctx, stmt)
			done <- err
		}()
		for over := false; !over; {
			select {
			case err := <-done:
				report(name, err)
				over = true
			case <-time.After(20 * time.Millisecond):
				var waits bool
				if err := db.QueryRowContext(ctx, fmt.Sprintf("select count(*) = 1 from pg_stat_activity where pid = %d and state = 'active' and wait_event_type = 'Lock'", s.pid)).Scan(&waits); err != nil {
					t.Fatal(err)
				}
				if waits {
					fmt.Fprintf(&out, "%s waits\n", name)
					s.done, over = done, true
				}
			}
		}
	}
	for name, s := range sessions {
		finish(name, s)
	}
	return out.String()
}
