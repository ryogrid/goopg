-- a nested sublink reads the table of its own level, whatever the levels above call theirs
set client_min_messages=warning;
create extension postgres_fdw;
DO $$ BEGIN
  EXECUTE format('CREATE SERVER lb FOREIGN DATA WRAPPER postgres_fdw OPTIONS (host ''127.0.0.1'', port %L, dbname %L)', current_setting('port'), current_database());
  EXECUTE format('CREATE USER MAPPING FOR CURRENT_USER SERVER lb OPTIONS (user %L, password_required ''false'')', current_user);
END $$;
create schema plain;
create table plain.t(a int, b int); insert into plain.t values (1,5), (1,6), (2,7), (3,null);
create table plain.u(b int); insert into plain.u values (5);
create table plain.v(a int, c int); insert into plain.v values (1,5), (2,6), (3,5);
create schema parts;
create table parts.t(a int, b int) partition by list (a);
create table parts.t1 partition of parts.t for values in (1); create table parts.t2 partition of parts.t default;
insert into parts.t select * from plain.t;
create table parts.u(b int) partition by range (b);
create table parts.u1 partition of parts.u for values from (0) to (5); create table parts.u2 partition of parts.u default;
insert into parts.u select * from plain.u;
create table parts.v(a int, c int) partition by list (a);
create table parts.v1 partition of parts.v for values in (1); create table parts.v2 partition of parts.v default;
insert into parts.v select * from plain.v;
create schema remote;
import foreign schema plain from server lb into remote;
-- the tables are plain
set search_path = plain;
select * from t where a = any (select a from t where exists (select 1 from u where u.b = t.b)) order by a, b;
select * from t where a in (select a from t where not exists (select 1 from u where u.b = t.b)) order by a, b;
select * from t where a not in (select a from t where exists (select 1 from u where u.b = t.b)) order by a, b;
select * from t where a not in (select a from t where not exists (select 1 from u where u.b = t.b)) order by a, b;
select * from t where a in (select a from t where b in (select b from u where u.b = t.b)) order by a, b;
select * from t where a in (select a from t where b not in (select b from u where u.b = t.b)) order by a, b;
select * from t where exists (select 1 from t x where x.a = t.a and exists (select 1 from u where u.b = x.b)) order by a, b;
select * from t x where exists (select 1 from t where t.a = x.a and exists (select 1 from u where u.b = t.b)) order by a, b;
select * from t x where exists (select 1 from t where t.a = x.a and exists (select 1 from u where u.b = x.b)) order by a, b;
select * from t x where exists (select 1 from t where t.a = x.a and not exists (select 1 from u where u.b = x.b)) order by a, b;
select * from t where exists (select 1 from t where b = 5 and exists (select 1 from u where u.b = t.b)) order by a, b;
-- three levels of one name
select * from t where a in (select a from t where a in (select a from t where exists (select 1 from u where u.b = t.b))) order by a, b;
select * from t where a in (select a from t where exists (select 1 from t x where x.a = t.a and exists (select 1 from u where u.b = x.b))) order by a, b;
select * from t where a in (select a from t where a in (select a from t where not exists (select 1 from t where t.b = 7 and exists (select 1 from u where u.b = t.b - 2)))) order by a, b;
select * from t where b in (select b from t where exists (select 1 from t x where x.a = t.a and x.b <> t.b and exists (select 1 from u where u.b = t.b))) order by a, b;
-- columns without their table, found in both
select * from t where b in (select c from v where exists (select 1 from u where u.b = a + 4)) order by a, b;
select * from t where exists (select 1 from v where c = t.b and exists (select 1 from u where u.b = a + 4)) order by a, b;
select * from t where exists (select 1 from v where c = t.b and not exists (select 1 from u where u.b = a + 4)) order by a, b;
select * from t where exists (select 1 from v where c = t.b and exists (select 1 from u where u.b = t.a + 4)) order by a, b;
-- aliases that are the name of another table
select * from t u where a in (select a from t where exists (select 1 from u where u.b = t.b)) order by a, b;
select * from t where a in (select t.a from v u, t where u.a = t.a and exists (select 1 from u v where v.b = u.c)) order by a, b;
select * from v t where a in (select a from t where exists (select 1 from u where u.b = t.b)) order by a, c;
select * from t v where a in (select a from v where exists (select 1 from u where u.b = v.c)) order by a, b;
-- scalar sublinks
select * from t where a = (select min(a) from t where exists (select 1 from u where u.b = t.b)) order by a, b;
select a, b, (select count(*) from t where a in (select a from t where exists (select 1 from u where u.b = t.b))) from t order by a, b;
select a, b, (select count(*) from t x where x.a = t.a and exists (select 1 from u where u.b = x.b)) from t order by a, b;
select * from t where a in (select a from t where b = (select max(b) from u where u.b = t.b)) order by a, b;
select * from t where a in (select a from t where exists (select 1 from u where u.b = (select t.b))) order by a, b;
-- LATERAL
select t.a, t.b, s.a from t, lateral (select a from t where exists (select 1 from u where u.b = t.b)) s order by 1, 2, 3;
select t.a, t.b, s.b from t, lateral (select b from t x where x.a = t.a and x.a in (select a from t where exists (select 1 from u where u.b = t.b))) s order by 1, 2, 3;
select * from t where a in (select s.a from t x, lateral (select a from t where t.a = x.a and exists (select 1 from u where u.b = t.b)) s) order by a, b;
-- WITH
with t as (select a, b from t where b < 7) select * from t where a in (select a from t where exists (select 1 from u where u.b = t.b)) order by a, b;
with c as (select * from t) select * from c where a in (select a from c where exists (select 1 from u where u.b = c.b)) order by a, b;
with c as materialized (select * from t) select * from c where a in (select a from c where not exists (select 1 from u where u.b = c.b)) order by a, b;
select * from t where a in (with t as (select a, b + 1 as b from t) select a from t where exists (select 1 from u where u.b = t.b)) order by a, b;
select * from t where a in (with u as (select 7 as b) select a from t where exists (select 1 from u where u.b = t.b)) order by a, b;
-- joins
select t.a, t.b, v.c from t left join v on v.a = t.a and v.a in (select a from t where exists (select 1 from u where u.b = t.b)) order by 1, 2, 3;
select t.a, t.b, v.c from t join v on v.a = t.a where t.a in (select t.a from t join v on v.a = t.a where exists (select 1 from u where u.b = t.b and u.b = v.c)) order by 1, 2, 3;
-- changes
begin; update t set b = 0 where a in (select a from t where exists (select 1 from u where u.b = t.b)); select * from t order by a, b; rollback;
begin; update t set b = 0 where a in (select a from t where not exists (select 1 from u where u.b = t.b)); select * from t order by a, b; rollback;
begin; delete from t where a in (select a from t where exists (select 1 from u where u.b = t.b)); select * from t order by a, b; rollback;
begin; delete from t using v where v.a = t.a and v.a in (select a from t where exists (select 1 from u where u.b = t.b)); select * from t order by a, b; rollback;
-- the tables are partitioned
set search_path = parts;
select * from t where a = any (select a from t where exists (select 1 from u where u.b = t.b)) order by a, b;
select * from t where a in (select a from t where not exists (select 1 from u where u.b = t.b)) order by a, b;
select * from t where a not in (select a from t where exists (select 1 from u where u.b = t.b)) order by a, b;
select * from t where a not in (select a from t where not exists (select 1 from u where u.b = t.b)) order by a, b;
select * from t where a in (select a from t where b in (select b from u where u.b = t.b)) order by a, b;
select * from t where a in (select a from t where b not in (select b from u where u.b = t.b)) order by a, b;
select * from t where exists (select 1 from t x where x.a = t.a and exists (select 1 from u where u.b = x.b)) order by a, b;
select * from t x where exists (select 1 from t where t.a = x.a and exists (select 1 from u where u.b = t.b)) order by a, b;
select * from t x where exists (select 1 from t where t.a = x.a and exists (select 1 from u where u.b = x.b)) order by a, b;
select * from t x where exists (select 1 from t where t.a = x.a and not exists (select 1 from u where u.b = x.b)) order by a, b;
select * from t where exists (select 1 from t where b = 5 and exists (select 1 from u where u.b = t.b)) order by a, b;
-- three levels of one name
select * from t where a in (select a from t where a in (select a from t where exists (select 1 from u where u.b = t.b))) order by a, b;
select * from t where a in (select a from t where exists (select 1 from t x where x.a = t.a and exists (select 1 from u where u.b = x.b))) order by a, b;
select * from t where a in (select a from t where a in (select a from t where not exists (select 1 from t where t.b = 7 and exists (select 1 from u where u.b = t.b - 2)))) order by a, b;
select * from t where b in (select b from t where exists (select 1 from t x where x.a = t.a and x.b <> t.b and exists (select 1 from u where u.b = t.b))) order by a, b;
-- columns without their table, found in both
select * from t where b in (select c from v where exists (select 1 from u where u.b = a + 4)) order by a, b;
select * from t where exists (select 1 from v where c = t.b and exists (select 1 from u where u.b = a + 4)) order by a, b;
select * from t where exists (select 1 from v where c = t.b and not exists (select 1 from u where u.b = a + 4)) order by a, b;
select * from t where exists (select 1 from v where c = t.b and exists (select 1 from u where u.b = t.a + 4)) order by a, b;
-- aliases that are the name of another table
select * from t u where a in (select a from t where exists (select 1 from u where u.b = t.b)) order by a, b;
select * from t where a in (select t.a from v u, t where u.a = t.a and exists (select 1 from u v where v.b = u.c)) order by a, b;
select * from v t where a in (select a from t where exists (select 1 from u where u.b = t.b)) order by a, c;
select * from t v where a in (select a from v where exists (select 1 from u where u.b = v.c)) order by a, b;
-- scalar sublinks
select * from t where a = (select min(a) from t where exists (select 1 from u where u.b = t.b)) order by a, b;
select a, b, (select count(*) from t where a in (select a from t where exists (select 1 from u where u.b = t.b))) from t order by a, b;
select a, b, (select count(*) from t x where x.a = t.a and exists (select 1 from u where u.b = x.b)) from t order by a, b;
select * from t where a in (select a from t where b = (select max(b) from u where u.b = t.b)) order by a, b;
select * from t where a in (select a from t where exists (select 1 from u where u.b = (select t.b))) order by a, b;
-- LATERAL
select t.a, t.b, s.a from t, lateral (select a from t where exists (select 1 from u where u.b = t.b)) s order by 1, 2, 3;
select t.a, t.b, s.b from t, lateral (select b from t x where x.a = t.a and x.a in (select a from t where exists (select 1 from u where u.b = t.b))) s order by 1, 2, 3;
select * from t where a in (select s.a from t x, lateral (select a from t where t.a = x.a and exists (select 1 from u where u.b = t.b)) s) order by a, b;
-- WITH
with t as (select a, b from t where b < 7) select * from t where a in (select a from t where exists (select 1 from u where u.b = t.b)) order by a, b;
with c as (select * from t) select * from c where a in (select a from c where exists (select 1 from u where u.b = c.b)) order by a, b;
with c as materialized (select * from t) select * from c where a in (select a from c where not exists (select 1 from u where u.b = c.b)) order by a, b;
select * from t where a in (with t as (select a, b + 1 as b from t) select a from t where exists (select 1 from u where u.b = t.b)) order by a, b;
select * from t where a in (with u as (select 7 as b) select a from t where exists (select 1 from u where u.b = t.b)) order by a, b;
-- joins
select t.a, t.b, v.c from t left join v on v.a = t.a and v.a in (select a from t where exists (select 1 from u where u.b = t.b)) order by 1, 2, 3;
select t.a, t.b, v.c from t join v on v.a = t.a where t.a in (select t.a from t join v on v.a = t.a where exists (select 1 from u where u.b = t.b and u.b = v.c)) order by 1, 2, 3;
-- changes
begin; update t set b = 0 where a in (select a from t where exists (select 1 from u where u.b = t.b)); select * from t order by a, b; rollback;
begin; update t set b = 0 where a in (select a from t where not exists (select 1 from u where u.b = t.b)); select * from t order by a, b; rollback;
begin; delete from t where a in (select a from t where exists (select 1 from u where u.b = t.b)); select * from t order by a, b; rollback;
begin; delete from t using v where v.a = t.a and v.a in (select a from t where exists (select 1 from u where u.b = t.b)); select * from t order by a, b; rollback;
-- the tables are foreign
set search_path = remote;
select * from t where a = any (select a from t where exists (select 1 from u where u.b = t.b)) order by a, b;
select * from t where a in (select a from t where not exists (select 1 from u where u.b = t.b)) order by a, b;
select * from t where a not in (select a from t where exists (select 1 from u where u.b = t.b)) order by a, b;
select * from t where a not in (select a from t where not exists (select 1 from u where u.b = t.b)) order by a, b;
select * from t where a in (select a from t where b in (select b from u where u.b = t.b)) order by a, b;
select * from t where a in (select a from t where b not in (select b from u where u.b = t.b)) order by a, b;
select * from t where exists (select 1 from t x where x.a = t.a and exists (select 1 from u where u.b = x.b)) order by a, b;
select * from t x where exists (select 1 from t where t.a = x.a and exists (select 1 from u where u.b = t.b)) order by a, b;
select * from t x where exists (select 1 from t where t.a = x.a and exists (select 1 from u where u.b = x.b)) order by a, b;
select * from t x where exists (select 1 from t where t.a = x.a and not exists (select 1 from u where u.b = x.b)) order by a, b;
select * from t where exists (select 1 from t where b = 5 and exists (select 1 from u where u.b = t.b)) order by a, b;
-- three levels of one name
select * from t where a in (select a from t where a in (select a from t where exists (select 1 from u where u.b = t.b))) order by a, b;
select * from t where a in (select a from t where exists (select 1 from t x where x.a = t.a and exists (select 1 from u where u.b = x.b))) order by a, b;
select * from t where a in (select a from t where a in (select a from t where not exists (select 1 from t where t.b = 7 and exists (select 1 from u where u.b = t.b - 2)))) order by a, b;
select * from t where b in (select b from t where exists (select 1 from t x where x.a = t.a and x.b <> t.b and exists (select 1 from u where u.b = t.b))) order by a, b;
-- columns without their table, found in both
select * from t where b in (select c from v where exists (select 1 from u where u.b = a + 4)) order by a, b;
select * from t where exists (select 1 from v where c = t.b and exists (select 1 from u where u.b = a + 4)) order by a, b;
select * from t where exists (select 1 from v where c = t.b and not exists (select 1 from u where u.b = a + 4)) order by a, b;
select * from t where exists (select 1 from v where c = t.b and exists (select 1 from u where u.b = t.a + 4)) order by a, b;
-- aliases that are the name of another table
select * from t u where a in (select a from t where exists (select 1 from u where u.b = t.b)) order by a, b;
select * from t where a in (select t.a from v u, t where u.a = t.a and exists (select 1 from u v where v.b = u.c)) order by a, b;
select * from v t where a in (select a from t where exists (select 1 from u where u.b = t.b)) order by a, c;
select * from t v where a in (select a from v where exists (select 1 from u where u.b = v.c)) order by a, b;
-- scalar sublinks
select * from t where a = (select min(a) from t where exists (select 1 from u where u.b = t.b)) order by a, b;
select a, b, (select count(*) from t where a in (select a from t where exists (select 1 from u where u.b = t.b))) from t order by a, b;
select a, b, (select count(*) from t x where x.a = t.a and exists (select 1 from u where u.b = x.b)) from t order by a, b;
select * from t where a in (select a from t where b = (select max(b) from u where u.b = t.b)) order by a, b;
select * from t where a in (select a from t where exists (select 1 from u where u.b = (select t.b))) order by a, b;
-- LATERAL
select t.a, t.b, s.a from t, lateral (select a from t where exists (select 1 from u where u.b = t.b)) s order by 1, 2, 3;
select t.a, t.b, s.b from t, lateral (select b from t x where x.a = t.a and x.a in (select a from t where exists (select 1 from u where u.b = t.b))) s order by 1, 2, 3;
select * from t where a in (select s.a from t x, lateral (select a from t where t.a = x.a and exists (select 1 from u where u.b = t.b)) s) order by a, b;
-- WITH
with t as (select a, b from t where b < 7) select * from t where a in (select a from t where exists (select 1 from u where u.b = t.b)) order by a, b;
with c as (select * from t) select * from c where a in (select a from c where exists (select 1 from u where u.b = c.b)) order by a, b;
with c as materialized (select * from t) select * from c where a in (select a from c where not exists (select 1 from u where u.b = c.b)) order by a, b;
select * from t where a in (with t as (select a, b + 1 as b from t) select a from t where exists (select 1 from u where u.b = t.b)) order by a, b;
select * from t where a in (with u as (select 7 as b) select a from t where exists (select 1 from u where u.b = t.b)) order by a, b;
-- joins
select t.a, t.b, v.c from t left join v on v.a = t.a and v.a in (select a from t where exists (select 1 from u where u.b = t.b)) order by 1, 2, 3;
select t.a, t.b, v.c from t join v on v.a = t.a where t.a in (select t.a from t join v on v.a = t.a where exists (select 1 from u where u.b = t.b and u.b = v.c)) order by 1, 2, 3;
-- changes
begin; update t set b = 0 where a in (select a from t where exists (select 1 from u where u.b = t.b)); select * from t order by a, b; rollback;
begin; update t set b = 0 where a in (select a from t where not exists (select 1 from u where u.b = t.b)); select * from t order by a, b; rollback;
begin; delete from t where a in (select a from t where exists (select 1 from u where u.b = t.b)); select * from t order by a, b; rollback;
begin; delete from t using v where v.a = t.a and v.a in (select a from t where exists (select 1 from u where u.b = t.b)); select * from t order by a, b; rollback;
-- a LATERAL item in the sublink that reads only the outer query
select * from t where not (a in (select u.b - 4 from u join lateral (select a + 4 as k from v) s on u.b = s.k and t.b = s.k)) order by a, b;
select * from t where not (a in (select v.a from v join lateral (select c as k from v) s on v.c = s.k and t.b = s.k)) order by a, b;
select * from t where not (a in (select v.a from v join lateral (select x.c as k from v x join u on x.c = u.b) s on v.c = s.k and t.b = s.k)) order by a, b;
