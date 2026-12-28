-- P18-178: time becomes timetz with the offset of the session's time zone
set timezone = 'America/New_York';
select '05:00'::time::timetz, '05:00'::timetz, cast('05:00'::text as timetz), ('05:00'::text)::time::timetz, timetz('05:00'::time), '05:00-08'::timetz::time, now()::timetz = now()::timetz, '2020-07-01 05:00+00'::timestamptz::timetz, '2020-07-01 05:00+00'::timestamptz::time, timetz('2020-01-01 05:00+00'::timestamptz);
create table z(t time, z timetz default '01:02'::time); insert into z(t) values ('05:00'); update z set z = t; select * from z; insert into z values ('1:00', '2:00'::time); select * from z;
alter table z alter t type timetz; select * from z; select coalesce(null::timetz, '05:00'::time), greatest('05:00'::time, '05:00+00'::timetz); select '05:00'::time in ('10:00+00'::timetz), array['05:00'::time, '05:00+00'::timetz], '05:00'::time = any(array['05:00-05'::timetz]);
set timezone = 'Asia/Kolkata'; select '05:00'::time::timetz, '05:00'::timetz; prepare q as select t::time::timetz from z; execute q; set timezone = 'UTC'; execute q;
do $$ declare z timetz; begin z := '05:00'::time; raise notice '%', z; end $$;
select '05:00'::time + '10:00-03'::timetz, '1 hour'::interval::time::timetz; select date '2020-01-01' + '05:00'::time::timetz;
set timezone = 'America/New_York'; reset enable_seqscan;
select '05:00'::time < '10:00+00'::timetz, '05:00-05'::timetz < '10:00+00'::timetz, '05:00-05'::timetz > '10:00+00'::timetz, '10:00+00'::timetz > '05:00'::time, '05:00'::time::timetz;
create table zz(t time, z timetz); insert into zz values ('05:00', '10:00+00'), ('05:00', '05:00-05'); select t < z, t > z, t = z, z < t, t::timetz < z from zz; select * from zz order by z;
explain (costs off, verbose) select t < z from zz where t = z; create index on zz(t); create index on zz(z); set enable_seqscan = off; explain (costs off) select * from zz where t = '05:00-05'::timetz; explain (costs off) select * from zz where z = '05:00'::time; select * from zz where z = '05:00'::time; select a.t, b.z from zzz a join zz b on a.t = b.z; select * from zz where t in (select z from zz);
