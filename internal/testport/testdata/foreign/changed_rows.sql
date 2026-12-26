create extension postgres_fdw;
do $$ begin execute format('create server lb foreign data wrapper postgres_fdw options (dbname %L, port %L, host %L)', current_database(), current_setting('port'), '127.0.0.1'); end $$;
create user mapping for current_user server lb options (user 'postgres', password_required 'false');
create table a (id int primary key, n int, t text);
create table b (id int primary key, x int, y text);
create table c (id int primary key, z int);
insert into a select g, g % 5, 't' || g from generate_series(1, 20) g;
insert into b select g, g * 2, 'y' || g from generate_series(1, 10) g;
insert into c select g, g from generate_series(1, 5) g;
create foreign table fa (id int, n int, t text) server lb options (table_name 'a');
create foreign table fb (id int, x int, y text) server lb options (table_name 'b');
create foreign table fc (id int, z int) server lb options (table_name 'c');
create table loc (id int, v int);
insert into loc values (1, 10), (2, 20), (30, 3);

create function same(int, int) returns bool language plpgsql immutable as 'begin return $1 = $2; end';
create operator === (function = same, leftarg = int, rightarg = int);
-- An UPDATE or DELETE over a join that the server computes fetches the rows of
-- all relations as values, and shows how to compute the join here.
explain (verbose, costs off) update fa set n = case when random() >= 0 then fa.n + b.x else 0 end from fb b where fa.id = b.id and fa.id < 4;
update fa set n = case when random() >= 0 then fa.n + b.x else 0 end from fb b where fa.id = b.id and fa.id < 4 returning fa, b, fa.n, b.y;
explain (verbose, costs off) delete from fa using fb b where fa.id = b.id and random() >= 0 and fa.id = 4 returning fa.t, b, b.x;
delete from fa using fb b where fa.id = b.id and random() >= 0 and fa.id = 4 returning fa.t, b, b.x;
update fa set t = b.y || (random() * 0)::int from fb b left join fc c on b.id = c.id where fa.id = b.id and b.id > 4 returning fa.*, b.id, c, c.z;
-- the same with a trigger, views, subqueries in FROM and local tables
create function tr() returns trigger language plpgsql as $$ begin raise notice '% % -> %', tg_op, old, new; if tg_op = 'DELETE' then return old; end if; return new; end $$;
create trigger tr before update or delete on fa for each row execute function tr();
update fa set n = 0 from fb b where fa.id = b.id and fa.id in (5, 6) returning old.n, new.n, b;
delete from fa using fb b, fc c where fa.id = b.id and b.id = c.id and fa.id = 5 returning fa, b, c;
drop trigger tr on fa;
update fa set n = s.x from (select b.id, b.x, c.z from fb b join fc c on b.id = c.id) s where s.id = fa.id and random() >= 0 returning fa.*, s;
update fa set n = fa.n + l.v from loc l, fb fa2 where fa.id = l.id and fa2.id = l.id and random() >= 0 returning fa, fa2, l;
update fa set (n, t) = (select z, 'q' from fc where fc.id = b.id) from fb b where fa.id = b.id and fa.id < 3 and random() >= 0 returning fa.*;
select * from a order by id;
-- a condition that only this server can check, and a command that is sent whole
explain (verbose, costs off) delete from fa using fb b where fa.n = b.id and b.x === fa.id returning fa.id;
delete from fa using fb b where fa.n = b.id and b.x === fa.id returning fa.id, b;
explain (verbose, costs off) update fa set t = 'z' from fb b where fa.id = b.id and b.id = 3 returning fa, b;
update fa set t = 'z' from fb b where fa.id = b.id and b.id = 3 returning fa, b;
-- queries in WITH come before the target
explain (verbose, costs off) with w as (select max(id) m from fc limit 1) delete from fa using fb where fa.id = fb.id and fb.x = 10;
with w as (select max(id) m from fc limit 1) delete from fa using fb where fa.id = fb.id and fb.x = 10 returning *;
with w as (insert into fc values (77, 77) returning id) update fa set n = 70 from fb where fa.id = fb.id and fb.x = 12 returning fa.*, fb.*;
with w as (update fc set z = 1 from fb where fc.id = fb.id and fb.x < 5 returning fc.id), v as (delete from fa using fb where fa.id = fb.id and fb.x = 14 returning fa.*) select * from w, v order by 1;
select * from a order by id;
