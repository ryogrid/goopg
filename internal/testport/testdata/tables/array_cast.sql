-- ARRAY[...]::type[] casts each element (transformArrayExpr), and the elements of an array
-- take the length of varchar(n)[] and the precision of numeric(p,s)[].
select '{ab}'::varchar(1)[];
select '{ab}'::char(1)[];
select '{1.25}'::numeric(3,1)[];
select '{101}'::bit(3)[];
select cast('{ab}' as varchar(1)[]);
select '{ab}'::varchar(1)[3];
select '{ab}'::character varying(1)[];
select '{ab}'::varchar(1) array;
select '{2020-01-01 10:00:00.55}'::timestamp(0)[];
select array['ab']::varchar(1)[];
select array[1.25]::numeric(3,1)[];
select '{10:00:00.55}'::time(0)[];
select '{1 day 10:00}'::interval day[];
select '{ab}'::varchar[];
select '{{1.25}}'::numeric(3,1)[][];
create table ac(i int, t text, f float8);
insert into ac values (1,'x',2.5),(2,'NaN',0);
select array[1,2,'NaN']::float8[], array[1,'x']::text[], array[true,'x']::text[], cast(array[1,'2.5'] as numeric[]);
select array[i, f]::text[], array[i, t]::text[] from ac;
select array[[1,2],[3,'4']]::numeric[], array[array[1,2], '{3,4}']::int[], array[array[1],'{2}']::text[];
select array[['a','NaN']]::float8[];
select array['ab','cd']::varchar(1)[], array[1.25,'2.35']::numeric(3,1)[], array['ab', null]::char[], '{ab,c}'::char[], '{ab}'::"char"[];
select array[1.5, 2.5]::int[], array[]::int[], array[]::text[] || 'a'::text, array[null]::int[];
select array[1.5, '2.5']::int[];
select array_agg(array[i,'5']::int[]) from ac;
select max(i), array[max(i),'5']::int[] from ac;
select sum(i) over (), array[sum(i) over (),'7']::numeric(4,1)[] from ac;
select pg_typeof(array['a']::varchar(1)[]), pg_typeof('{1}'::numeric(3,1)[]), pg_typeof(array['a']::char[]);
select '{1,2}'::interval day[], '{1.55}'::numeric(3,1)[1], ('{1.55}'::numeric(3,1)[])[1];
select array[1,'x']::int[];
create domain di as int[] check (array_length(value,1) < 3);
select array['1',2]::di;
select array['1',2,3]::di;
-- under ANY
select 'NaN'::text = any(array['x','NaN']::varchar(1)[]), 2 = any(array[1.5,'3']::int[]), 1.5::float8 = any(array[1.5,'NaN']::float8[]), 1 = all(array['1',2]::int[]);
select * from ac where f = any(array[1,'2.5']::float8[]);
select * from ac where i = any(array[1.6,'7']::int[]);
select i from ac group by i having i = any(array['1',2]::int[]) order by i;
-- stored and prepared
create view av as select array[i,'5']::numeric(4,1)[] a, '{ab}'::varchar(1)[] b from ac;
select * from av;
select pg_get_viewdef('av'::regclass);
create table ad(a varchar(2)[] default array['abc']::varchar(2)[], b int);
insert into ad(b) values (1);
select * from ad;
create table ct as select array['ab']::varchar(1)[] a, '{1.25}'::numeric(3,1)[] b, array['a']::char[] c, '{a}'::char(3)[] d, '{10:00:00.55}'::time(0)[] e;
select a.attname, format_type(a.atttypid, a.atttypmod) from pg_attribute a where attrelid='ct'::regclass and attnum>0 order by attnum;
select * from ct;
prepare p as select array[$1,'5']::int[];
execute p('3');
prepare p2 as select array[$1]::float8[], $2::text, array[[$3],[1]]::numeric[], $4::varchar(1)[];
select parameter_types from pg_prepared_statements where name = 'p2';
create function pa(n int) returns text[] language plpgsql as $$ declare x text[]; begin x := array[n,'z']::varchar(1)[]; return x || array[n,'zz']::text[]; end $$;
select pa(42);
-- the elements are the keys of an index
create table ix(i int, v varchar(3));
insert into ix select g, 'z'||(g%90) from generate_series(3,5000) g;
create index on ix(i);
create index on ix(v);
analyze ix;
explain (costs off) select * from ix where i = any(array[1.6,'7']::int[]);
set plan_cache_mode = force_generic_plan;
prepare p3 as select count(*) from ix where i = any(array[$1,$2]::int[]);
execute p3(3, 4);
select count(*) from ix where v = any(array['z1','z2','z 3']::text[]);
select count(*) from ix where v = any(array['z1x','z2x']::varchar(2)[]);

-- the operator of char(n) or varchar with an array depends on the type of its elements
create table bq(d char(3), v varchar(3), t text); insert into bq values ('a','a ','a '),('b','b','b'),('c  ','c','c  ');create index on bq(d); create index on bq(v);
set enable_seqscan=off;
select d from bq where d = any(array['a ','b ']); select d from bq where d = any(array['a','b ']); select d from bq where d = any(array['a'::text,'b ']); select d from bq where d = any(array['a ','b ']::text[]); select d from bq where d = any('{"a ","b "}'::text[]);select d from bq where d = any('{"a ","b "}');
select v from bq where v = any(array['a ','b ']); select v from bq where v = any(array['a ','b ']::bpchar[]); select v from bq where v = any('{"a ","b "}'::bpchar[]);
reset enable_seqscan;
select d = any(array['a ']::varchar[]), d = any(array['a ','b']::varchar[]), d=any(array['a ']::text[]), d = any(array['a ']), d=any(array['a ']::bpchar[]), d = any(array[v]::varchar[]), d = any(array[v]), d=any(array[v,t]), d = any(array[t]::bpchar[]), d = any(array[v,'c ']), d <> all(array['a ']::varchar[]) from bq order by d;
select v = any(array['a']::bpchar[]), v = any(array[d]), t = any(array[d]), t=any(array[d]::text[]), v=any(array['a ']::char(2)[]), v = any(array[d,v]) from bq order by d;
