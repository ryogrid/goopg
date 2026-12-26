package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

const withModifyTables = `create table l(a text, b int); create table f(a text, b int); create table u(id int primary key, c int);
create table p(k int, v text) partition by range(k); create table p1 partition of p for values from (0) to (10); create table p2 partition of p for values from (10) to (20);
create table log(n serial, what text);
create function note() returns trigger language plpgsql as $$ begin
insert into log(what) values (tg_table_name || ' ' || tg_op || ' ' || tg_when || ' ' || (select count(*) from f));
if tg_op = 'DELETE' then return old; end if; return new; end $$;
create trigger lb before insert or update or delete on l for each row execute function note();
create trigger la after insert or update or delete on l for each row execute function note();
create trigger ls after insert or update or delete on l for each statement execute function note();
create trigger fb before insert on f for each row execute function note();
insert into l values ('1', 1), ('2', 2), ('3', 3); insert into u values (1, 1); insert into p select i, 'x' from generate_series(1, 4) i; truncate f, log;
`

// The main query, and the triggers that it fires, see the rows that a
// data-modifying WITH query has changed so far. The queries changed all their
// rows before the main query got the first. The answers are PostgreSQL's.
func TestPort_WithModifiesRowByRow(t *testing.T) {
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "withrows")
	n.AppendConf("autovacuum = off")
	n.Start()
	defer n.Stop(tapnode.StopImmediate)
	n.SafePSQL("postgres", withModifyTables)
	for _, c := range []struct{ sql, want string }{
		{"with t as (insert into l values ('A', 4), ('B', 5) returning *) insert into f select * from t", "; l INSERT BEFORE 0, f INSERT BEFORE 0, l INSERT BEFORE 1, f INSERT BEFORE 1, l INSERT AFTER 2, l INSERT AFTER 2, l INSERT AFTER 2"},
		{"with t as (update l set b = b + 100 returning *) insert into f select * from t", "; l UPDATE BEFORE 2, f INSERT BEFORE 2, l UPDATE BEFORE 3, f INSERT BEFORE 3, l UPDATE BEFORE 4, f INSERT BEFORE 4, l UPDATE BEFORE 5, f INSERT BEFORE 5, l UPDATE BEFORE 6, f INSERT BEFORE 6, l UPDATE AFTER 7, l UPDATE AFTER 7, l UPDATE AFTER 7, l UPDATE AFTER 7, l UPDATE AFTER 7, l UPDATE AFTER 7"},
		{"with t as (delete from l where b > 102 returning *) insert into f select * from t", "; l DELETE BEFORE 7, f INSERT BEFORE 7, l DELETE BEFORE 8, f INSERT BEFORE 8, l DELETE BEFORE 9, f INSERT BEFORE 9, l DELETE AFTER 10, l DELETE AFTER 10, l DELETE AFTER 10, l DELETE AFTER 10"},
		{"with t as (merge into l using (values ('1', 5), ('Z', 6)) v(a, b) on l.a = v.a when matched then update set b = v.b when not matched then insert values (v.a, v.b) returning l.*) insert into f select * from t", "; l UPDATE BEFORE 10, f INSERT BEFORE 10, l INSERT BEFORE 11, f INSERT BEFORE 11, l UPDATE AFTER 12, l INSERT AFTER 12, l UPDATE AFTER 12, l INSERT AFTER 12"},
		{"with t as (insert into u values (1, 5), (2, 6), (3, 7) on conflict (id) do update set c = u.c + excluded.c returning *) insert into f select id, c from t", "; f INSERT BEFORE 12, f INSERT BEFORE 13, f INSERT BEFORE 14"},
		{"with t as (update p set k = (k + 8) % 20 where k % 2 = 0 returning *) insert into f select v, k from t", "; f INSERT BEFORE 15, f INSERT BEFORE 16"},
		{"with t as (update l set b = b + 1 returning *), u as (insert into f select * from t returning *) select * from u limit 1", "2|103; l UPDATE BEFORE 17, f INSERT BEFORE 17, l UPDATE BEFORE 18, f INSERT BEFORE 18, l UPDATE BEFORE 19, f INSERT BEFORE 19, l UPDATE AFTER 20, l UPDATE AFTER 20, l UPDATE AFTER 20, l UPDATE AFTER 20"},
		{"with t as (update l set b = b + 1 returning *) select a, (select count(*) from t) from t limit 1", "2|3; l UPDATE BEFORE 20, l UPDATE BEFORE 20, l UPDATE BEFORE 20, l UPDATE AFTER 20, l UPDATE AFTER 20, l UPDATE AFTER 20, l UPDATE AFTER 20"},
		{"with t as (update l set b = b + 1) select 1", "1; l UPDATE BEFORE 20, l UPDATE BEFORE 20, l UPDATE BEFORE 20, l UPDATE AFTER 20, l UPDATE AFTER 20, l UPDATE AFTER 20, l UPDATE AFTER 20"},
		{"with t as (update l set b = b + 1 returning *) select n, (select sum(b) from t where t.b > n) from generate_series(1, 2) n", "1|125\n2|125; l UPDATE BEFORE 20, l UPDATE BEFORE 20, l UPDATE BEFORE 20, l UPDATE AFTER 20, l UPDATE AFTER 20, l UPDATE AFTER 20, l UPDATE AFTER 20"},
		{"with a as (insert into f values ('a', 1)), b as (insert into f values ('b', 2) returning a), c as (insert into f values ('c', 3)) select * from b", "b; f INSERT BEFORE 20, f INSERT BEFORE 21, f INSERT BEFORE 22"},
	} {
		got := n.SafePSQL("postgres", c.sql) + "; " + n.SafePSQL("postgres", "select string_agg(what, ', ' order by n) from log; truncate log")
		if got != c.want {
			t.Errorf("%s: %s, want %s", c.sql, got, c.want)
		}
	}
	// An error between two rows leaves nothing behind.
	const sum = "select (select sum(b) from l), (select count(*) from l), (select count(*) from f), (select count(*) from log)"
	before := n.SafePSQL("postgres", sum)
	if out, err := n.PSQL("postgres", "with t as (update l set b = b + 1 returning *) select 1 / (b - (select b + 1 from l where a = 'Z')) from t"); err == nil {
		t.Errorf("no error: %s", out)
	}
	if got := n.SafePSQL("postgres", sum); got != before {
		t.Errorf("after the error %s, want %s", got, before)
	}
}
