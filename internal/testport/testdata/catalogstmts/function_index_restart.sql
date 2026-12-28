-- Indexes on functions, operators and operator classes of users are the same after a
-- restart: unique, used by scans, and shown without their default operator class.
create function f(text) returns text immutable language plpgsql as 'begin return $1; end';
create function fs(text) returns text immutable language sql as 'select lower($1)';
create function fi(int) returns int immutable language plpgsql as 'begin return $1; end';
create table e2 (k text, v int); create unique index e2i on e2 (f(k), ((v + 1)));
create table e3 (k text, v int); create unique index e3i on e3 (fs(k)) where v > 0;
create table e4 (k text, v int); create unique index e4i on e4 (fi(v)); create index e4n on e4 (f(k)); create unique index e4c on e4 (lower(k), (v + 1 + 1));
insert into e2 values ('a', 1); update e2 set v = 5; insert into e2 values ('b', 5); insert into e3 values ('A', 1); insert into e4 select 'k' || g, g from generate_series(1, 50) g;
create domain dint as int check (value < 1000); create type en as enum ('x', 'y', 'z'); create type ct as (a int, b text);
create function fd(int) returns dint immutable language plpgsql as 'begin return $1; end';
create function fe(int) returns en immutable language plpgsql as 'begin return case $1 % 3 when 0 then ''x'' when 1 then ''y'' else ''z'' end; end';
create function fa(int) returns int[] immutable language plpgsql as 'begin return array[$1, 1]; end';
create function fn(int) returns numeric immutable language plpgsql as 'begin return $1 / 2.0; end';
create function fv(text) returns varchar immutable language plpgsql as 'begin return $1; end';
create function fc(ct) returns text immutable language plpgsql as 'begin return $1.b; end'; create cast (ct as text) with function fc(ct);
create function fop(int, int) returns int immutable language sql as 'select $1 * 10 + $2'; create operator ### (leftarg = int, rightarg = int, function = fop);
create function rcmp(int, int) returns int immutable language sql as 'select case when $1 > $2 then -1 when $1 < $2 then 1 else 0 end';
create operator class rint_ops for type int using btree as operator 1 >, operator 2 >=, operator 3 =, operator 4 <=, operator 5 <, function 1 rcmp(int, int);
create table g (a int, k text, c ct); insert into g select x, 'k' || x, row(x, 'c' || x)::ct from generate_series(1, 30) x;
create unique index g1 on g (fd(a)); create unique index g2 on g (fe(a), a); create unique index g3 on g (fa(a)); create unique index g4 on g (fn(a) desc nulls last);
create unique index g5 on g (fv(k)); create unique index g6 on g ((c::text)); create unique index g7 on g ((a ### 1)); create unique index g8 on g (a rint_ops);
create unique index g9 on g (f(k) text_pattern_ops); create unique index g10 on g (f(k) collate "C"); create unique index g11 on g (fi(a) rint_ops); create unique index g12 on g (f(k) text_ops, a int4_ops);
create table p (a int, k text) partition by range (a); create table p1 partition of p for values from (0) to (100); create table p2 partition of p for values from (100) to (200);
create unique index pf on p1 (fi(a)); create index pk on p (f(k)); insert into p select x, 'k' || x from generate_series(1, 150) x;
create table q (a int, k text, v text, constraint qe exclude (k with =)); insert into q values (1, 'a');
analyze;
create database fir2;
\c fir2
create function rcmp(int, int) returns int immutable language sql as 'select case when $1 > $2 then -1 when $1 < $2 then 1 else 0 end';
create operator class rint_ops for type int using btree as operator 1 >, operator 2 >=, operator 3 =, operator 4 <=, operator 5 <, function 1 rcmp(int, int);
create table a1 (a int); insert into a1 select x from generate_series(1, 30) x; create index on a1 (a rint_ops);
create table a2 (a int); insert into a2 select x from generate_series(1, 30) x; create unique index on a2 (a rint_ops);
create table a3 (a int); create unique index on a3 (a rint_ops); insert into a3 select x from generate_series(1, 30) x;
\c postgres
create table a1 (a int); insert into a1 select x from generate_series(1, 30) x; create index on a1 (a rint_ops);
create table a2 (a int); insert into a2 select x from generate_series(1, 30) x; create unique index on a2 (a rint_ops);
create table a3 (a int); create unique index on a3 (a rint_ops); insert into a3 select x from generate_series(1, 30) x;
set enable_seqscan = off; select count(*) from a1 where a > 25; select count(*) from a1 where a < 5; select a from a1 where a = 7; select count(*) from a2 where a > 25; select count(*) from a2 where a < 5; select a from a2 where a = 7; select count(*) from a3 where a > 25; select count(*) from a3 where a < 5; select a from a3 where a = 7;
drop database fir2;
\restart
set enable_seqscan = off; select count(*) from a1 where a > 25; select count(*) from a1 where a < 5; select a from a1 where a = 7; select count(*) from a2 where a > 25; select count(*) from a2 where a < 5; select a from a2 where a = 7; select count(*) from a3 where a > 25; select count(*) from a3 where a < 5; select a from a3 where a = 7;
reset all;
select pg_get_indexdef(c::regclass) from unnest(array['e2i','e3i','e4i','e4n','e4c']) c;
insert into e2 values ('a', 5);
insert into e2 values ('a', 5) on conflict (f(k), (v + 1)) do nothing returning *;
insert into e2 values ('a', 5) on conflict (f(k), (v + 1)) do update set v = 6 returning *;
insert into e2 values ('a', 6) on conflict do nothing returning *;
update e2 set k = 'a', v = 6 where k = 'b';
\copy e2 from program 'echo a,6' csv
insert into e3 values ('a', 1);
insert into e3 values ('a', 1) on conflict (fs(k)) where v > 0 do nothing returning *;
insert into e4 values ('k1', 1);
insert into e4 values ('k1', 7) on conflict (fi(v)) do nothing returning *;
insert into e4 values ('K9', 9) on conflict (lower(k), (v + 1 + 1)) do nothing returning *;
merge into e4 using (values (3)) s(x) on false when not matched then insert values ('z', x);
select * from e2; select * from e3; select count(*), count(distinct v) from e4;
set enable_seqscan = off; explain (costs off) select * from e4 where f(k) = 'k7'; select * from e4 where f(k) = 'k7'; explain (costs off) select * from e4 where fi(v) = 7; select * from e4 where fi(v) = 7;
set enable_seqscan = on; set enable_indexscan = off; set enable_bitmapscan = off; select * from e4 where f(k) = 'k7'; select * from e4 where fi(v) = 7;
reset all;
select pg_get_indexdef(indexrelid) from pg_index where indrelid in ('g'::regclass, 'p'::regclass, 'p1'::regclass, 'q'::regclass) order by indexrelid::regclass::text;
insert into g values (100, 'k5'); insert into g values (100, 'k5') on conflict (fv(k)) do nothing returning *; insert into g values (100, 'k5') on conflict (f(k)) do nothing returning *;
insert into g select 5, 'new', row(1, 'new')::ct on conflict (fd(a)) do nothing returning a; insert into g select 5, 'new', row(1, 'new')::ct on conflict (fa(a)) do update set k = 'upd' returning a, k;
insert into g select 5, 'new', row(1, 'new')::ct on conflict (fn(a)) do nothing returning a; insert into g select 200, 'new', row(1, 'c7')::ct on conflict ((c::text)) do nothing returning a;
insert into g select 5, 'new2', row(1, 'new')::ct on conflict ((a ### 1)) do nothing returning a; insert into g select 5, 'new2', row(1, 'new')::ct on conflict (a rint_ops) do nothing returning a;
insert into g values (300, 'n300', row(3, 'n300')::ct); insert into g values (300, 'n301', row(3, 'n301')::ct); update g set k = 'k9' where a = 300;
insert into q values (2, 'a'); insert into q values (2, 'a') on conflict on constraint qe do nothing returning *;
insert into p values (7, 'x'); insert into p1 values (7, 'x') on conflict (fi(a)) do nothing returning *;
set enable_seqscan = off;
select a from g where fd(a) = 7; select a from g where fe(a) = 'x' and a = 9; select a from g where fa(a) = '{8,1}'; select a from g where fn(a) = 4.5;
select a from g where fv(k) = 'k8'; select a from g where c::text = 'c8'; select a from g where a ### 1 = 81; select a from g where f(k) = 'k8'; explain (costs off) select a from g order by fn(a) desc nulls last limit 3; select a from g order by fn(a) desc nulls last limit 3;
select a from g where a > 25 order by a; explain (costs off) select * from p where f(k) = 'k120'; select * from p where f(k) = 'k120'; select count(*) from g where fd(a) < 20;
reset all; select count(*) from g where fd(a) < 20; 
alter function f(text) rename to f_new; alter function fi(int) set schema public; create or replace function fs(text) returns text immutable language sql as 'select upper($1)';
insert into e4 values ('k1', 1) on conflict (fi(v)) do nothing returning *; insert into g values (400, 'k5') on conflict (f_new(k)) do nothing returning a;
\restart
select pg_get_indexdef(indexrelid) from pg_index where indrelid in ('g'::regclass, 'e2'::regclass, 'e4'::regclass) order by indexrelid::regclass::text;
insert into g values (400, 'k5') on conflict (f_new(k)) do nothing returning a; insert into e2 select k, v from e2 limit 1; reindex table g; reindex table e2;
insert into g values (400, 'k5') on conflict (f_new(k)) do update set c = null returning a; select count(*) from g where a > 25;
