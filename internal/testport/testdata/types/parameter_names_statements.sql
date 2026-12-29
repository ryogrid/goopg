-- Cursors, loops, dynamic statements, triggers and procedures with names that are columns too.
create table t(id int primary key, n int, b text);
create table u(id int, q int);
create table log(x text);
insert into t values (1, 1, 'a'), (2, 2, 'b'), (3, 1, 'c'), (5, 5, 'p'); insert into u values (1, 7);
\set VERBOSITY sqlstate
-- cursors, FOR, EXECUTE USING, with every setting
do $do$ declare m text; begin foreach m in array array['error', 'use_column', 'use_variable'] loop
execute format($x$
create function cur_%1$s(n int) returns text language plpgsql as $f$
#variable_conflict %1$s
declare c cursor for select id from t where t.n = n order by id; r record; s text := ''; begin open c; loop fetch c into r; exit when not found; s := s || r::text; end loop; return s; end $f$;
create function curp_%1$s(q int) returns text language plpgsql as $f$
#variable_conflict %1$s
declare c cursor (n int) for select id from t where t.n = n order by id; r record; s text := ''; begin for r in c(q) loop s := s || r::text; end loop; for r in c(n := q) loop s := s || r::text; end loop; return s; end $f$;
create function curof_%1$s(n int) returns text language plpgsql as $f$
#variable_conflict %1$s
declare c cursor for select * from t where id < 3 order by id for update; r record; s text := ''; begin open c; fetch c into r; update t set n = n + 10 where current of c returning n into s; fetch c into r; delete from t where current of c returning n into n; return s || '/' || n; end $f$;
create function open_%1$s(n int) returns text language plpgsql as $f$
#variable_conflict %1$s
declare c refcursor; k int; begin open c for update t set b = 'x' where id = 1 returning n; fetch c into k; return k; end $f$;
create function open2_%1$s(n int) returns text language plpgsql as $f$
#variable_conflict %1$s
declare c refcursor; k int; begin open c for select n from t where id = 1; fetch c into k; return k; end $f$;
create function exe_%1$s(n int) returns text language plpgsql as $f$
#variable_conflict %1$s
declare k int; begin execute 'update t set n = n + $1 where id = 1 returning n' into k using n; return k || '/' || n; end $f$;
create function exe2_%1$s(n int) returns text language plpgsql as $f$
#variable_conflict %1$s
declare k int; begin execute 'select $1' into k using (select n from t where id = 1); return k || '/' || n; end $f$;
create function rq_%1$s(n int) returns table (id int, b text) language plpgsql as $f$
#variable_conflict %1$s
begin return query update t set b = n where t.id = 1 returning t.id, b; return query insert into t values (9, n, 'z') returning id, t.b; end $f$;
create function rq2_%1$s(n int) returns table (id int, b text) language plpgsql as $f$
#variable_conflict %1$s
begin insert into t values (1, 2, 'new') on conflict (id) do update set b = excluded.b, n = excluded.n returning t.id, t.b into id, b; return next; end $f$;
create function into_%1$s(n int) returns text language plpgsql as $f$
#variable_conflict %1$s
declare k int; begin update t set b = 'x' where t.id = 1 returning n into k; merge into t using u on t.id = u.id when matched then update set b = 'm' returning n into strict n; return k || '/' || n; end $f$;
create function perf_%1$s(n int) returns text language plpgsql as $f$
#variable_conflict %1$s
begin perform id from t where n = 1; if exists (select from t where n = 5) then return 'e' || (select max(id) from t where n = 5); end if; return found; end $f$;
create function lbl_%1$s(n int) returns text language plpgsql as $f$
#variable_conflict %1$s
<<l>> declare b text := 'v'; k text; begin update t set b = l.b || n, n = lbl_%1$s.n where id = 1 returning t.b || t.n into k; return k; end $f$;
create function nest_%1$s(n int) returns text language plpgsql as $f$
#variable_conflict %1$s
declare k text; begin declare n int := 100; begin update t set b = 'y' where id = 2 returning n into k; end; return k || n; end $f$;
create procedure io_%1$s(inout n int, inout b text) language plpgsql as $f$
#variable_conflict %1$s
begin update t set b = 'io' where id = 1 returning t.n, t.b into n, b; delete from t where id = 2 returning n into n; end $f$;
create function ass_%1$s(n int) returns text language plpgsql as $f$
#variable_conflict %1$s
declare k int; begin k := n + (select max(n) from t); k := k + n from t where id = 2; return k; end $f$;
$x$, m); end loop; end $do$;
begin; select cur_error(1); select cur_error(1); rollback; begin; select cur_error(5); table t; rollback;
begin; select cur_use_column(1); select cur_use_column(1); rollback; begin; select cur_use_column(5); table t; rollback;
begin; select cur_use_variable(1); select cur_use_variable(1); rollback; begin; select cur_use_variable(5); table t; rollback;
begin; select curp_error(1); select curp_error(1); rollback; begin; select curp_error(5); table t; rollback;
begin; select curp_use_column(1); select curp_use_column(1); rollback; begin; select curp_use_column(5); table t; rollback;
begin; select curp_use_variable(1); select curp_use_variable(1); rollback; begin; select curp_use_variable(5); table t; rollback;
begin; select curof_error(1); select curof_error(1); rollback; begin; select curof_error(5); table t; rollback;
begin; select curof_use_column(1); select curof_use_column(1); rollback; begin; select curof_use_column(5); table t; rollback;
begin; select curof_use_variable(1); select curof_use_variable(1); rollback; begin; select curof_use_variable(5); table t; rollback;
begin; select open_error(1); select open_error(1); rollback; begin; select open_error(5); table t; rollback;
begin; select open_use_column(1); select open_use_column(1); rollback; begin; select open_use_column(5); table t; rollback;
begin; select open_use_variable(1); select open_use_variable(1); rollback; begin; select open_use_variable(5); table t; rollback;
begin; select open2_error(1); select open2_error(1); rollback; begin; select open2_error(5); table t; rollback;
begin; select open2_use_column(1); select open2_use_column(1); rollback; begin; select open2_use_column(5); table t; rollback;
begin; select open2_use_variable(1); select open2_use_variable(1); rollback; begin; select open2_use_variable(5); table t; rollback;
begin; select exe_error(1); select exe_error(1); rollback; begin; select exe_error(5); table t; rollback;
begin; select exe_use_column(1); select exe_use_column(1); rollback; begin; select exe_use_column(5); table t; rollback;
begin; select exe_use_variable(1); select exe_use_variable(1); rollback; begin; select exe_use_variable(5); table t; rollback;
begin; select exe2_error(1); select exe2_error(1); rollback; begin; select exe2_error(5); table t; rollback;
begin; select exe2_use_column(1); select exe2_use_column(1); rollback; begin; select exe2_use_column(5); table t; rollback;
begin; select exe2_use_variable(1); select exe2_use_variable(1); rollback; begin; select exe2_use_variable(5); table t; rollback;
begin; select into_error(1); select into_error(1); rollback; begin; select into_error(5); table t; rollback;
begin; select into_use_column(1); select into_use_column(1); rollback; begin; select into_use_column(5); table t; rollback;
begin; select into_use_variable(1); select into_use_variable(1); rollback; begin; select into_use_variable(5); table t; rollback;
begin; select perf_error(1); select perf_error(1); rollback; begin; select perf_error(5); table t; rollback;
begin; select perf_use_column(1); select perf_use_column(1); rollback; begin; select perf_use_column(5); table t; rollback;
begin; select perf_use_variable(1); select perf_use_variable(1); rollback; begin; select perf_use_variable(5); table t; rollback;
begin; select lbl_error(1); select lbl_error(1); rollback; begin; select lbl_error(5); table t; rollback;
begin; select lbl_use_column(1); select lbl_use_column(1); rollback; begin; select lbl_use_column(5); table t; rollback;
begin; select lbl_use_variable(1); select lbl_use_variable(1); rollback; begin; select lbl_use_variable(5); table t; rollback;
begin; select nest_error(1); select nest_error(1); rollback; begin; select nest_error(5); table t; rollback;
begin; select nest_use_column(1); select nest_use_column(1); rollback; begin; select nest_use_column(5); table t; rollback;
begin; select nest_use_variable(1); select nest_use_variable(1); rollback; begin; select nest_use_variable(5); table t; rollback;
begin; select ass_error(1); select ass_error(1); rollback; begin; select ass_error(5); table t; rollback;
begin; select ass_use_column(1); select ass_use_column(1); rollback; begin; select ass_use_column(5); table t; rollback;
begin; select ass_use_variable(1); select ass_use_variable(1); rollback; begin; select ass_use_variable(5); table t; rollback;
begin; select * from rq_error(1); table t; rollback; begin; select * from rq2_error(7); table t; rollback; begin; call io_error(7, 'arg'); table t; rollback;
begin; select * from rq_use_column(1); table t; rollback; begin; select * from rq2_use_column(7); table t; rollback; begin; call io_use_column(7, 'arg'); table t; rollback;
begin; select * from rq_use_variable(1); table t; rollback; begin; select * from rq2_use_variable(7); table t; rollback; begin; call io_use_variable(7, 'arg'); table t; rollback;
create function tg() returns trigger language plpgsql as $$ declare n int := 50; m int; begin
 if tg_op = 'UPDATE' then update u set q = new.n + old.n where id = 1 returning q into m; insert into log values (m); end if;
 insert into log select new.b || old.id from t where t.id = new.id; return new; end $$;
create trigger tg before insert or update on t for each row execute function tg();
update t set n = 8 where id = 1; insert into t values (20, 3, 'q'); table log; table u;
create function tg2() returns trigger language plpgsql as $$ declare n int := 50; begin update u set q = n returning q into n; insert into log select n from t where id = 1; return null; end $$;
create trigger tg2 after delete on t for each row execute function tg2();
delete from t where id = 5; table log; table u;
drop trigger tg on t; drop trigger tg2 on t;
create function newt(new t, old int) returns int language sql as 'update t set n = 77 where id = new.id returning old.n + new.n';
begin; select newt(t) from t; select newt(t, 1) from t where id = 1; rollback;
create function oldp(old t) returns int language sql as 'update t set n = 77 where id = 1 returning old.n';
begin; select oldp(t) from t where id = 2; rollback;
create function exc(excluded t) returns int language sql as 'insert into t values (1, 2, ''z'') on conflict (id) do update set n = excluded.n + 30 returning n';
begin; select exc(t) from t where id = 3; rollback;
create procedure ios(inout n int, inout b text) language sql as 'update t set n = 9 where id = 1 returning n, b';
begin; call ios(5, 'arg'); rollback;
create procedure iosq(inout n int, inout b text) language sql as 'update t set n = iosq.n where id = 1 returning ios.n, b';
create procedure iosq(inout n int, inout b text) language sql as 'update t set n = iosq.n + 1 where id = 1 returning iosq.n, b';
begin; call iosq(5, 'arg'); table t; rollback;
create function def(n int, b text default 'd') returns setof t language sql begin atomic insert into t values (30, n, b); update t set n = 4, b = def.b where t.n = def.n returning *; end;
begin; select * from def(5); table t; rollback;
create function gr(p int) returns setof record language sql as 'select grouping(p), p, count(*) from t group by rollup (p) order by 1';
select * from gr(3) as (a int, b int, c bigint);
create function vals(n int) returns setof int language sql as 'values (n), (n + 1) order by 1 desc';
select vals(3);
create function cta(n int) returns int language plpgsql as $$ begin create temp table ct as select n from t; return (select sum(ct.n) from ct); end $$;
select cta(3);
create function expl(n int) returns setof text language plpgsql as $$ begin return query explain (costs off, verbose) update t set b = 'q' where id = 1 returning n; end $$;
select expl(3);
