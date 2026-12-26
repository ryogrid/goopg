package testport

import "testing"

// A table, column, index or constraint that a foreign key refers to is not
// dropped without CASCADE, and with it the foreign key goes too. goopg dropped
// it and kept the key, which then checked nothing. The texts are PostgreSQL's.
func TestPort_DropReferencedKey(t *testing.T) {
	c := userTypeCluster(t, "drop_referenced_key")
	userTypeSteps(t, c, [][2]string{
		{`create table p (id int primary key, u int unique, w int)`, ""},
		{`create unique index pw on p (w)`, ""},
		{`create table c1 (a int references p, b int references p (u), w int references p (w), constraint k unique (a))`, ""},
		{`create table c2 (a int references p)`, ""},
		{`insert into p values (1, 1, 1)`, ""},
		{`drop table p`, "constraint c1_a_fkey on table c1 depends on table p\nconstraint c1_b_fkey on table c1 depends on table p\nconstraint c1_w_fkey on table c1 depends on table p\nconstraint c2_a_fkey on table c2 depends on table p"},
		{`alter table p drop constraint p_pkey`, "constraint c1_a_fkey on table c1 depends on index p_pkey"},
		{`alter table p drop constraint p_u_key`, "constraint c1_b_fkey on table c1 depends on index p_u_key"},
		{`drop index pw`, "constraint c1_w_fkey on table c1 depends on index pw"},
		{`alter table p drop column u`, "constraint c1_b_fkey on table c1 depends on column u of table p"},
		{`insert into c1 values (2, 1, 1)`, `violates foreign key constraint "c1_a_fkey"`},
		{`drop index pw cascade`, ""},
		{`alter table p drop column u cascade`, ""},
		{`begin; alter table p drop constraint p_pkey cascade; insert into c2 values (5); rollback`, ""},
		{`insert into c2 values (5)`, `violates foreign key constraint "c2_a_fkey"`},
		{`begin; drop table p cascade; insert into c2 values (5); rollback`, ""},
		{`insert into c2 values (5)`, `violates foreign key constraint "c2_a_fkey"`},
		{`drop table c2, p`, "constraint c1_a_fkey on table c1 depends on table p"},

		// Tables that go together, in any order and in one transaction.
		{`create table a (id int primary key, n int references a); create table b (x int references a)`, ""},
		{`drop table a, b`, ""},
		{`create table a (id int primary key); create table b (x int references a)`, ""},
		{`begin; drop table b; drop table a; commit`, ""},

		{`create table pt (id int primary key) partition by range (id); create table pt1 partition of pt for values from (0) to (9); create table fp (a int references pt)`, ""},
		{`drop table pt1`, "constraint fp_a_fkey on table fp depends on table pt1"},
		{`drop table pt`, "constraint fp_a_fkey on table fp depends on table pt"},
		{`drop table pt1 cascade`, ""},
		{`insert into fp values (7)`, ""},

		{`create table s1 (a serial, b int); create table s2 (a int default nextval('s1_a_seq'))`, ""},
		{`drop table s1`, "default value for column a of table s2 depends on sequence s1_a_seq"},
		{`drop sequence s1_a_seq cascade`, ""},
		{`insert into s1 (b) values (1)`, `null value in column "a"`},
		{`insert into s2 default values`, ""},

		{`create table g (a int primary key, b text, d int); create view gv as select a, b from g group by a; create view gn as select a, max(b) from g group by a`, ""},
		{`alter table g drop constraint g_pkey`, "view gv depends on constraint g_pkey on table g"},

		// The key of two columns has both in its name.
		{`create table m (a int, b int, primary key (a, b)); create table mr (x int, y int, foreign key (x, y) references m, foreign key (x, y) references m)`, ""},
	})
	userTypeRestarts(t, c, func(when string) {
		userTypeWant(t, c, when, [][2]string{
			{`select conrelid::regclass, conname from pg_constraint where contype = 'f' order by 2`, "c1|c1_a_fkey\nc2|c2_a_fkey\nmr|mr_x_y_fkey\nmr|mr_x_y_fkey1"},
			{`select attrelid::regclass, attname from pg_attribute where atthasdef and attrelid >= 16384 order by 1, 2`, ""},
		})
		userTypeSteps(t, c, [][2]string{
			{`drop table p`, "constraint c1_a_fkey on table c1 depends on table p\nconstraint c2_a_fkey on table c2 depends on table p"},
			{`alter table g drop constraint g_pkey`, "view gv depends on constraint g_pkey on table g"},
			{`insert into c2 values (5)`, `violates foreign key constraint "c2_a_fkey"`},
		})
	})
	userTypeSteps(t, c, [][2]string{
		{`alter table g drop constraint g_pkey cascade`, ""},
		{`select * from gn`, ""},
		{`select * from gv`, `relation "gv" does not exist`},
	})
}

// DROP DEFAULT of a serial column did nothing, SET and DROP DEFAULT stayed after
// ROLLBACK and did not reach the partitions.
func TestPort_ColumnDefaultChanges(t *testing.T) {
	c := userTypeCluster(t, "column_default_changes")
	userTypeSteps(t, c, [][2]string{
		{`create table s (a serial, b int default 1, i int generated always as identity, g int generated always as (1) stored)`, ""},
		{`alter table s alter a drop default`, ""},
		{`insert into s (b) values (1)`, `null value in column "a"`},
		{`begin; alter table s alter b set default 9; rollback`, ""},
		{`insert into s (a) values (1)`, ""},
		{`alter table s alter i drop default`, `column "i" of relation "s" is an identity column`},
		{`alter table s alter g set default 1`, `column "g" of relation "s" is a generated column`},
		{`create table p (a int default 1, b int) partition by range (b); create table p1 partition of p for values from (0) to (9)`, ""},
		{`alter table p alter a set default 42`, ""},
		{`insert into p1 (b) values (1)`, ""},
		{`alter table only p alter a set default 43`, ""},
	})
	userTypeRestarts(t, c, func(when string) {
		userTypeSteps(t, c, [][2]string{{`insert into p1 (b) values (2)`, ""}, {`insert into s (b) values (1)`, `null value in column "a"`}})
		userTypeWant(t, c, when, [][2]string{
			{`select a, b from s`, "1|1"},
			{`select distinct a from p1`, "42"},
		})
	})
}

// DROP VIEW and DROP MATERIALIZED VIEW dropped a relation that other views read.
func TestPort_DropViewInUse(t *testing.T) {
	c := userTypeCluster(t, "drop_view_in_use")
	userTypeSteps(t, c, [][2]string{
		{`create table t (a int primary key); create view v1 as select * from t; create view v2 as select * from v1; create materialized view m1 as select * from v2; create materialized view m2 as select * from m1`, ""},
		{`create view v3 as select 1 as x where exists (select from m1); create view v4 as with t as (select 1 as q) select * from t`, ""},
		{`create view v5 as select 1 as a; create table tv (r v5, z int)`, ""},
		{`drop view v1`, "cannot drop view v1 because other objects depend on it\nDETAIL:  view v2 depends on view v1\nmaterialized view m1 depends on view v2"},
		{`drop materialized view m1`, "materialized view m2 depends on materialized view m1\nview v3 depends on materialized view m1"},
		{`drop view v5`, "column r of table tv depends on type v5"},
		{`drop view m1`, `"m1" is not a view`},
		{`begin; drop view v1 cascade; rollback`, ""},
		{`select * from m2, v3`, ""},
		{`drop view v1 cascade`, "drop cascades to view v2"},
		{`drop table t`, ""}, // v4 reads its own t
		{`select * from v4`, ""},
	})
	userTypeRestarts(t, c, func(when string) {
		userTypeWant(t, c, when, [][2]string{{`select relname from pg_class where oid >= 16384 and relkind in ('r', 'v', 'm') order by 1`, "tv\nv4\nv5"}})
	})
}
