select interval '3 4' day to hour, '3 4'::interval day to hour, interval '1:2' minute to second, interval '1:2' minute to second(1), interval '3 4' hour, interval '-3 4' day to hour, interval '5 1:2' minute to second, interval '-1:2' minute to second, interval '3 4 hours', interval '1.5 4 hours';
select interval '1:2:3' minute to second, interval '1:2.5' minute to second, '1:2'::interval minute to second, cast('7 8' as interval hour);
select interval '1 2 3 hours';
select interval '1 day 3 4 hours';
create table iv1(a interval minute to second, b interval day to hour, c interval(2)); insert into iv1 values ('1:2','3 4','1.236'), ('1:2:3', '4', '5'); select * from iv1; update iv1 set a = '3:4', b='1 1'; select * from iv1; \d iv1
create table iv2 as select interval '3 4' day to hour x, a::interval hour to minute y, a::interval(3) z from iv1; \d iv2
select trim('  x '), trim(both 'xy'), trim('xaxb','x'), trim(leading 'ab','a'), collation for ('a'::text), timestamptz '2020-01-01 00:00+00' at time zone 'UTC' + interval '1 day', (timestamp '2020-01-01' at time zone 'UTC')::date;
