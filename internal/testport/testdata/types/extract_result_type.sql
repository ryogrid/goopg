-- EXTRACT is numeric and date_part is double precision for every field, so that a
-- division of a whole number has a fraction.
select pg_typeof(extract(year from date '2021-3-4')), extract(year from date '2021-3-4')/2, extract(epoch from timestamp '2021-3-4 1:2:3.5'), extract(second from time '1:2:3.25');
create table xx as select extract(year from d) y, extract(second from d::timestamp) s, extract(year from d)/2 h, sum(extract(year from d)) over () w from (values(date '2021-3-4'),(date '2020-3-4')) v(d);
select attname, atttypid::regtype from pg_attribute where attrelid='xx'::regclass and attnum>0 order by attnum;
select * from xx;
select sum(extract(year from d)),avg(extract(year from d)), pg_typeof(sum(extract(year from d))) from (values(date '2021-3-4'),(date '2020-3-4')) v(d);
select extract(year from d)%7, -extract(year from d), extract(year from d)*1.5, extract(year from d)=2021, extract(year from d)::int/2, case when d>'2020-5-5' then extract(year from d) else 1.0 end/2, coalesce(extract(year from d),1)/2 from (values(date '2021-3-4'),(date '2020-3-4')) v(d);
select extract(year from d)/2, count(*) from (values(date '2021-3-4'),(date '2020-3-4')) v(d) group by 1 order by 1;
select extract(year from d) as y from (values(date '2021-3-4'),(date '2020-3-4')) v(d) union select 5 order by 1;
select extract(year from d)||'a', extract(year from d) in (2021,5), extract(year from d) between 2020.5 and 2022, array[extract(year from d)] from (values(date '2021-3-4'),(null)) v(d);
drop table xx;
select extract(day from interval '3 days')/2, extract(year from interval '27 months')/4, extract(hour from time '3:4')/2, extract(year from date 'infinity'), extract(day from date 'infinity'), extract(julian from date '2020-1-1')/2;
select date_part('year',date '2021-1-1')/2, pg_typeof(date_part('year',date '2021-1-1')), date_part('day',interval '3 days')/2;
do $$ declare r numeric; begin r := extract(year from date '2021-1-1')/2; raise notice '%', r; if extract(month from date '2021-7-1')/2 = 3.5 then raise notice 'ok'; end if; end $$;
create function xf(date) returns int language plpgsql as $$ begin return extract(year from $1); end $$; select xf('2021-1-1'); drop function xf;
create table xx(d date, g numeric generated always as (extract(year from d)/2) stored, i int); insert into xx(d,i) select date '2021-3-4', extract(year from date '2021-1-1'); select * from xx; insert into xx(d) values('2021-7-1'); insert into xx(d) values('2021-6-1'); drop table xx;
select row_number() over (partition by extract(year from d)/2) , max(extract(year from d)), min(extract(month from d)) from (values(date '2021-3-4'),(date '2020-3-4')) v(d) group by d;
prepare q(int) as select extract(year from d)=$1, extract(year from d)+$1 from (values(date '2021-3-4')) v(d); execute q(2021);
create table xx(d date,ts timestamp, i interval); insert into xx values('2021-3-4','2021-3-4 1:2:3.5','27 months 3 days 0.25 sec'),('2020-3-4','2021-3-4 1:2:3','1 hour');
select date_part('year',d)/2, date_part('second',ts), date_part('epoch',ts)/7, date_part('hour',ts)/2, date_part('day',i)/2, date_part('second',i), date_part('epoch',i) from xx;
select date_part('year',d)/2, count(*) from xx group by 1 order by 1;
select date_part('year',d)::int/2, date_part('year',d)=2021, date_part('year',d)*1.5, sum(date_part('year',d)) over(), pg_typeof(date_part('year',d)) from xx;
create table xy as select date_part('year',d) y, date_part('second',ts) s, date_part('year',d)/2 h from xx; select * from xy; select attname, atttypid::regtype from pg_attribute where attrelid='xy'::regclass and attnum>0 order by attnum;
drop table xx, xy;
select date_part('year',date 'infinity'), date_part('year',date '-infinity')+1, date_part('day',date 'infinity');
create table xx(d date, f float8); insert into xx values('2021-3-4',2021),('2020-3-4',3); create index on xx(f); 
select a.d,b.f from xx a join xx b on date_part('year',a.d)=b.f; select * from xx where f=date_part('year',d); select f from xx where f=date_part('year',date '2021-1-1'); select max(date_part('month',d)), avg(date_part('year',d)), stddev(date_part('year',d)) from xx; select date_part('month',d)::text, round(date_part('year',d)) from xx; drop table xx;
