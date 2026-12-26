-- Foreign keys, AFTER triggers and deferrable constraints of statements inside functions,
-- procedures and DO: an error comes at the end of the statement and cannot be lost.
\set SHOW_CONTEXT never
create table p(a int primary key, b int);
create table c(a int references p);
create function f_void(int) returns void language sql as $$ insert into c values ($1) $$;
create function f_side(int) returns int language sql as $$ insert into c values ($1); select 1 $$;
create function f_ret(int) returns int language sql as $$ insert into c values ($1) returning a $$;
create function f_set(int) returns setof int language sql as $$ insert into c values ($1); select 1 $$;
create function f_setret(int) returns setof int language sql as $$ insert into c values ($1), ($1) returning a $$;
create function pl_stmt(int) returns void language plpgsql as $$ begin insert into c values ($1); end $$;
create function pl_into(int) returns int language plpgsql as $$ declare x int; begin insert into c values ($1) returning a into x; return x; end $$;
create function pl_dyn(int) returns int language plpgsql as $$ begin execute 'insert into c values ($1)' using $1; return 1; end $$;
create function pl_dyninto(int) returns int language plpgsql as $$ declare x int; begin execute 'insert into c values ($1), ($1) returning a' into x using $1; return x; end $$;
create function pl_query(int) returns setof int language plpgsql as $$ begin return query insert into c values ($1) returning a; end $$;
create function pl_loop(int) returns int language plpgsql as $$ declare x int; begin for x in insert into c values ($1) returning a loop raise notice 'row %', x; end loop; return 1; end $$;
create function pl_cte(int) returns int language plpgsql as $$ declare x int; begin with w as (insert into c values ($1) returning a) select a into x from w; return x; end $$;
create function pl_merge(int) returns void language plpgsql as $$ begin merge into c using (select $1 as a) s on c.a = s.a when not matched then insert values (s.a); end $$;
create function pl_nested(int) returns void language plpgsql as $$ begin perform pl_stmt($1); end $$;
create procedure sp(int) language sql as $$ insert into c values ($1) $$;
create procedure spo(inout x int) language sql as $$ insert into c values ($1); select 1 $$;
create procedure plp(int) language plpgsql as $$ begin insert into c values ($1); end $$;
select f_void(1);
select f_side(1);
select f_ret(1);
select f_set(1);
select * from f_set(1);
select f_setret(1);
select * from f_setret(1);
select pl_stmt(1);
select pl_into(1);
select pl_dyn(1);
select pl_dyninto(1);
select pl_query(1);
select * from pl_query(1);
select pl_loop(1);
select pl_cte(1);
select pl_merge(1);
select pl_nested(1);
select f_ret(g) from generate_series(1, 3) g;
select f_side(g) from (values (1), (2)) v(g);
call sp(1);
call spo(1);
call plp(1);
do $$ begin insert into c values (1); end $$;
select count(*) from c;
insert into p select g, g from generate_series(1, 5) g;
select f_ret(g) from generate_series(1, 3) g;
select f_setret(4);
select pl_dyninto(5);
select a, count(*) from c group by a order by a;
-- the parent's side
do $$ begin delete from p where a = 1; end $$;
do $$ begin update p set a = 100 where a = 2; end $$;
create function del(int) returns void language sql as $$ delete from p where a = $1 $$;
select del(3);
select a from p order by a;
-- caught at the statement, whose work is undone; what comes after counts
do $$
begin
  insert into p values (50, 0);
  begin
    insert into p values (51, 0);
    insert into c values (99);
    raise notice 'not reached';
  exception when foreign_key_violation then
    raise notice 'caught: %', sqlerrm;
  end;
  begin
    perform pl_stmt(98);
    raise notice 'not reached';
  exception when foreign_key_violation then
    raise notice 'caught in a call: %', sqlerrm;
  end;
  begin
    execute 'insert into c values (97) returning a';
    raise notice 'not reached';
  exception when foreign_key_violation then
    raise notice 'caught in execute';
  end;
  insert into c values (50);
end $$;
select a from p where a >= 50;
select a from c where a >= 50;
-- ON DELETE and ON UPDATE actions
create table cas(a int references p on delete cascade on update cascade);
create table cas2(a int, b int);
create function cas_del() returns trigger language plpgsql as $$ begin insert into cas2 values (old.a, 1); return null; end $$;
create trigger cas_t after delete on cas for each row execute function cas_del();
create table sn(a int references p on delete set null);
create table sd(a int default 5 references p on delete set default);
insert into p values (60, 0), (61, 0);
insert into cas values (60), (61);
insert into sn values (60);
insert into sd values (60);
do $$ begin delete from p where a = 60; end $$;
create function upd(int, int) returns void language sql as $$ update p set a = $2 where a = $1 $$;
select upd(61, 62);
select * from cas; select * from cas2; select * from sn; select * from sd;
-- user triggers
create table t(i int);
create table log(n int generated always as identity, m text);
create function refuse() returns trigger language plpgsql as $$ begin if new.i < 0 then raise exception 'negative %', new.i; end if; insert into log(m) values (tg_name || ' ' || new.i); return null; end $$;
create function trans() returns trigger language plpgsql as $$ begin insert into log(m) select tg_name || ' sum ' || sum(i) from t; if exists (select 1 from t where i = 13) then raise exception 'thirteen'; end if; return null; end $$;
create trigger t_row after insert on t for each row execute function refuse();
create trigger t_stmt after insert on t for each statement execute function trans();
do $$ begin insert into t values (1), (2); insert into t values (-1); end $$;
do $$ begin insert into t values (1), (2); insert into t values (13); end $$;
do $$ begin begin insert into t values (1), (13); exception when raise_exception then raise notice 'caught: %', sqlerrm; end; insert into t values (3); end $$;
create function ins_t(int) returns int language sql as $$ insert into t values ($1) returning i $$;
select ins_t(-5);
select ins_t(5);
select i from t order by i; select m from log order by n;
-- a trigger that writes into a table with a foreign key
create function to_c() returns trigger language plpgsql as $$ begin insert into c values (new.i); return new; end $$;
create table w(i int);
create trigger w_t before insert on w for each row execute function to_c();
insert into w values (77);
do $$ begin insert into w values (77); exception when foreign_key_violation then raise notice 'caught from a trigger'; end $$;
insert into w values (50);
select * from w; select count(*) from c where a = 77;
-- a statement does not run the checks of the one around it
create table u(i int unique deferrable);
create function look() returns trigger language plpgsql as $$ begin perform 1 from u; insert into log(m) values ('look'); return new; end $$;
create trigger u_t before update on u for each row execute function look();
insert into u values (1), (2), (3);
do $$ begin update u set i = 4 - i; end $$;
select i from u order by i;
-- DEFERRABLE unique constraints that are not deferred
create function dup() returns int language sql as $$ insert into u values (1); select 1 $$;
do $$ begin perform dup(); exception when unique_violation then raise notice 'caught: %', sqlerrm; end $$;
do $$ begin insert into u values (7), (7); exception when unique_violation then raise notice 'caught: %', sqlerrm; end $$;
do $$ declare x int; begin for x in insert into u values (8), (8) returning i loop raise notice 'row %', x; end loop; exception when unique_violation then raise notice 'caught in a loop'; end $$;
select i from u order by i;
-- deferred constraints: at COMMIT in a block, else at the end
create table du(i int unique deferrable initially deferred);
create table dc(a int references p deferrable initially deferred);
create function dt() returns trigger language plpgsql as $$ begin raise notice 'deferred trigger %', new.i; if new.i = 666 then raise exception 'bad'; end if; return null; end $$;
create table dtr(i int);
create constraint trigger dtr_ct after insert on dtr deferrable initially deferred for each row execute function dt();
do $$ begin insert into du values (1); insert into du values (1); raise notice 'end'; end $$;
do $$ begin insert into du values (1); raise notice 'before'; commit; raise notice 'after'; insert into du values (1); raise notice 'again'; commit; raise notice 'not reached'; end $$;
select * from du;
do $$ begin insert into dtr values (1); raise notice 'before'; commit; raise notice 'after'; insert into dtr values (2); raise notice 'end'; end $$;
do $$ begin insert into dtr values (666); commit; raise notice 'not reached'; end $$;
do $$ begin insert into dc values (200); raise notice 'before'; commit; raise notice 'not reached'; end $$;
do $$ begin insert into dc values (201); insert into p values (201, 0); commit; insert into dc values (202); rollback; end $$;
create procedure dproc() language plpgsql as $$ begin insert into dc values (203); commit; raise notice 'not reached'; end $$;
call dproc();
select * from dc;
do $$ begin insert into dc values (204); begin set constraints all immediate; exception when foreign_key_violation then raise notice 'caught by set constraints'; end; insert into p values (204, 0); end $$;
do $$ begin insert into dc values (205); begin set constraints all immediate; exception when foreign_key_violation then raise notice 'caught by set constraints'; end; end $$;
do $$ begin set constraints all immediate; insert into dc values (206); exception when foreign_key_violation then raise notice 'immediate'; end $$;
do $$ begin set constraints u_i_key deferred; insert into u values (1); delete from u where i = 1; insert into u values (1); end $$;
select * from dc; select i from u order by i;
insert into dc values (207);
insert into dc values (208)\; insert into p values (208, 0);
insert into dc values (209)\; select 1;
insert into dc values (210)\; begin\; insert into p values (210, 0);
commit;
insert into dc values (211)\; begin\; select 1;
commit;
select * from dc;
begin;
insert into dc values (212);
savepoint x;
do $$ begin set constraints all immediate; exception when foreign_key_violation then raise notice 'caught by set constraints'; end $$;
insert into p values (212, 0);
commit;
-- BEGIN keeps what the message has done
insert into p values (300, 0)\; begin isolation level repeatable read;
rollback;
insert into p values (301, 0)\; begin\; insert into p values (302, 0);
commit;
select a from p where a >= 300;
select * from dtr;
drop table w, t, log, u, du, dtr, dc, sn, sd, cas, cas2, c, p;
drop function f_void, f_side, f_ret, f_set, f_setret, pl_stmt, pl_into, pl_dyn, pl_dyninto, pl_query, pl_loop, pl_cte, pl_merge, pl_nested, del, upd, cas_del, refuse, trans, ins_t, to_c, look, dup, dt;
drop procedure sp, spo, plp, dproc;

-- a check that waits for COMMIT does not make the query around it run to its end
create table du(i int unique deferrable initially deferred); create sequence q;
create function f(int) returns int language plpgsql as $$ begin perform nextval('q'); insert into du values ($1); return $1; end $$;
do $$ declare x int; begin select f(g) into x from generate_series(1,5) g; raise notice '% %', x, currval('q'); x := (select f(g) from generate_series(11,15) g limit 1); raise notice '% %', x, currval('q'); end $$;
create function s() returns int language sql as $$ select f(g) from generate_series(21,25) g $$;
select s(), currval('q');
do $$ declare c cursor for select f(g) from generate_series(31,35) g; r record; begin open c; fetch c into r; raise notice '% %', r, currval('q'); end $$;
select count(*) from du;
drop table du; drop sequence q; drop function f, s;
