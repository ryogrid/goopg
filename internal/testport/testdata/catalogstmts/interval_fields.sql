select interval '3 4' day to hour, '3 4'::interval day to hour, interval '1:2' minute to second, interval '1:2' minute to second(1), interval '3 4' hour, interval '-3 4' day to hour, interval '5 1:2' minute to second, interval '-1:2' minute to second, interval '3 4 hours', interval '1.5 4 hours';
select interval '1:2:3' minute to second, interval '1:2.5' minute to second, '1:2'::interval minute to second, cast('7 8' as interval hour);
select interval '1 2 3 hours';
select interval '1 day 3 4 hours';
create table iv1(a interval minute to second, b interval day to hour, c interval(2)); insert into iv1 values ('1:2','3 4','1.236'), ('1:2:3', '4', '5'); select * from iv1; update iv1 set a = '3:4', b='1 1'; select * from iv1; \d iv1
create table iv2 as select interval '3 4' day to hour x, a::interval hour to minute y, a::interval(3) z from iv1; \d iv2
select trim('  x '), trim(both 'xy'), trim('xaxb','x'), trim(leading 'ab','a'), collation for ('a'::text), timestamptz '2020-01-01 00:00+00' at time zone 'UTC' + interval '1 day', (timestamp '2020-01-01' at time zone 'UTC')::date;
select '1.26'::interval(1), interval(1) '1.26', '1.26'::interval second(1), cast('1.26' as interval(1)), ('1.26'::text)::interval(1), interval '1.26'::interval(1);
select interval '1:2.5', '1:2.5'::interval, interval '1 2:03.4567' day to second(2), interval '1 2:03.45678' hour to second(2), interval '1:2.5' hour to second, interval '-1:2.5';
select 'infinity'::interval::interval day to minute, 'infinity'::interval::interval(2), ('-infinity'::interval)::interval year, interval 'infinity' second(2);
select '2562047788:00:54.775807'::interval second(2);
select '-2562047788:00:54.775807'::interval::interval(2);
create table iv3(a interval(2), b interval year, c interval second(1)); insert into iv3 values ('infinity','-infinity','1:2.55'), (interval '1.239 s', interval '1 year 2 mon', '1 day 2.36'); select * from iv3;
insert into iv3(a) select '2562047788:00:54.775807'::interval;
select a::interval(0), a::interval minute, cast(a as interval second(1)) from iv3;
create view iv4 as select a::interval(0) x, '1.26'::interval(1) y, a::interval day to second(1) z from iv3; select pg_get_viewdef('iv4'); select * from iv4;
select format_type(atttypid, atttypmod) from pg_attribute where attrelid = 'iv4'::regclass and attnum > 0;
