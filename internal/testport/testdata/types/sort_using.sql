-- ORDER BY ... USING an operator of a user's operator family sorts by its support function
create function my_lt(a int, b int) returns bool as 'select $1 % 10 < $2 % 10 or $1 % 10 = $2 % 10 and $1 > $2' language sql immutable;
create function my_gt(a int, b int) returns bool as 'select my_lt($2,$1)' language sql immutable;
create function my_cmp(a int, b int) returns int as $$begin if a % 10 = b % 10 then return btint4cmp(b, a); end if; return btint4cmp(a % 10, b % 10); end$$ language plpgsql immutable;
create operator <^ (leftarg=int, rightarg=int, procedure=my_lt);
create operator >^ (leftarg=int, rightarg=int, procedure=my_gt);
create operator =^ (leftarg=int, rightarg=int, procedure=int4eq);
create operator family fam using btree;
create operator class cls for type int using btree family fam as operator 1 <^, operator 3 =^, operator 5 >^, function 1 my_cmp(int,int);
create table t(a int, b text, c int2);
insert into t select i, 'x'||i%3, i from generate_series(1,25) i; insert into t values (null,'n',null);
analyze t;
explain (costs off) select * from t order by a using <^;
explain (costs off) select * from t order by b, a using >^ nulls last;
select a from t order by a using <^;
select a from t order by a using >^ limit 5;
select a from t order by a using >^ nulls last limit 5;
select a from t order by a using <^ nulls first limit 5;
select a+1 from t order by a+1 using <^ limit 5;
select c from t order by c using <^ limit 3;
select a, b from t order by b, a using operator(public.>^) limit 12;
-- an incremental sort
create index on t (b); set enable_seqscan = off;
select b, a from t order by b, a using <^ limit 12;
reset enable_seqscan;
-- aggregates
select array_agg(a order by a using <^) from t;
select b, array_agg(a order by a using <^), string_agg(b||a, ',' order by a using >^), count(distinct a) from t group by b order by b;
select array_agg(distinct a order by a using >^) from t;
select percentile_disc(0.5) within group (order by a using <^), rank(5) within group (order by a using <^) from t;
-- equality is that of the family
select distinct a from t order by a using <^ limit 4;
select distinct on (a) a, b from t order by a using >^ limit 4;
select a, count(*) from t group by a order by a using <^ limit 3;
select a from t union select 100 order by a using <^ limit 4;
select a from t order by a % 10 using <^, a fetch first 3 rows with ties;
select a % 10 as m from t order by a % 10 using <^ fetch first 2 rows with ties;
-- windows
select a, row_number() over (order by a using <^), rank() over (partition by b order by a using >^), row_number() over (order by a) from t order by a limit 7;
-- a sort that spills, and one of workers
create table tw(i int); insert into tw select g from generate_series(1,20000) g; analyze tw;
set work_mem='64kB'; select sum(n*i) from (select i, row_number() over (order by i using <^) n from tw) q;
set debug_parallel_query=on; set parallel_setup_cost=0; set parallel_tuple_cost=0; set min_parallel_table_scan_size=0;
select i from tw order by i using >^ offset 19995;
reset all;
-- other operators
select a from t order by a using =^;
select a from t order by b using <^;
select a from t order by a using operator(nosuch.<^);
create function bad(a int, b int) returns int as $$begin raise exception 'cmp failed'; end$$ language plpgsql;
create operator <! (leftarg=int, rightarg=int, procedure=my_lt);
create operator =! (leftarg=int, rightarg=int, procedure=int4eq);
create operator class cls2 for type int using btree as operator 1 <!, operator 3 =!, function 1 bad(int,int);
\set VERBOSITY terse
select a from t order by a using <!;
select array_agg(a order by a using <!) from t;
select a, rank() over (order by a using <!) from t;
-- a view keeps the operator
create view v as select a, array_agg(b order by a using <^) x from t group by a order by a using >^;
select pg_get_viewdef('v');

-- the support functions of the built-in classes
select btint4cmp(1,2), bttextcmp('b','a'), date_cmp('2020-01-01','2020-01-01'), numeric_cmp(1,2.5), btint48cmp(3,1), btfloat8cmp(1,'nan'), btboolcmp(true,false), btarraycmp('{1}'::int[],'{2}'), uuid_cmp(null,null), pg_typeof(btint4cmp(1,2));
-- frames, and one sort for each operator
select a, sum(a) over (order by a using <^ range between 1 preceding and current row) from t;
select a, sum(a) over (order by a using <^ rows 1 preceding), sum(a) over (order by a rows 1 preceding) from t order by a limit 14;
