-- A literal is read under the settings, and at the time, of the statement that
-- contains it; a prepared statement and a view keep that.
create table t(a interval, ts timestamp, n int);
set intervalstyle = sql_standard;
prepare p as select extract(epoch from interval '-1 2:03:04'), extract(epoch from '-1 2:03:04'::interval), '-1 2:03:04'::interval = '-1 +2:03:04';
prepare pi as insert into t(a) values ('-1 2:03:04');
prepare q as select count(*) from t where a = '-1 2:03:04';
create view v as select extract(epoch from interval '-1 2:03:04') e;
execute p;
set intervalstyle = postgres;
execute p;
execute pi;
execute q;
select extract(epoch from a) from t;
select * from v;
select extract(epoch from interval '-1 2:03:04'), extract(epoch from '-1 2:03:04'::interval);
insert into t(a) values ('-1 2:03:04');
select extract(epoch from a) from t;
select count(*) from t where a = '-1 2:03:04';
set intervalstyle = sql_standard;
insert into t(a) values ('-1 2:03:04');
select extract(epoch from a) from t;
select count(*) from t where a = '-1 2:03:04';
execute q;
insert into t(n,ts) values (1,'now');
select pg_sleep(0.1);
insert into t(n,ts) values (1,'now');
select count(distinct ts) from t where n = 1;
select 'now'::timestamp > (select max(ts) from t);
set datestyle = 'ISO, DMY';
prepare d as insert into t(n,ts) values (3,'02/03/2020') returning ts;
set datestyle = 'ISO, MDY';
execute d;
insert into t(n,ts) values (3,'02/03/2020') returning ts;
create table tn(ts timestamp, k int);
create table c(x timestamp);
prepare ni as insert into tn(ts) values ('now');
prepare nu as update tn set ts = 'now' where k = 5;
prepare nd as delete from tn where ts < 'now' and k = 6;
insert into c values (clock_timestamp());
select pg_sleep(0.1);
execute ni;
select ts < x from tn, c;
insert into tn values ('2001-01-01', 5), (clock_timestamp(), 6);
execute nu;
execute nd;
select ts < x, k from tn, c;
create view nv as select 'now'::timestamp x, 'today'::date d;
select pg_sleep(0.01);
select x < clock_timestamp()::timestamp - interval '5 ms' from nv;
-- Statements inside functions read literals under the session's settings.
reset all; set timezone = 'America/Los_Angeles'; set datestyle = 'SQL, DMY'; set intervalstyle = sql_standard;
create table z(id serial, tz timestamptz default '2006-08-01 12:00', d date default '02/03/2020', i interval);
create function f() returns void language plpgsql as $$ begin insert into z(tz,d,i) values ('02/03/2006 12:34','01/02/2020','-1 2:03'); update z set tz = '03/04/2007 1:00' where d = '02/03/2020'; execute 'insert into z(tz,i) values (''05/06/2008 7:00'', ''-1 1:00'')'; end $$;
create function g() returns void language sql as $$ insert into z(tz,d,i) values ('02/03/2016 12:34','01/02/2020','-1 2:03') $$;
create table src(a int); create function tf() returns trigger language plpgsql as $$ begin insert into z(tz,d,i) values ('02/03/2018 12:34','01/02/2020','-1 2:03'); return new; end $$;
create trigger t after insert on src for each row execute function tf();
insert into z default values; insert into z(d) values ('04/05/2020');
select f(); select g(); insert into src values (1);
-- One text under other settings, in this and in another session.
insert into z(tz, d, i) values ('02/03/2010 12:00', '02/03/2010', '-1 2:03');
\set QUIET on
\c -
\set QUIET off
set timezone = 'America/New_York';
insert into z(tz, d, i) values ('02/03/2010 12:00', '02/03/2010', '-1 2:03');
set timezone = 'Asia/Tokyo';
insert into z(tz, d, i) values ('02/03/2010 12:00', '02/03/2010', '-1 2:03');
set timezone = 'UTC'; select * from z order by id;
