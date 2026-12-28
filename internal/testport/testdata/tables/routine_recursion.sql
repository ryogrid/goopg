-- Recursion without end through every way into the body of a routine ends in the error of
-- the stack depth; the server goes on. goopg gives no HINT, its limit is a number of calls.
\set VERBOSITY terse
-- before row
create schema r_a_before_row; set search_path = r_a_before_row;
create table t(id int); create function g() returns trigger language plpgsql as $$ begin insert into t values (1); return new; end $$; create trigger x before insert on t for each row execute function g(); insert into t values (1);
-- after row
create schema r_a_after_row; set search_path = r_a_after_row;
create table t(id int); create function g() returns trigger language plpgsql as $$ begin insert into t values (1); return new; end $$; create trigger x after insert on t for each row execute function g(); insert into t values (1);
-- before stmt
create schema r_a_before_stmt; set search_path = r_a_before_stmt;
create table t(id int); create function g() returns trigger language plpgsql as $$ begin insert into t values (1); return null; end $$; create trigger x before insert on t for each statement execute function g(); insert into t values (1);
-- after stmt upd
create schema r_a_after_stmt_upd; set search_path = r_a_after_stmt_upd;
create table t(id int); create function g() returns trigger language plpgsql as $$ begin update t set id = 1; return null; end $$; create trigger x after update on t for each statement execute function g(); update t set id = 1;
-- del stmt
create schema r_a_del_stmt; set search_path = r_a_del_stmt;
create table t(id int); create function g() returns trigger language plpgsql as $$ begin delete from t; return null; end $$; create trigger x after delete on t for each statement execute function g(); delete from t;
-- instead
create schema r_a_instead; set search_path = r_a_instead;
create table t(id int); create view v as select * from t; create function g() returns trigger language plpgsql as $$ begin insert into v values (1); return new; end $$; create trigger x instead of insert on v for each row execute function g(); insert into v values (1);
-- view auto
create schema r_a_view_auto; set search_path = r_a_view_auto;
create table t(id int); create view v as select * from t; create function g() returns trigger language plpgsql as $$ begin insert into v values (1); return new; end $$; create trigger x before insert on t for each row execute function g(); insert into v values (1);
-- constraint
create schema r_a_constraint; set search_path = r_a_constraint;
create table t(id int); create function g() returns trigger language plpgsql as $$ begin insert into t values (1); return null; end $$; create constraint trigger x after insert on t for each row execute function g(); insert into t values (1);
-- execute
create schema r_a_execute; set search_path = r_a_execute;
create table t(id int); create function g() returns trigger language plpgsql as $$ begin execute 'insert into t values (1)'; return new; end $$; create trigger x before insert on t for each row execute function g(); insert into t values (1);
-- exception
create schema r_a_exception; set search_path = r_a_exception;
create table t(id int); create function g() returns trigger language plpgsql as $$ begin begin insert into t values (1); exception when division_by_zero then null; end; return new; end $$; create trigger x before insert on t for each row execute function g(); insert into t values (1);
-- fk update
create schema r_a_fk_update; set search_path = r_a_fk_update;
create table p(id int primary key); create table c(r int references p on update cascade); create function g() returns trigger language plpgsql as $$ begin update p set id = id + 1; return null; end $$; create trigger x after update on c for each row execute function g(); insert into p values (1); insert into c values (1); update p set id = 2;
-- copy
create schema r_a_copy; set search_path = r_a_copy;
create table t(id int); create function g() returns trigger language plpgsql as $$ begin insert into t values (1); return new; end $$; create trigger x before insert on t for each row execute function g();
copy t from stdin;
1
\.
-- merge
create schema r_a_merge; set search_path = r_a_merge;
create table t(id int); create function g() returns trigger language plpgsql as $$ begin merge into t using (values (1)) v(k) on false when not matched then insert values (k); return new; end $$; create trigger x before insert on t for each row execute function g(); merge into t using (values (1)) v(k) on false when not matched then insert values (k);
-- upsert
create schema r_a_upsert; set search_path = r_a_upsert;
create table t(id int primary key, n int); create function g() returns trigger language plpgsql as $$ begin insert into t values (1, 1) on conflict (id) do update set n = 2; return new; end $$; insert into t values (1, 1); create trigger x before update on t for each row execute function g(); insert into t values (1, 1) on conflict (id) do update set n = 2;
-- partition
create schema r_a_partition; set search_path = r_a_partition;
create table t(id int) partition by range (id); create table t1 partition of t for values from (0) to (10); create function g() returns trigger language plpgsql as $$ begin insert into t values (1); return null; end $$; create trigger x after insert on t for each row execute function g(); insert into t values (1);
-- deferred
create schema r_f_deferred; set search_path = r_f_deferred;
create table t(id int); create function g() returns trigger language plpgsql as $$ begin set constraints all immediate; insert into t values (1); return null; end $$; create constraint trigger x after insert on t deferrable initially deferred for each row execute function g(); begin; insert into t values (1); commit;
-- deferred im
create schema r_f_deferred_im; set search_path = r_f_deferred_im;
create table t(id int); create function g() returns trigger language plpgsql as $$ begin insert into t values (1); set constraints all immediate; return null; end $$; create constraint trigger x after insert on t deferrable initially deferred for each row execute function g(); begin; insert into t values (1); set constraints all immediate; rollback;
-- do
create schema r_b_do; set search_path = r_b_do;
create procedure g() language plpgsql as $$ begin execute 'do $x$ begin call g(); end $x$'; end $$; do $$ begin call g(); end $$;
-- proc
create schema r_b_proc; set search_path = r_b_proc;
create procedure g() language plpgsql as $$ begin call g(); end $$; call g();
-- proc sql
create schema r_b_proc_sql; set search_path = r_b_proc_sql;
set check_function_bodies = off; create procedure g() language sql as $$ call g() $$; call g();
reset check_function_bodies;
-- plpgsql
create schema r_b_plpgsql; set search_path = r_b_plpgsql;
create function g(i int) returns int language plpgsql as $$ begin return g(i + 1); end $$; select g(1);
-- plpgsql query
create schema r_b_plpgsql_query; set search_path = r_b_plpgsql_query;
create function g(i int) returns int language plpgsql as $$ begin return (select g(id) from (values (i)) v(id)); end $$; select g(1);
-- plpgsql set
create schema r_b_plpgsql_set; set search_path = r_b_plpgsql_set;
create function g(i int) returns setof int language plpgsql as $$ begin return query select * from g(i + 1); end $$; select * from g(1);
-- plpgsql for
create schema r_b_plpgsql_for; set search_path = r_b_plpgsql_for;
create function g(i int) returns setof int language plpgsql as $$ declare r int; begin for r in select g(i + 1) loop return next r; end loop; end $$; select g(1);
-- cursor
create schema r_f_cursor; set search_path = r_f_cursor;
create function g() returns int language plpgsql as $$ declare c cursor for select g(); r int; begin open c; fetch c into r; return r; end $$; select g();
-- sql inline
create schema r_c_sql_inline; set search_path = r_c_sql_inline;
create function g(i int) returns int language sql as 'select 1'; create or replace function g(i int) returns int language sql as 'select g($1 + 1)'; select g(1);
-- sql volatile
create schema r_c_sql_volatile; set search_path = r_c_sql_volatile;
create function g(i int) returns int language sql as 'select 1'; create or replace function g(i int) returns int language sql volatile as 'select g($1 + 1) from (values (1)) v limit 1'; select g(1);
-- sql set inline
create schema r_c_sql_set_inline; set search_path = r_c_sql_set_inline;
create function g(i int) returns setof int language sql stable as 'select 1'; create or replace function g(i int) returns setof int language sql stable as 'select * from g($1 + 1)'; select * from g(1);
-- sql set
create schema r_c_sql_set; set search_path = r_c_sql_set;
create function g(i int) returns setof int language sql as 'select 1'; create or replace function g(i int) returns setof int language sql volatile as 'select g($1 + 1)'; select g(1); select * from g(1);
-- sql mutual
create schema r_c_sql_mutual; set search_path = r_c_sql_mutual;
create function g(i int) returns int language sql as 'select 1'; create function h(i int) returns int language sql as 'select g($1)'; create or replace function g(i int) returns int language sql as 'select h($1)'; select h(1); select h(id) from (values (1)) v(id);
-- sql atomic
create schema r_c_sql_atomic; set search_path = r_c_sql_atomic;
create function g(i int) returns int language sql return 1; create or replace function g(i int) returns int language sql return g(i + 1); select g(1);
-- cast
create schema r_d_cast; set search_path = r_d_cast;
create type e as (a int); create function g(int) returns e language sql as 'select null::e'; create cast (int as e) with function g(int); create or replace function g(int) returns e language sql as 'select ($1 + 1)::e'; select 1::e;
-- cast pl
create schema r_d_cast_pl; set search_path = r_d_cast_pl;
create type e2 as (a int); create function g(i int) returns e2 language plpgsql as 'begin return (i + 1)::e2; end'; create cast (int as e2) with function g(int); select 1::e2;
-- operator
create schema r_d_operator; set search_path = r_d_operator;
create function g(point, point) returns bool language sql as 'select true'; create operator === (leftarg = point, rightarg = point, function = g); create or replace function g(point, point) returns bool language sql as 'select $1 === $2'; select '(1,2)'::point === '(1,2)'::point;
-- operator pl
create schema r_d_operator_pl; set search_path = r_d_operator_pl;
create function g(point, point) returns bool language plpgsql as 'begin return $1 === $2; end'; create operator === (leftarg = point, rightarg = point, function = g); select '(1,2)'::point === '(1,2)'::point;
-- agg
create schema r_d_agg; set search_path = r_d_agg;
create function g(int, int) returns int language sql as 'select 1'; create aggregate ag(int) (sfunc = g, stype = int, initcond = '0'); create or replace function g(int, int) returns int language sql as 'select ag(x) from (values ($2)) v(x)'; select ag(x) from (values (1)) v(x);
-- agg final
create schema r_d_agg_final; set search_path = r_d_agg_final;
create function g(int) returns int language sql as 'select 1'; create aggregate ag(int) (sfunc = int4pl, stype = int, initcond = '0', finalfunc = g); create or replace function g(int) returns int language plpgsql as 'begin return (select ag(x) from (values ($1)) v(x)); end'; select ag(x) from (values (1)) v(x);
-- agg window
create schema r_d_agg_window; set search_path = r_d_agg_window;
create function g(int, int) returns int language sql as 'select 1'; create aggregate ag(int) (sfunc = g, stype = int, initcond = '0'); create or replace function g(int, int) returns int language sql as 'select ag(x) over () from (values ($2)) v(x)'; select ag(x) over () from (values (1)) v(x);
-- domain
create schema r_e_domain; set search_path = r_e_domain;
create function g(i int) returns bool language sql as 'select true'; create domain d as int check (g(value)); create or replace function g(i int) returns bool language plpgsql as 'begin return (i + 1)::d is not null; end'; select 1::d;
-- domain var
create schema r_e_domain_var; set search_path = r_e_domain_var;
create function g(i int) returns bool language sql as 'select true'; create domain d as int check (g(value)); create or replace function g(i int) returns bool language plpgsql as 'declare x d := i; begin return true; end'; select 1::d;
-- check
create schema r_e_check; set search_path = r_e_check;
create table t(id int); create function g(i int) returns bool language plpgsql as $$ begin insert into t values (i); return true; end $$; alter table t add check (g(id)); insert into t values (1);
-- default
create schema r_e_default; set search_path = r_e_default;
create table t(id int, n int); create function g() returns int language plpgsql as $$ begin insert into t(id) values (1); return 1; end $$; alter table t alter n set default g(); insert into t(id) values (1);
-- generated virtual
create schema r_e_generated_virtual; set search_path = r_e_generated_virtual;
create table t(id int); insert into t values (1); create function g(i int) returns int immutable language sql as 'select 1'; alter table t add n int generated always as (abs(id)) virtual; create view v as select n from t; create or replace function g(i int) returns int immutable language plpgsql as $$ begin return (select max(g(id)) from t); end $$; select g(1);
-- view
create schema r_e_view; set search_path = r_e_view;
create function g() returns int language sql as 'select 1'; create view v as select g() x; create or replace function g() returns int language sql as 'select x from v'; select * from v;
-- view pl
create schema r_e_view_pl; set search_path = r_e_view_pl;
create function g() returns int language sql as 'select 1'; create view v as select g() x; create or replace function g() returns int language plpgsql as 'begin return (select x from v); end'; select * from v;
-- a function that calls itself, called for an index, a predicate, a partition key and a generated column
create schema r_calls; set search_path = r_calls;
create function g(i int) returns int immutable language plpgsql as 'begin return i; end';
create table i1(id int); create index on i1 (g(id)); create table i2(id int); create index on i2 (id) where g(id) > 0;
create table i3(id int, n int generated always as (g(id)) stored); create table i4(id int) partition by range (g(id)); create table i4p partition of i4 default;
create or replace function g(i int) returns int immutable language plpgsql as 'begin return r_calls.g(i + 1); end';
insert into i1 values (1); insert into i2 values (1); insert into i3 values (1); insert into i4 values (1);
create or replace function g(i int) returns int immutable language plpgsql as 'begin return i; end';
insert into i1 values (1); insert into i2 values (1); insert into i3 values (1); insert into i4 values (1);
create or replace function g(i int) returns int immutable language plpgsql as 'begin return r_calls.g(i + 1); end';
create index on i1 (g(id)); vacuum full i1; update i3 set id = 2; alter table i1 add check (g(id) > 0);
select count(*) from i1, i2, i4 where i1.id = i2.id;
-- recursion that ends is not refused
create schema r_ends; set search_path = r_ends;
create function f(n int) returns int language plpgsql as 'begin if n = 0 then return 0; end if; return 1 + f(n - 1); end'; select f(300);
create function s(n int) returns setof int language plpgsql as 'begin if n > 0 then return next n; return query select * from s(n - 1); end if; end'; select count(*), max(s) from s(200);
create table t(id int); create function g() returns trigger language plpgsql as 'begin if new.id < 150 then insert into t values (new.id + 1); end if; return new; end'; create trigger x after insert on t for each row execute function g(); insert into t values (1); select count(*) from t;
