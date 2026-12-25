-- The type modifier of an array holds for each element.
create table cc(c char(2)[], t timestamp(0)[], ti time(0)[], iv interval(0)[], tz timestamptz(0)[], y interval year[]);
copy cc(c) from stdin;
{a,abc}
\.
copy cc from stdin;
{a,NULL}	{2020-01-01 00:00:00.7,infinity}	{23:59:59.7}	{1 day 00:00:01.6,-infinity}	{2020-01-01 00:00:00.7+02}	{1 year 5 mons}
\.
insert into cc values ('{ab}', '{2020-01-01 00:00:00.7}', '{00:00:00.7}', '{00:00:00.7}', '{2020-01-01 00:00:00.7+02}', '{1 year 5 mons}');
insert into cc(t, tz) values (array['2020-01-01 00:00:00.7'::timestamp], array[timestamptz '2020-01-01 00:00:00.7+02']) returning t;
insert into cc(c) values ('{abc}');
set timezone = 'UTC';
select * from cc;
select t[1] = '2020-01-01 00:00:01' from cc where t[2] is null;
