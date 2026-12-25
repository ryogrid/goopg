select '{{1,2},{3,4}}'::int[][];
select '{1,2}'::int array;
select '{1,2}'::int array[4];
select '{1,2}'::int[3];
select '{{1,2},{3,4}}'::int[2][2], '{a}'::character varying(3)[];
select '{ab}'::char[], '{1:2:3.456}'::time(0)[], array['abc']::varchar(2)[], array[1.25,2]::numeric(3,1)[], '{99.99}'::numeric(2,1)[];
select array[1,2]::varchar(1)[], '{abc}'::varchar(2)[] = '{ab}'::varchar[], pg_typeof('{ab}'::varchar(1)[]);
create table ta as select '{abc}'::varchar(2)[] a, '{1}'::numeric(3,1)[] n; \d ta
explain (verbose, costs off) select '{abc}'::varchar(2)[], a::varchar(1)[] from ta;
create view va as select '{abc}'::varchar(2)[] a, a::varchar(1)[] b, '{1}'::numeric(3,1)[] c from ta; \d+ va
select * from va; drop table ta cascade;
do $$ declare x varchar[]; begin x := '{abc,d}'::varchar(2)[]; raise notice '%', x; end $$;
set timezone='Asia/Tokyo';
select '{abcd,ef}'::char(3)[], '{abcd,ef}'::varchar(2)[], '{1.25,2.36}'::numeric(4,1)[], '{101}'::bit(3)[], '{1 day}'::interval hour[];
select cast('{abcd,ef}' as varchar(2)[]), cast('{2020-01-01 1:2:3.456}' as timestamp(1)[]), '{1:2:3.456}'::time(1)[];
select '{{1,2},{3,4}}'::int[][], '{1,2}'::int array, '{1,2}'::int array[4], '{1,2}'::int[3], '{a}'::character varying(3)[];
select '{1:2:3.456}'::time(1) with time zone[], '{1}'::double precision[], '{ab}'::"char"[], '{x}'::bpchar(3)[], '{1}'::dec(3,1)[], '{1}'::bit varying(3)[];
select width_bucket(5, array[1,3,4,10]), width_bucket(5.5::float8, array[1,3,4,10]::float8[]), width_bucket('b'::text, array['a','c']), width_bucket(1, array[]::int[]), width_bucket(5, array[3,4,null]), width_bucket(5, array[[3,4],[5,6]]), width_bucket(now(), array[now()]);
select width_bucket(null::int, array[1,2]), width_bucket(1.5, array[1,2,3]);
select width_bucket(5, '{1,3,4,10}'), width_bucket('5', array[1,2]);
create table s1(p int, q text); insert into s1 values (1,'a');
create view v1(u,w) as select p, q from s1; create view v2 as select p, q from s1;
select row_to_json(s) from v1 s; select row_to_json(s) from v1 s(x,y); select row_to_json(s) from v2 s(x); select row_to_json(s) from s1 s(x,y); select to_jsonb(s) from (select 1 a, 2 b) s(c,d);
select s from v1 s(x,y); select row_to_json(s.*) from v1 s(x,y); select json_agg(s) from v1 s(x,y);
create table at1(b varchar[], c text[], d int[]); insert into at1 values ('{1,2}', '{3}', '{4}');
alter table at1 alter b type int[]; alter table at1 alter c type int; alter table at1 alter d type int; alter table at1 alter d type bigint[]; alter table at1 alter d type text; alter table at1 alter b type text[];
select * from at1;
create table iv(i interval hour to minute, j interval minute, k interval second(1), l interval year);
copy iv from stdin;
2	2	2.36	2
1:30	5	\N	3-4
\.
insert into iv values ('2','2','2.36','2'), ('1 2:03:04','1 2:03:04','1 2:03:04.56','1-2 3');
select * from iv; select interval '2' hour to minute, '2'::interval minute, '{2,3}'::interval minute[];
copy s1 to stdout with ; copy s1 to stdout with (format csv); copy s1 to stdout with csv header;
drop table s1, at1, iv cascade;
