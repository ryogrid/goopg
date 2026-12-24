-- Tid Scan. tid_scan.txt is what psql -At printed for PostgreSQL 18.3.
create table ts(a int, b text) with (fillfactor=50, autovacuum_enabled=off);
insert into ts select g, 'x'||g from generate_series(1,20000) g;
vacuum analyze ts;
\echo one place
explain (costs off) select * from ts where ctid = '(1,1)';
select a from ts where ctid = '(0,1)';
explain (costs off) select * from ts where '(0,2)'::tid = ctid;
select a, ctid from ts where '(0,2)'::tid = ctid;
explain (costs off) select * from ts where ctid = '(0,1)' and a > 3;
select a from ts where ctid = '(0,1)' and a > 3;
select a from ts where ctid = '(0,1)' and a < 3;
select a from ts where ctid = null::tid;
\echo several
explain (costs off) select * from ts where ctid in ('(0,3)', '(0,1)');
select a, ctid from ts where ctid in ('(0,3)', '(0,1)');
explain (costs off) select * from ts where ctid = any('{"(0,3)","(0,1)",NULL,"(0,3)"}'::tid[]);
select a, ctid from ts where ctid = any('{"(0,3)","(0,1)",NULL,"(0,3)"}'::tid[]);
select a from ts where ctid = any(null::tid[]);
select a from ts where ctid = any('{}'::tid[]);
explain (costs off) select * from ts where ctid = '(0,3)' or ctid = '(0,1)';
select a from ts where ctid = '(0,3)' or ctid = '(0,1)' or ctid = '(0,3)';
explain (costs off) select * from ts where (ctid = '(0,3)' or ctid = '(0,1)') and a > 1;
select a from ts where (ctid = '(0,3)' or ctid = '(0,1)') and a > 1;
select a from ts where (ctid = '(0,3)' and a = 1) or ctid = '(0,4)';
select a from ts where ctid = '(0,3)' and ctid = '(0,1)';
\echo places that have no row
select a from ts where ctid = '(4000000,1)';
select a from ts where ctid = '(0,0)';
select a from ts where ctid = '(0,60000)';
\echo not for a Tid Scan
explain (costs off) select * from ts where ctid = '(0,3)'::tid or a = 1;
explain (costs off) select count(*) from ts where ctid <> all('{"(0,3)"}'::tid[]);
\echo parameters
set plan_cache_mode = force_generic_plan;
prepare p1(tid) as select a from ts where ctid = $1;
explain (costs off) execute p1('(0,5)');
execute p1('(0,5)');
execute p1(null);
prepare p2(tid[]) as select a from ts where ctid = any($1);
explain (costs off) execute p2('{"(0,7)","(0,6)"}');
execute p2('{"(0,7)","(0,6)"}');
prepare p3 as select a from ts where ctid = $1;
execute p3('(0,8)');
\set ON_ERROR_STOP 0
execute p1('(0');
\echo :LAST_ERROR_SQLSTATE
execute p2('{"(0,7)",x}');
\echo :LAST_ERROR_SQLSTATE
\set ON_ERROR_STOP 1
\echo subqueries
explain (costs off) select a from ts where ctid = (select '(0,9)'::tid);
select a from ts where ctid = (select '(0,9)'::tid);
explain (costs off) select a from ts where ctid = any(array(select ctid from ts where a in (11, 10)));
select a from ts where ctid = any(array(select ctid from ts where a in (11, 10)));
create table places(id int, at tid, ats tid[]);
insert into places values (1, '(0,12)', '{"(0,13)","(0,14)"}'), (2, null, null), (3, '(0,15)', '{"(0,16)"}'), (4, '(0,15)', '{}');
explain (costs off) select id, (select a from ts where ctid = p.at) from places p;
select id, (select a from ts where ctid = p.at) from places p order by id;
select id, (select sum(a) from ts where ctid = any(p.ats)) from places p order by id;
select id, x.a from places p, lateral (select a from ts where ctid = p.at) x order by id;
\echo versions
begin;
update ts set b = 'new' where a = 1;
select a, b from ts where ctid = '(0,1)';
select a, b from ts where ctid = (select ctid from ts where a = 1);
delete from ts where a = 2;
select a, b from ts where ctid = '(0,2)';
rollback;
select a, b from ts where ctid in ('(0,1)', '(0,2)');
\echo other tables
create table tp(k int, v text) partition by range (k);
create table tp1 partition of tp for values from (0) to (5000);
create table tp2 partition of tp for values from (5000) to (10000);
insert into tp select g, 'v'||g from generate_series(0,9999) g;
vacuum analyze tp;
explain (costs off) select k from tp where ctid = '(0,2)';
select k from tp where ctid = '(0,2)' order by k;
select k from tp where ctid = '(0,2)' and k > 5000;
create table wide(id int, big text, arr int[]);
insert into wide select 1, string_agg(md5(g::text), ''), array_agg(g) filter (where g <= 1000) from generate_series(1,5000) g;
select id, length(big), md5(big), array_length(arr, 1) from wide where ctid = '(0,1)';
create view vs as select a, b, ctid as place from ts;
explain (costs off) select a from vs where place = '(0,17)';
select a from vs where place = '(0,17)';
\echo locks
begin;
explain (costs off) select a from ts where ctid = '(0,18)' for update;
select a from ts where ctid = '(0,18)' for update;
select a from ts where ctid = any('{"(0,18)","(0,19)"}') for no key update;
commit;
\echo privileges
create role tid_reader;
grant select on vs to tid_reader;
set role tid_reader;
select a from vs where place = '(0,17)';
\set ON_ERROR_STOP 0
select a from ts where ctid = '(0,17)';
\echo :LAST_ERROR_SQLSTATE :LAST_ERROR_MESSAGE
\set ON_ERROR_STOP 1
reset role;
\echo off
set enable_tidscan = off;
explain (costs off) select * from ts where ctid = '(1,1)'::tid;
select a from ts where ctid = '(0,1)';
