-- Date and time literals in a function are read by the settings of the session.
set timezone='America/New_York'; set datestyle='ISO, MDY';
create function g1(v text) returns text language plpgsql as $f$ declare a text; begin execute 'select ' || v into a; return a; end $f$;
create function g2() returns text language plpgsql as $f$ declare a text; begin select timestamptz '2020-03-08 01:30' into a; return a; end $f$;
create function g3() returns text language sql as $f$ select (timestamptz '2020-03-08 01:30')::text $f$;
create table tt(t timestamp); insert into tt values ('2020-03-08 01:00'),('2020-03-08 02:00'); create index on tt(t);
select g1($$timestamptz '2020-03-08 01:30'$$), g2(), g3();
select g1($$(select count(*) from tt where t < timestamptz '2020-03-08 01:30')$$), g1($$timestamp '2020-03-08 01:30' = timestamptz '2020-03-08 01:30'$$), g1($$('2020-03-08 01:30'::timestamp)::timestamptz$$), g1('current_setting(''timezone'')'), g1('timestamptz ''2020-03-08 01:30''::text');
set enable_seqscan=off; select g1($$(select count(*) from tt where t < timestamptz '2020-03-08 01:30')$$);
set datestyle='SQL, DMY'; select g1($$date '03/04/2020' = make_date(2020,4,3)$$);
do $f$ begin create temp table w(z timestamptz); insert into w values ('2020-03-08 01:30'), (timestamptz '2020-03-08 01:30'); update w set z = '2020-07-08 01:30' where z = timestamptz '2020-03-08 01:30'; end $f$; select z = '2020-07-08 01:30' from w;
