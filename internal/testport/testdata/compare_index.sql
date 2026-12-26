-- Index scans for a comparison of two types. A timestamp column with a timestamptz
-- in the hour a clock is turned is left out: PostgreSQL's index scan misses rows there.
set timezone='America/New_York'; set datestyle='ISO, MDY';
create table f(id int, f4 real, f8 float8, d date, t timestamp, z timestamptz, k int);
insert into f select row_number() over (), v::real, v::float8, null,null,null, 1 from (values ('0.1'),('0.10000000149011612'),('0.2'),('-0.1'),('1'),('16777216'),('16777217'),('16777218'),('Infinity'),('-Infinity'),('NaN'),('0'),('3e38'),('1e-45'),('7.1'),('7.1')) x(v);
insert into f select 1000+row_number() over (), null,null, v::date, null,null, 1 from (values ('2020-03-07'),('2020-03-08'),('2020-03-09'),('2020-10-31'),('2020-11-01'),('2020-11-02'),('infinity'),('-infinity'),('300000-01-01'),('2020-06-15')) x(v);
insert into f select 2000+g, null,null,null, timestamp '2020-03-08 00:00' + g*interval '30 min', timestamptz '2020-03-08 00:00' + g*interval '30 min', 1 from generate_series(0,10) g;
insert into f select 3000+g, null,null,null, timestamp '2020-11-01 00:00' + g*interval '30 min', timestamptz '2020-11-01 00:00' + g*interval '30 min', 1 from generate_series(0,10) g;
insert into f select 4000+g, g/7.0, g/7.0, date '2021-01-01'+g, timestamp '2021-01-01 12:00' + g*interval '1 day', timestamptz '2021-01-01 00:00' + g*interval '1 day', 1 from generate_series(0,300) g;
insert into f values (5000,null,null,null,'infinity','infinity',1),(5001,null,null,null,'-infinity','-infinity',1);
create table nf as select * from f;
create index f_f4 on f(f4); create index f_kf4 on f(k,f4); create index f_f4d on f(f4 desc);
create index f_f8 on f(f8); create index f_kf8 on f(k,f8); create index f_f8d on f(f8 desc);
create index f_d on f(d); create index f_kd on f(k,d); create index f_dd on f(d desc);
create index f_t on f(t); create index f_kt on f(k,t); create index f_td on f(t desc);
create index f_z on f(z); create index f_kz on f(k,z); create index f_zd on f(z desc);
analyze f; analyze nf; set enable_seqscan=off;
-- One line for a column and a value: for <, <=, =, >=, > and three conditions,
-- how many rows an index finds, and "!" if a sequential scan finds others.
create function chk(c text, v text) returns text language plpgsql as $f$
declare op record; cond record; a text; b text; r text := '';
begin
  for op in select o from unnest(array['<', '<=', '=', '>=', '>']) o loop
    for cond in select w from unnest(array[format('%s %s %s', c, op.o, v), format('k = 1 and %s %s %s', c, op.o, v), format('%s %s %s', v, op.o, c)]) w loop
      execute 'select concat_ws(''/'', count(*), sum(id::int8), min(id), max(id)) from f where ' || cond.w into a;
      execute 'select concat_ws(''/'', count(*), sum(id::int8), min(id), max(id)) from nf where ' || cond.w into b;
      r := r || ' ' || split_part(a, '/', 1);
      if a <> b then r := r || '!'; end if;
    end loop;
  end loop;
  return r;
end $f$;
select c, v, chk(c, v) from (values
  ('f4', $$0.1$$),
  ('f4', $$0.1::float8$$),
  ('f4', $$0.1::real$$),
  ('f4', $$0.10000000149011612::float8$$),
  ('f4', $$0.10000000149011612$$),
  ('f4', $$16777217$$),
  ('f4', $$16777217::int8$$),
  ('f4', $$16777216$$),
  ('f4', $$'7.1'::float8$$),
  ('f4', $$7.1$$),
  ('f4', $$1e300::float8$$),
  ('f4', $$'-1e300'::float8$$),
  ('f4', $$'NaN'::float8$$),
  ('f4', $$'Infinity'::float8$$),
  ('f4', $$'Infinity'::real$$),
  ('f4', $$0::int2$$),
  ('f4', $$1::numeric$$),
  ('f4', $$0.1::numeric$$),
  ('f4', $$1e-46::float8$$),
  ('f8', $$0.1$$),
  ('f8', $$0.1::float8$$),
  ('f8', $$0.1::real$$),
  ('f8', $$0.10000000149011612::float8$$),
  ('f8', $$0.10000000149011612$$),
  ('f8', $$16777217$$),
  ('f8', $$16777217::int8$$),
  ('f8', $$16777216$$),
  ('f8', $$'7.1'::float8$$),
  ('f8', $$7.1$$),
  ('f8', $$1e300::float8$$),
  ('f8', $$'-1e300'::float8$$),
  ('f8', $$'NaN'::float8$$),
  ('f8', $$'Infinity'::float8$$),
  ('f8', $$'Infinity'::real$$),
  ('f8', $$0::int2$$),
  ('f8', $$1::numeric$$),
  ('f8', $$0.1::numeric$$),
  ('f8', $$1e-46::float8$$),
  ('d', $$timestamptz '2020-03-08 01:30'$$),
  ('d', $$timestamptz '2020-03-08 03:30'$$),
  ('d', $$timestamptz '2020-03-08 03:00'$$),
  ('d', $$timestamptz '2020-11-01 01:30-04'$$),
  ('d', $$timestamptz '2020-11-01 01:30-05'$$),
  ('d', $$timestamptz '2020-11-01 02:00'$$),
  ('d', $$timestamptz '2020-11-01 00:00'$$),
  ('d', $$timestamptz 'infinity'$$),
  ('d', $$timestamptz '-infinity'$$),
  ('d', $$timestamptz '2020-06-15 00:00'$$),
  ('d', $$timestamptz '2020-06-15 01:00'$$),
  ('d', $$timestamp '2020-03-08 02:30'$$),
  ('d', $$timestamp '2020-03-08 03:30'$$),
  ('d', $$timestamp '2020-11-01 01:30'$$),
  ('d', $$timestamp '2020-11-01 00:00'$$),
  ('d', $$timestamp 'infinity'$$),
  ('d', $$timestamp '2020-06-15 12:00'$$),
  ('d', $$date '2020-03-08'$$),
  ('d', $$date '2020-11-01'$$),
  ('d', $$date '2020-06-15'$$),
  ('d', $$date '300000-01-01'$$),
  ('d', $$date 'infinity'$$),
  ('d', $$date '-infinity'$$),
  ('t', $$timestamptz '2020-03-08 01:30'$$),
  ('t', $$timestamptz '2020-11-01 01:30-04'$$),
  ('t', $$timestamptz '2020-11-01 01:30-05'$$),
  ('t', $$timestamptz '2020-11-01 02:00'$$),
  ('t', $$timestamptz '2020-11-01 00:00'$$),
  ('t', $$timestamptz 'infinity'$$),
  ('t', $$timestamptz '-infinity'$$),
  ('t', $$timestamptz '2020-06-15 00:00'$$),
  ('t', $$timestamptz '2020-06-15 01:00'$$),
  ('t', $$timestamp '2020-03-08 02:30'$$),
  ('t', $$timestamp '2020-03-08 03:30'$$),
  ('t', $$timestamp '2020-11-01 01:30'$$),
  ('t', $$timestamp '2020-11-01 00:00'$$),
  ('t', $$timestamp 'infinity'$$),
  ('t', $$timestamp '2020-06-15 12:00'$$),
  ('t', $$date '2020-03-08'$$),
  ('t', $$date '2020-11-01'$$),
  ('t', $$date '2020-06-15'$$),
  ('t', $$date '300000-01-01'$$),
  ('t', $$date 'infinity'$$),
  ('t', $$date '-infinity'$$),
  ('z', $$timestamptz '2020-03-08 01:30'$$),
  ('z', $$timestamptz '2020-03-08 03:30'$$),
  ('z', $$timestamptz '2020-03-08 03:00'$$),
  ('z', $$timestamptz '2020-11-01 01:30-04'$$),
  ('z', $$timestamptz '2020-11-01 01:30-05'$$),
  ('z', $$timestamptz '2020-11-01 02:00'$$),
  ('z', $$timestamptz '2020-11-01 00:00'$$),
  ('z', $$timestamptz 'infinity'$$),
  ('z', $$timestamptz '-infinity'$$),
  ('z', $$timestamptz '2020-06-15 00:00'$$),
  ('z', $$timestamptz '2020-06-15 01:00'$$),
  ('z', $$timestamp '2020-03-08 02:30'$$),
  ('z', $$timestamp '2020-03-08 03:30'$$),
  ('z', $$timestamp '2020-11-01 01:30'$$),
  ('z', $$timestamp '2020-11-01 00:00'$$),
  ('z', $$timestamp 'infinity'$$),
  ('z', $$timestamp '2020-06-15 12:00'$$),
  ('z', $$date '2020-03-08'$$),
  ('z', $$date '2020-11-01'$$),
  ('z', $$date '2020-06-15'$$),
  ('z', $$date '300000-01-01'$$),
  ('z', $$date 'infinity'$$),
  ('z', $$date '-infinity'$$)) x(c, v);
set enable_hashjoin=off; set enable_mergejoin=off; select 'd=d', count(*) from nf n join f on f.d = n.d where n.id < 4005 and f.id < 4100;
set enable_hashjoin=off; set enable_mergejoin=off; select 'd<d', count(*) from nf n join f on f.d < n.d where n.id < 4005 and f.id < 4100;
set enable_hashjoin=off; set enable_mergejoin=off; select 'd<=d', count(*) from nf n join f on f.d <= n.d where n.id < 4005 and f.id < 4100;
set enable_hashjoin=off; set enable_mergejoin=off; select 'd>d', count(*) from nf n join f on f.d > n.d where n.id < 4005 and f.id < 4100;
set enable_hashjoin=off; set enable_mergejoin=off; select 'd>=d', count(*) from nf n join f on f.d >= n.d where n.id < 4005 and f.id < 4100;
set enable_hashjoin=off; set enable_mergejoin=off; select 'd=t', count(*) from nf n join f on f.d = n.t where n.id < 4005 and f.id < 4100;
set enable_hashjoin=off; set enable_mergejoin=off; select 'd<t', count(*) from nf n join f on f.d < n.t where n.id < 4005 and f.id < 4100;
set enable_hashjoin=off; set enable_mergejoin=off; select 'd<=t', count(*) from nf n join f on f.d <= n.t where n.id < 4005 and f.id < 4100;
set enable_hashjoin=off; set enable_mergejoin=off; select 'd>t', count(*) from nf n join f on f.d > n.t where n.id < 4005 and f.id < 4100;
set enable_hashjoin=off; set enable_mergejoin=off; select 'd>=t', count(*) from nf n join f on f.d >= n.t where n.id < 4005 and f.id < 4100;
set enable_hashjoin=off; set enable_mergejoin=off; select 'd=z', count(*) from nf n join f on f.d = n.z where n.id < 4005 and f.id < 4100;
set enable_hashjoin=off; set enable_mergejoin=off; select 'd<z', count(*) from nf n join f on f.d < n.z where n.id < 4005 and f.id < 4100;
set enable_hashjoin=off; set enable_mergejoin=off; select 'd<=z', count(*) from nf n join f on f.d <= n.z where n.id < 4005 and f.id < 4100;
set enable_hashjoin=off; set enable_mergejoin=off; select 'd>z', count(*) from nf n join f on f.d > n.z where n.id < 4005 and f.id < 4100;
set enable_hashjoin=off; set enable_mergejoin=off; select 'd>=z', count(*) from nf n join f on f.d >= n.z where n.id < 4005 and f.id < 4100;
set enable_hashjoin=off; set enable_mergejoin=off; select 't=d', count(*) from nf n join f on f.t = n.d where n.id < 4005 and f.id < 4100;
set enable_hashjoin=off; set enable_mergejoin=off; select 't<d', count(*) from nf n join f on f.t < n.d where n.id < 4005 and f.id < 4100;
set enable_hashjoin=off; set enable_mergejoin=off; select 't<=d', count(*) from nf n join f on f.t <= n.d where n.id < 4005 and f.id < 4100;
set enable_hashjoin=off; set enable_mergejoin=off; select 't>d', count(*) from nf n join f on f.t > n.d where n.id < 4005 and f.id < 4100;
set enable_hashjoin=off; set enable_mergejoin=off; select 't>=d', count(*) from nf n join f on f.t >= n.d where n.id < 4005 and f.id < 4100;
set enable_hashjoin=off; set enable_mergejoin=off; select 't=t', count(*) from nf n join f on f.t = n.t where n.id < 4005 and f.id < 4100;
set enable_hashjoin=off; set enable_mergejoin=off; select 't<t', count(*) from nf n join f on f.t < n.t where n.id < 4005 and f.id < 4100;
set enable_hashjoin=off; set enable_mergejoin=off; select 't<=t', count(*) from nf n join f on f.t <= n.t where n.id < 4005 and f.id < 4100;
set enable_hashjoin=off; set enable_mergejoin=off; select 't>t', count(*) from nf n join f on f.t > n.t where n.id < 4005 and f.id < 4100;
set enable_hashjoin=off; set enable_mergejoin=off; select 't>=t', count(*) from nf n join f on f.t >= n.t where n.id < 4005 and f.id < 4100;
set enable_hashjoin=off; set enable_mergejoin=off; select 'z=d', count(*) from nf n join f on f.z = n.d where n.id < 4005 and f.id < 4100;
set enable_hashjoin=off; set enable_mergejoin=off; select 'z<d', count(*) from nf n join f on f.z < n.d where n.id < 4005 and f.id < 4100;
set enable_hashjoin=off; set enable_mergejoin=off; select 'z<=d', count(*) from nf n join f on f.z <= n.d where n.id < 4005 and f.id < 4100;
set enable_hashjoin=off; set enable_mergejoin=off; select 'z>d', count(*) from nf n join f on f.z > n.d where n.id < 4005 and f.id < 4100;
set enable_hashjoin=off; set enable_mergejoin=off; select 'z>=d', count(*) from nf n join f on f.z >= n.d where n.id < 4005 and f.id < 4100;
set enable_hashjoin=off; set enable_mergejoin=off; select 'z=t', count(*) from nf n join f on f.z = n.t where n.id < 4005 and f.id < 4100;
set enable_hashjoin=off; set enable_mergejoin=off; select 'z<t', count(*) from nf n join f on f.z < n.t where n.id < 4005 and f.id < 4100;
set enable_hashjoin=off; set enable_mergejoin=off; select 'z<=t', count(*) from nf n join f on f.z <= n.t where n.id < 4005 and f.id < 4100;
set enable_hashjoin=off; set enable_mergejoin=off; select 'z>t', count(*) from nf n join f on f.z > n.t where n.id < 4005 and f.id < 4100;
set enable_hashjoin=off; set enable_mergejoin=off; select 'z>=t', count(*) from nf n join f on f.z >= n.t where n.id < 4005 and f.id < 4100;
set enable_hashjoin=off; set enable_mergejoin=off; select 'z=z', count(*) from nf n join f on f.z = n.z where n.id < 4005 and f.id < 4100;
set enable_hashjoin=off; set enable_mergejoin=off; select 'z<z', count(*) from nf n join f on f.z < n.z where n.id < 4005 and f.id < 4100;
set enable_hashjoin=off; set enable_mergejoin=off; select 'z<=z', count(*) from nf n join f on f.z <= n.z where n.id < 4005 and f.id < 4100;
set enable_hashjoin=off; set enable_mergejoin=off; select 'z>z', count(*) from nf n join f on f.z > n.z where n.id < 4005 and f.id < 4100;
set enable_hashjoin=off; set enable_mergejoin=off; select 'z>=z', count(*) from nf n join f on f.z >= n.z where n.id < 4005 and f.id < 4100;
select 'f4=f8', count(*) from nf n join f on f.f4 = n.f8 where n.id < 4005 and f.id < 4100;
select 'f4<f8', count(*) from nf n join f on f.f4 < n.f8 where n.id < 4005 and f.id < 4100;
select 'f4<=f8', count(*) from nf n join f on f.f4 <= n.f8 where n.id < 4005 and f.id < 4100;
select 'f4>f8', count(*) from nf n join f on f.f4 > n.f8 where n.id < 4005 and f.id < 4100;
select 'f4>=f8', count(*) from nf n join f on f.f4 >= n.f8 where n.id < 4005 and f.id < 4100;
select 'f8=f4', count(*) from nf n join f on f.f8 = n.f4 where n.id < 4005 and f.id < 4100;
select 'f8<f4', count(*) from nf n join f on f.f8 < n.f4 where n.id < 4005 and f.id < 4100;
select 'f8<=f4', count(*) from nf n join f on f.f8 <= n.f4 where n.id < 4005 and f.id < 4100;
select 'f8>f4', count(*) from nf n join f on f.f8 > n.f4 where n.id < 4005 and f.id < 4100;
select 'f8>=f4', count(*) from nf n join f on f.f8 >= n.f4 where n.id < 4005 and f.id < 4100;
prepare p1(float8) as select count(*) from f where f4 = $1; execute p1(0.1); execute p1(0.10000000149011612); prepare p2(timestamptz) as select count(*) from f where t > $1; execute p2('2020-11-01 01:30'); prepare p3(timestamp) as select count(*) from f where d >= $1; execute p3('2020-06-15 12:00'); set plan_cache_mode=force_generic_plan; execute p1(0.10000000149011612); execute p2('2020-11-01 01:30'); execute p3('2020-06-15 12:00');
select count(*) from f where f4 = 0.1 or f4 = 7.1; select count(*) from f where f4 = 0.1::real or f4 = 7.1::real; select count(*) from f where f4 in (0.1,7.1); select count(*) from f where z = '2020-03-08 03:30'::timestamp or z='2020-03-08'::timestamp; select count(*) from f where d < '2020-03-08 12:00'::timestamp or d < '2020-03-07 12:00'::timestamp; select count(*) from f where d between '2020-03-08 12:00'::timestamp and '2021-02-03 04:00'::timestamptz; select count(*) from f where (d,id) < ('2020-03-08 12:00'::timestamp, 5); select f.id, (select count(*) from f g where g.f4 = f.f8), (select count(*) from f g where g.d <= f.t) from f where id in (1,2,4,2003);
update f set k = 2 where f4 = 7.1::real; update f set k = 3 where f4 = 7.1; update f set k=4 where d = '2020-06-15'::timestamptz; select id,k from f where k<>1 order by 1; delete from f where z = '2020-03-08 03:30'::timestamp;
