package testport

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/lib/pq"
)

// What a statement says that has waited too long for another transaction. The contexts are
// PostgreSQL 18.3's.
func TestPort_LockWaitContext(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping cluster test in short mode")
	}
	c := newCluster(t, "lock_wait_context")
	mustInitStart(t, c)
	db, err := sql.Open("postgres", c.DSN())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	for _, q := range []string{
		`create table p(id int primary key, v varchar unique, b int)`,
		`insert into p values (1,'a',1),(2,'b',2)`,
		`create table c(a int references p on update cascade on delete cascade, v varchar(5) references p(v) on delete set null)`,
		`insert into c values (2, null)`,
		`create table u(k int primary key, b int)`,
		`insert into u values (1,1),(5,5)`,
		`create table x(r int, exclude using btree (r with =))`,
		`insert into x values (1)`,
		`create or replace function tf() returns trigger language plpgsql as 'begin return coalesce(new, old); end'`,
		`create table tg(a int); insert into tg values(1); create trigger t before update or delete on tg for each row execute function tf()`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	waiter, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer waiter.Close()
	if _, err := waiter.ExecContext(ctx, "set lock_timeout = '200ms'"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ hold, wait, want string }{
		{`update u set b=2 where k=1`, `update u set b=3 where k=1`,
			`while updating tuple (0,1) in relation "u"`},
		{`update u set b=2 where k=1`, `delete from u where k=1`,
			`while deleting tuple (0,1) in relation "u"`},
		{`delete from u where k=1`, `update u set b=3 where k=1`,
			`while updating tuple (0,1) in relation "u"`},
		{`select * from u where k=1 for share`, `update u set b=3 where k=1`,
			`while updating tuple (0,1) in relation "u"`},
		{`update u set b=2 where k=1`, `select * from u where k=1 for update`,
			`while locking tuple (0,1) in relation "u"`},
		{`update u set b=2 where k=1`, `insert into u values (1,7) on conflict (k) do nothing`,
			`while inserting index tuple (0,1) in relation "u"`},
		{`insert into u values (9,7)`, `insert into u values (9,7) on conflict (k) do nothing`,
			`while inserting index tuple (0,7) in relation "u"`},
		{`insert into u values (9,7)`, `insert into u values (9,7) on conflict (k) do update set b = 1`,
			`while inserting index tuple (0,8) in relation "u"`},
		{`select * from u where k=1 for share`, `insert into u values (1,7) on conflict (k) do update set b = 1`,
			`while locking tuple (0,1) in relation "u"`},
		{`insert into x values (9)`, `insert into x values (9)`,
			`while checking exclusion constraint on tuple (0,2) in relation "x"`},
		{`delete from x where r=1`, `insert into x values (1)`,
			`while checking exclusion constraint on tuple (0,1) in relation "x"`},
		{`delete from p where id=1`, `insert into c values (1, null)`,
			`while locking tuple (0,1) in relation "p"
SQL statement "SELECT 1 FROM ONLY "public"."p" x WHERE "id" OPERATOR(pg_catalog.=) $1 FOR KEY SHARE OF x"`},
		{`delete from p where id=1`, `insert into c values (null, 'a')`,
			`while locking tuple (0,1) in relation "p"
SQL statement "SELECT 1 FROM ONLY "public"."p" x WHERE "v"::pg_catalog.text OPERATOR(pg_catalog.=) $1::pg_catalog.text FOR KEY SHARE OF x"`},
		{`update c set v = 'a' where a=2`, `delete from p where id = 2`,
			`while deleting tuple (0,1) in relation "c"
SQL statement "DELETE FROM ONLY "public"."c" WHERE $1 OPERATOR(pg_catalog.=) "a""`},
		{`update c set v = 'a' where a=2`, `update p set id = 7 where id = 2`,
			`while updating tuple (0,1) in relation "c"
SQL statement "UPDATE ONLY "public"."c" SET "a" = $1 WHERE $2 OPERATOR(pg_catalog.=) "a""`},
		{`update tg set a=2`, `update tg set a=3`,
			`while locking tuple (0,1) in relation "tg"`},
		{`update tg set a=2`, `delete from tg`,
			`while locking tuple (0,1) in relation "tg"`},
		{`update u set b=2 where k=1`, `do $$ begin update u set b=3 where k=1; end $$`,
			`while updating tuple (0,1) in relation "u"
SQL statement "update u set b=3 where k=1"
PL/pgSQL function inline_code_block line 1 at SQL statement`},
		{`update u set b=2 where k=1`, `merge into u using (values (1)) v(i) on k=i when matched then update set b=5`,
			`while updating tuple (0,1) in relation "u"`},
	} {
		holder, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := holder.ExecContext(ctx, tc.hold); err != nil {
			t.Fatalf("%s: %v", tc.hold, err)
		}
		_, err = waiter.ExecContext(ctx, tc.wait)
		if rerr := holder.Rollback(); rerr != nil {
			t.Fatal(rerr)
		}
		var pe *pq.Error
		if !errors.As(err, &pe) || pe.Code != "55P03" || pe.Position != "" || pe.Where != tc.want {
			t.Errorf("%s, while %s: %v\ncontext\n%s\nwant\n%s", tc.wait, tc.hold, err, where(pe), tc.want)
		}
	}
}

func where(e *pq.Error) string {
	if e == nil {
		return ""
	}
	return e.Where
}
