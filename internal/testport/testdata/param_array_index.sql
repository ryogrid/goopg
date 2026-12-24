-- `= ANY ($1)` with an index. param_array_index.txt is what psql -At printed for
-- PostgreSQL 18.3.
create table sa(i int, t text, v varchar(20), d date, u uuid, n numeric(8,2), j bigint, c char(5), x int);
insert into sa select g, 't'||g, 'v'||g, date '2026-01-01'+g, md5(g::text)::uuid, g/4.0, g*10000000000, 'c'||g, g%50 from generate_series(1,3000) g;
insert into sa(t) values ('NULL'),(null);
create index on sa(i);
create index on sa(t);
create index on sa(v);
create index on sa(d);
create index on sa(u);
create index on sa(n);
create index on sa(j desc);
create index on sa(c);
create index on sa(x, i);
create index sah on sa using hash(t);
vacuum analyze sa;
set plan_cache_mode=force_generic_plan;
prepare a1(int[]) as select i from sa where i = any($1) order by i;
explain (costs off) execute a1('{5,3,3,NULL}');
execute a1('{5,3,3,NULL}');
execute a1('{}');
execute a1(null);
execute a1('{{1,2},{3,4}}');
execute a1('[0:1]={7,8}');
\set ON_ERROR_STOP 0
execute a1('{9,x}');
\echo :LAST_ERROR_SQLSTATE
\set ON_ERROR_STOP 1
\set ON_ERROR_STOP 0
execute a1('{99999999999}');
\echo :LAST_ERROR_SQLSTATE
\set ON_ERROR_STOP 1
prepare a2 as select i from sa where i = any($1) order by i desc;
execute a2('{5,3}');
\set ON_ERROR_STOP 0
execute a2('{y}');
\echo :LAST_ERROR_SQLSTATE
\set ON_ERROR_STOP 1
\set ON_ERROR_STOP 0
execute a2('5');
\echo :LAST_ERROR_SQLSTATE
\set ON_ERROR_STOP 1
prepare a3(text[]) as select i,t from sa where t = any($1) order by t;
explain (costs off) execute a3('{t1}');
execute a3('{t1,"NULL",t2}');
execute a3('{t1,NULL,"a,b"}');
prepare a4(text[]) as select i from sa where v = any($1) order by i;
execute a4('{v1,v10}');
prepare a5(date[]) as select i from sa where d = any($1) order by i;
explain (costs off) execute a5('{2026-02-01}');
execute a5('{2026-02-01,2026-03-01}');
prepare a6(uuid[]) as select i from sa where u = any($1) order by i;
explain (costs off) execute a6('{c4ca4238-a0b9-2382-0dcc-509a6f75849b}');execute a6('{c4ca4238-a0b9-2382-0dcc-509a6f75849b}');
prepare a7(numeric[]) as select i from sa where n = any($1) order by i;
explain (costs off) execute a7('{1,2.50}');
execute a7('{1,2.50}');
prepare a8(bigint[]) as select i from sa where j = any($1) order by j;
execute a8('{10000000000,20000000000,20000000000}');
prepare a9(bpchar[]) as select i from sa where c = any($1) order by i;
execute a9('{c1,"c2 "}');
prepare b1(int[]) as select i from sa where i < any($1) order by i;
explain (costs off) execute b1('{5,3}');
execute b1('{5,3}');
execute b1('{NULL}');
prepare b2(int[],int) as select i from sa where x = $2 and i = any($1) order by i;
execute b2('{5,55,56}',5);
prepare b3(int[]) as select i from sa where x < 2 and i = any($1) order by i;
execute b3('{50,55,51}');
prepare b4(int[]) as select count(*) from sa where i <> all($1);
execute b4('{1,2}');
execute b4('{1,NULL}');
prepare b5(int,int) as select i from sa where i in ($1,$2) order by i;
execute b5(3,4);
execute b5(3,null);
prepare b6(int[]) as select i from sa where i = any($1) and i > 4 order by i;
execute b6('{3,5,7}'); 
prepare b7(int[]) as update sa set x = x where i = any($1) returning i;
explain (costs off) execute b7('{3,5,7}');
execute b7('{3,5,7}');
prepare b8(int[]) as select i from sa where i = any($1) for update;
execute b8('{3,5}');
prepare b9 as select i from sa where i = any($1::integer[]) order by i;
explain (costs off) execute b9('{3,5}');
execute b9('{3,5}');
prepare c1(bigint[]) as select i from sa where i = any($1) order by i;
execute c1('{3,99999999999}');
prepare c2(int[]) as select a.i, b.i from sa a join sa b on a.i=b.i where b.i = any($1) order by 1;
explain (costs off) execute c2('{3,5}');
execute c2('{3,5}');
create or replace function f1(int[]) returns setof int language plpgsql as $$ begin return query select i from sa where i = any($1) order by i;
return query select i from sa where i = any(array[$1[1]]) ;
end $$;
select * from f1('{1,2}');
select * from f1('{4}');
create or replace function f2(p int[]) returns setof int language sql as $$ select i from sa where i = any(p) order by i $$;
select * from f2('{1,2}');
select 'NULL' = any('{"NULL"}'::text[]), 2 = any('{{1,2},{3,4}}'::int[]), 1=any('{null}'::int[]);
-- the same by the rules for UPDATE and DELETE
update sa set x = x where i = any('{3,5}'::int[]) returning i;
prepare d1(int[]) as delete from sa where i = any($1) returning i;
explain (costs off) execute d1('{3}');
begin;
execute d1('{10,9,9,NULL}');
execute d1(null);
execute d1('{}');
rollback;
-- blanks at the end do not count for bpchar
select i from sa where c = any('{c1,"c2 "}'::bpchar[]) order by 1;
select i from sa where c = any(array['c1','c2 ']::bpchar[]) order by 1;
