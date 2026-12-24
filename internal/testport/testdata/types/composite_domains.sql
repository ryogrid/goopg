-- The fields of composite types keep their domain, also if another schema has a
-- domain or a table of the same name.
create schema a; create schema b;
create domain a.d as int check (value > 0); create domain b.d as int check (value < 0);
create domain dn as numeric(6,2); create domain dt as date; create domain da as int[];
create type ct as (i a.d, j b.d, k b.d[], n dn, t dt, l da);
create table t(c ct);
insert into t values (row(1, 1, null, 1, null, null));
insert into t values ('(1,-1,{1},,,)');
insert into t values ('(-1,-1,,,,)');
insert into t values ('(1,1,,,,)');
insert into t values (row(1, -1, '{-1,-3}', 2.555, '2020-01-02', '{4,5}'));
select abs((c).j), abs((c).k[2]), (c).n * 2, (c).t + 1, (c).l[2], (c).j < -5, (c).n > 10, max((c).n), pg_typeof((c).i), pg_typeof((c).j), pg_typeof((c).k) from t group by c;
select u, abs(u) from t, unnest((c).k) u;
select x.j + 1, abs(x.j) from t, lateral (select (c).*) x;
update t set c.j = 1;
update t set c.j = -5 returning c;
do $$ declare r ct; begin r.j := -1; r.i := 3; r.n := 1.239; raise notice '%', r; end $$;
select 1::b.d;
select (-1)::b.d, pg_typeof((-1)::b.d);
select (-1)::a.d;
select array[1]::b.d[];
-- a table of the same name
create table a.rt (i int, j int); create table rt(x text);
select (row(5, 6)::a.rt).j, row(5, 6)::a.rt, '(7,8)'::a.rt;
select '(7,8)'::rt;
create table h(r a.rt, s a.rt[]);
insert into h(r) values (row(1, 2));
insert into h(r) values ('(1, 2)');
insert into h(s) values (array[row(3, 4)::a.rt]);
insert into h(s) values ('{"(5,6)"}');
update h set r.i = 7;
update h set s[1].j = 8;
select (r).j, (s[1]).j, r, s from h;
select r = row(7,2)::a.rt, r < row(8,1)::a.rt from h;
insert into a.rt values (9,9);
insert into h(r) select t from a.rt t;
copy h(r) from stdin;
(1,2)
\.
copy (select r from h) to stdout;
alter schema a rename to z;
insert into h values (row(1, 2), array[row(3, 4)::z.rt]);
select r, s from h;
-- columns made from a query
create table ctas as select (c).j, (c).k, (c).n, (c).k[1] as k1 from t;
\d ctas
insert into ctas values (1);
insert into ctas values (-1, '{1}');
insert into ctas values (-7, '{-2}', 2.555);
select j, j + 1, k, n * 2 from ctas order by j;
create view v as select (c).j, (c).n, (c).j + 1 as p from t;
\d v
create materialized view mv as select 5::dn as a;
\d mv
