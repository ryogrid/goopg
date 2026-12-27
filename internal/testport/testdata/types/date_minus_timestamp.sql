-- P18-167: the type of date - timestamp where one is a literal with a cast
set timezone = 'UTC';
create table t(d date, s timestamp, z timestamptz); insert into t values ('2020-01-31', '2020-02-29 12:30', '2020-02-01 00:00+00');
select (d - s) / 2, (d - s) <= '1 day'::interval, (s - d) * 2, ('2020-01-31'::date - s) / 2, (d - '2020-02-29 12:30'::timestamp) / 2, (z - d) / 2, (d - z) / 2 , (z - s) / 2 from t;
select ('2020-01-31'::date - '2020-02-29 12:30'::timestamp) / 2;
select ('2020-02-29 12:30'::timestamp - '2020-01-31'::date) / 2; select ('2020-02-29 12:30'::timestamptz - '2020-01-31'::date) / 2; select ('2020-02-29 12:30'::date - '2020-01-31'::date) / 2;
select ('2020-01-31'::date - '2020-02-29 12:30'::timestamp) <= '1 day'::interval, pg_typeof('2020-01-31'::date - '2020-02-29 12:30'::timestamp);
