-- Defaults, checks, generated columns, bodies and the like keep the values that their literals
-- have when they are made, whatever the settings are later.
set datestyle to 'iso, dmy'; set timezone to 'UTC'; set intervalstyle to 'sql_standard';
create table t (id int, d date default '01/02/2020', ts timestamptz default '2020-01-01 12:00', i interval default '-1 2:03:04',
 d2 date default date '01/02/2020' + 1, t text default '01/02/2020'::date::text, td date default 'today' , tn timestamptz default 'now');
create table c (d date check (d > '01/02/2020'), e date generated always as (case when d > '02/03/2020' then d else '01/04/2020' end) stored);
create table p (d date) partition by range (d);
create table p1 partition of p for values from ('01/02/2020') to ('01/03/2020');
create view v as select '01/02/2020'::date as d;
create materialized view mv as select '01/02/2020'::date as d, '2020-01-01 12:00'::timestamptz as ts, d as d1 from (values ('03/02/2020'::date)) x(d);
create function f() returns date language sql begin atomic select '01/02/2020'::date; end;
create function fr() returns interval language sql return interval '-1 2:03:04';
create function fd(d date default '01/02/2020') returns date language sql as 'select d';
create table ix (d date); create index ixi on ix (d) where d > '01/02/2020';
create domain dd as date default '01/02/2020' check (value > '01/01/2020');
create table tt (id int, d dd);
create table al (id int);
alter table al add column d date default '01/02/2020';
alter table al add column e date; alter table al alter e set default '01/02/2020';
create function trg() returns trigger language plpgsql as $$ begin new.id := -1; return new; end $$;
create table tw (id int, d date);
create trigger trg before insert on tw for each row when (new.d > '01/02/2020') execute function trg();
set datestyle to 'iso, mdy'; set timezone to 'Asia/Tokyo'; set intervalstyle to 'postgres';
insert into t (id) values (1); select id, d, ts, i, d2, t, td between current_date - 1 and current_date from t;
insert into c values ('2020-01-15');
insert into c values ('2020-02-15'); select * from c;
select * from v; refresh materialized view mv; select * from mv;
select f(), fr(), fd();
insert into tt (id) values (1); select * from tt;
insert into al values (1); select * from al;
insert into tw values (1, '2020-01-15'), (2, '2020-02-15'); select * from tw;
set datestyle to 'iso, dmy'; set timezone to 'UTC';
create table w (d date check (d in ('01/02/2020', '02/02/2020')), e date default coalesce(null::date, '03/02/2020'), i interval check (i > '-1 2:00'));
create function g1(x date, y int) returns boolean language sql return x > '01/02/2020' and y = 1;
create function g2(x date) returns date language sql begin atomic insert into w (d) values ('01/02/2020'); select greatest(x, '05/02/2020'); end;
create procedure g3() language sql begin atomic insert into w (d) values ('02/02/2020'); update w set e = '04/02/2020' where d = '02/02/2020'; end;
create view vv as select case when true then '01/02/2020' else d end as c, d in ('01/02/2020') as b, coalesce(d, '03/02/2020') from w;
create table arr (a date[] default '{01/02/2020}', b date[] default array['01/02/2020'::date], r daterange default '[01/02/2020,03/02/2020)');
set datestyle to 'iso, mdy'; set timezone to 'Asia/Tokyo';
select g1('2020-01-15', 1), g1('2020-02-15', 1), g2('2020-01-01'); call g3(); select * from w; select * from vv;
insert into arr default values; select * from arr;
set datestyle to 'iso, dmy';
create domain ddt as date; create domain dar as date[];
create table arr2 (a ddt default '01/02/2020', b dar default '{01/02/2020,NULL}', x int[] default '{1, 2}', ts tstzrange[] default array['[01/02/2020 10:00,02/02/2020 10:00)'::tstzrange],
  check (a = any ('{01/02/2020}'::date[])), check (a::date <@ '[01/02/2020,03/02/2020)'::daterange));
set datestyle to 'iso, mdy';
insert into arr2 default values; select * from arr2;
