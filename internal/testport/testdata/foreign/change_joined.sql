-- UPDATE, DELETE and SELECT FOR UPDATE that join foreign tables: row marks, target
-- lists and the local plan of a foreign join (epq_path)
SET client_min_messages = warning;
CREATE EXTENSION postgres_fdw;
DO $$ BEGIN
  EXECUTE format('CREATE SERVER lb FOREIGN DATA WRAPPER postgres_fdw OPTIONS (host ''127.0.0.1'', port %L, dbname %L)', current_setting('port'), current_database());
  EXECUTE format('CREATE USER MAPPING FOR CURRENT_USER SERVER lb OPTIONS (user %L, password_required ''false'')', current_user);
END $$;
CREATE SCHEMA r;
SET search_path = r;
-- inheritance trees with a foreign member
create table foo (f1 int, f2 int); create table bar(f1 int, f2 int);
create table loct1 (f1 int, f2 int, f3 int); create table loct2 (f1 int, f2 int, f3 int);
create foreign table foo2 (f3 int) inherits (foo) server lb options (schema_name 'r', table_name 'loct1');
create foreign table bar2 (f3 int) inherits (bar) server lb options (schema_name 'r', table_name 'loct2');
insert into foo values(1,1),(3,3); insert into foo2 values(2,2,2),(4,4,4),(2,2,2); insert into bar values(1,1),(2,2),(3,3),(4,4); insert into bar2 values(3,33,33),(4,44,44);
explain (verbose, costs off) select * from bar where f1 in (select f1 from foo) for update;
select * from bar where f1 in (select f1 from foo);
explain (verbose, costs off) select * from bar where f1 in (select f1 from foo2) for share;
explain (verbose, costs off) select * from only bar where f1 in (select f1 from foo2) for share;
explain (verbose, costs off) select * from only bar where f1 in (select f1 from only foo) for share;
explain (verbose, costs off) update bar set f2 = f2 + 100 where f1 in (select f1 from foo);
create table pt(a int, b int, c text) partition by list(a);
create table pt1 partition of pt for values in (1); create table lpt2(a int, b int, c text);
create foreign table pt2 partition of pt for values in (2) server lb options (schema_name 'r', table_name 'lpt2');
explain (verbose, costs off) update bar set f2 = f2 + 100 where f1 in (select f1 from foo);
explain (verbose, costs off) update bar set f2 = f2 + 100;
explain (verbose, costs off) update bar set f2 = f2 + 100 returning *;
explain (verbose, costs off) update bar set f2 = f2 + 100 returning tableoid::regclass, f1+f2, ctid;
explain (verbose, costs off) delete from bar where f1 < 3 returning f1;
explain (verbose, costs off) delete from bar using foo where bar.f1 = foo.f1 returning bar.*, foo.*;
explain (verbose, costs off) update bar set f2 = random() where f1 = 3;
explain (verbose, costs off) update pt set b = b + 1 where a = 2 returning *;
explain (verbose, costs off) update pt set b = b + 1 returning old.b, new.b;
explain (verbose, costs off) update pt set b = random()*10, c = 'x' where b < 4;
explain (verbose, costs off) update pt set a = 1 where a = 2;
explain (verbose, costs off) delete from pt where b = 3 returning a, tableoid;
-- a foreign target joined with foreign and local tables
create table la(a int, b int, c text); create table lb_(a int, b int, c text); create table lc(a int, b int);
create table loc(a int, x text);
create foreign table fa(a int, b int, c text) server lb options(schema_name 'r', table_name 'la');
create foreign table fb(a int, b int, c text) server lb options(schema_name 'r', table_name 'lb_');
create foreign table fc(a int, b int) server lb options(schema_name 'r', table_name 'lc');
insert into la select i, i%5, 'a'||i from generate_series(1,20) i; insert into lb_ select i, i*2, 'b"'||i||',x' from generate_series(1,10) i;
insert into lc select i, i*3 from generate_series(3,8) i; insert into loc select i, 'l'||i from generate_series(1,6) i;
insert into la values (4, null, null);
insert into lb_ select i, i*2, 'c' from generate_series(100,400) i; insert into lc select i, i*3 from generate_series(500,540) i;
analyze la, lb_, lc, loc, fa, fb, fc;
create function vol(int) returns int language plpgsql volatile as 'begin return $1; end';
explain (verbose, costs off) update fa set b = fa.b + vol(0) from fb where fa.a = fb.a;
update fa set b = fa.b + vol(0) from fb where fa.a = fb.a;
select * from la order by a, b;
explain (verbose, costs off) update fa set c = 'bar' from fb join fc on fb.b = fc.b where fa.a = fb.a returning old, new, fa, fa.*, fb, fb.*;
with u as (update fa set c = 'bar' from fb join fc on fb.b = fc.b where fa.a = fb.a returning old, new, fa, fa.*, fb, fb.*) select * from u order by u::text;
explain (verbose, costs off) update fa set c = x || fa.c from loc where fa.a = loc.a returning fa.*, loc.x;
with u as (update fa set c = x || fa.c from loc where fa.a = loc.a returning fa.*, loc.x) select * from u order by u::text;
explain (verbose, costs off) update fa set c = fb.c from fb, loc where fa.a = loc.a and fb.a = fa.a returning fa.*, loc.x, fb.b;
with u as (update fa set c = fb.c from fb, loc where fa.a = loc.a and fb.a = fa.a returning fa.*, loc.x, fb.b) select * from u order by u::text;
explain (verbose, costs off) delete from fa using fb left join fc on fb.a = fc.a where fa.a = fb.a and vol(fc.b) > 12 returning fa.a, fa.b, fc.*;
with u as (delete from fa using fb left join fc on fb.a = fc.a where fa.a = fb.a and vol(fc.b) > 12 returning fa.a, fa.b, fc.*) select * from u order by u::text;
explain (verbose, costs off) update fa set b = 5 from fb where fa.a = fb.a and fb.a < 4;
with u as (update fa set b = 5 from fb where fa.a = fb.a and fb.a < 4 returning fa.*, fb.c) select * from u order by u::text;
explain (verbose, costs off) update fa set b = vol(fa.b) from (select fb.a, count(*) n from fb group by 1) s where s.a = fa.a returning s.n, fa.a;
with u as (update fa set b = vol(fa.b) from (select fb.a, count(*) n from fb group by 1) s where s.a = fa.a returning s.n, fa.a) select * from u order by u::text;
explain (verbose, costs off) delete from fa using (select fb.a, count(*) n from fb group by 1) s where s.a = fa.a returning s.n;
explain (verbose, costs off) update fa set b = vol(1) from fb where false;
update fa set b = vol(1) from fb where false;
create view vf as select b as vb, a as va from fa where a < 15 with check option;
with u as (update vf set vb = vol(vb) + 1 from fb where va = fb.a returning vf.*, fb.a) select * from u order by u::text;
explain (verbose, costs off) update fa set b = vol(1) where exists (select 1 from fb where fb.a = fa.a);
with u as (update fa set b = vol(1) where exists (select 1 from fb where fb.a = fa.a) returning *) select * from u order by u::text;
create function trf() returns trigger language plpgsql as 'begin raise notice ''% %'', old, new; return coalesce(new, old); end';
create trigger tr before update or delete on fa for each row execute function trf();
explain (verbose, costs off) delete from fa using fb where fa.a = fb.a and fb.b < 5;
delete from fa using fb where fa.a = fb.a and fb.b < 5;
update fa set c = fb.c from fb where fa.a = fb.a and fb.b < 15;
delete from fa using loc where fa.a = loc.a;
-- joins of the other tables, conditions that stay here, trees with a foreign root
drop trigger tr on fa;
create function eqq(int, int) returns bool language plpgsql immutable as 'begin return $1 = $2; end';
create operator === (leftarg = int, rightarg = int, procedure = eqq);
explain (verbose, costs off) update fa set c = 'baz' from fb join fc on fb.a = fc.a where fa.a > 5 and fa.b === fb.a returning fa.*, fb.*, fc.*;
explain (verbose, costs off) delete from fa using fb join fc on fb.a === fc.a where fa.a > 5 and fa.b = fb.a returning fa.a;
create table foo2child (f3 int) inherits (foo2);
insert into foo2child values (7, 7, 7), (1, 1, 1);
analyze loct1, loct2, foo2child, foo, bar;
explain (verbose, costs off) select * from bar where f1 in (select f1 from foo2) for share;
select * from bar where f1 in (select f1 from foo2) order by f1, f2 for share;
explain (verbose, costs off) update only bar set f2 = f2 + 100 from (select f1 from foo2 union all select f1 + 3 from foo) ss where bar.f1 = ss.f1;
explain (verbose, costs off) select * from loc, (select a, b from fb where a < 5) s where loc.a = s.a for update of loc;
explain (verbose, costs off) select * from loc, (select fb.a, fc.b from fb, fc where fb.a = fc.a) s where loc.a = s.a for update of s;
select * from loc, (select fb.a, fc.b from fb, fc where fb.a = fc.a) s where loc.a = s.a order by 1 for update of s;
explain (verbose, costs off) select * from loc, (select b, a + 1 from fb where a < 5) s where loc.a = s.b;
-- the row of a subquery reads all its columns
truncate la;
insert into la select i, i % 5, 'a' || i from generate_series(1, 20) i;
select t from (select fa.b, fc.b y from fa join fc using (a)) t, loc order by 1 limit 2;
select x, (select t) from (select fa.b, fc.b y from fa join fc using (a)) t, loc order by 1, 2 limit 2;
select count(distinct t) from (select fa.b, fc.b y from fa join fc using (a)) t, fb where fb.a = t.b;
-- the star of an inheritance parent does not name the columns of its members
explain (verbose, costs off) select x.* from bar x;
explain (verbose, costs off) select x.*, y.f2 from bar x, foo y where x.f1 = y.f1;
-- the row of a subquery that contains a join
explain (verbose, costs off) select t from (select fa.b, fc.a y from fa join fc using (a)) t, loc;
-- queries of a WITH list
explain (verbose, costs off) with c as (update fa set b = 7 where vol(a) > 2 returning *), d as (delete from fb where vol(a) > 1 returning a) select c.a, d.a from c, d where c.a = d.a;
explain (verbose, costs off) with c as (insert into loc select a, 'q' from fb returning *) select fa.b, c.a from fa, c where c.a = fa.a;
explain (verbose, costs off) with c as (update loc set x = 'q' returning a) insert into fb select a, 5 from c;
explain (verbose, costs off) with c as (delete from loc where a = 1) select count(*) from fa;
-- a WITH query that is read once is joined on the server with the table to change
explain (verbose, costs off) with c as (select a from fc where b > 1) update fa set b = 7 from c where fa.a = c.a;
explain (verbose, costs off) with c as (select a, b from fc where b > 1) delete from fa using c, fb where fa.a = c.a and fb.a = c.a returning fa.*, c.b;
begin;
select count(*), count(*) filter (where b = -7) from fa;
with c as (select a from fc where a < 9) update fa set b = -7 from c where fa.a = c.a;
select count(*), count(*) filter (where b = -7) from fa;
with c as (select a from fc where a < 6) delete from fa using c where fa.a = c.a;
select count(*), count(*) filter (where b = -7) from fa;
rollback;
