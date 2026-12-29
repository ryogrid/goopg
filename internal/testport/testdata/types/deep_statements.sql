-- Long and deep statements: those that PostgreSQL runs give its result, the others an
-- error. A chain of 300000 operators ended the server. Names in a deep expression were
-- not found, or the expression was taken for another one.
\set VERBOSITY terse
\set SHOW_CONTEXT never
set client_min_messages = notice;
create function run(q text) returns text language plpgsql as $$
declare r text; begin execute q into r; return r;
exception when statement_too_complex then return 'too complex'; when syntax_error then return left(sqlerrm, 16); end $$;
create table t (a int, b int, c int);
insert into t values (1, 1, 1), (1, 2, 1), (2, 1, 1), (null, 3, 3);
-- refused
select run('select a' || repeat(' + 1', 300000) || ' from t');
select run('select a' || repeat(' - 1', 1000000) || ' from t');
select run('select a' || repeat(' is null', 200000) || ' from t');
select run('select ' || repeat('(', 9980) || '1' || repeat(')', 9980));
select run('select ' || repeat('(', 11000) || '1' || repeat(')', 11000));
select run('select ' || repeat('(', 100000));
select run('select ' || repeat('case when true then ', 50000));
select run('select ' || repeat('not ', 100000) || 'true');
select run('select ' || repeat('(select ', 50000));
select run('select length((repeat(''('', ' || n || ') || ''a'' || repeat('')'', ' || n || '))::tsquery::text)') from (values (7000), (100000), (8000000)) v(n);
select run('select length((repeat(''('', 8000000))::tsquery::text)');
-- long, not deep
select run('select count(*) from t where a = 1' || repeat(' or b = 1', 100000));
select run('select count(*) from t where a = 1' || repeat(' and b <> 5', 100000));
select run('select count(*) from t where a = 1' || repeat(' and (b = 1 or c = 7)', 3000));
select run('select count(*) from t where ' || repeat('a = 1 and (', 3000) || 'b = 1' || repeat(')', 3000));
select run('select count(*) from t where a in (1' || repeat(', 5', 100000) || ')');
select run('select count(*) from (values (1)' || repeat(', (2)', 50000) || ') v');
select run('select cardinality(array[1' || repeat(', 2', 50000) || '])');
select run('select coalesce(null' || repeat(', null', 20000) || ', 7)');
select run('select case a' || repeat(' when 2 then 3', 20000) || ' else 4 end from t limit 1');
select run('select count(*) from (select 1' || repeat(' union all select 1', 1000) || ') q');
-- an AND or OR of many arms: NULL and the order of the arms
select run('select string_agg(coalesce((a = 1' || repeat(' or a = 1', 1000) || ')::text, ''null''), '','' order by b, a) from t');
select run('select string_agg(coalesce((a = 1' || repeat(' and a = 1', 1000) || ')::text, ''null''), '','' order by b, a) from t');
select run('select count(*) from t where b <> 1' || repeat(' and b <> 1', 700) || ' and 1 / (b - 1) >= 0');
select run('select count(*) from t where b = 1' || repeat(' or b = 1', 700) || ' or 1 / (b - 1) >= 0');
-- names below 200 levels
do $$ begin
  execute 'create function plus(i int) returns int language plpgsql as $x$ begin return i' || repeat(' + i', 200) || '; end $x$';
  execute 'create function find(i int) returns int language plpgsql as $x$ declare n int; begin select count(*) into n from t where a = i' || repeat(' + i - i', 100) || '; return n; end $x$';
  execute 'create function sqlplus(i int) returns int language sql as $x$ select i' || repeat(' + i', 200) || ' $x$';
end $$;
select plus(1), find(1), sqlplus(1);
select run('select count(*) from (select 1 from t group by a' || repeat(' + 1', 100) || ', b' || repeat(' + 1', 100) || ') q');
select run('select count(*) from (select a from t union all select b from t) q where a' || repeat(' + 0', 60) || ' + (random() * 0)::int = 1');
select run('select count(ctid' || repeat('::text', 60) || ') from t');
-- stored
do $$ begin
  execute 'create view v as select a, b from t where a = 1' || repeat(' or a = 1', 1000);
  execute 'alter table t add check (b > 0' || repeat(' and b > 0', 1000) || ')';
end $$;
select count(*) from v;
insert into t values (5, 0);
insert into t values (5, 5);
select count(*) from t;
drop view v;
drop table t;
drop function run, plus, find, sqlplus;
