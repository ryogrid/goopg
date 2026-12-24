-- COPY with ON_ERROR, REJECT_LIMIT and LOG_VERBOSITY.
set timezone='UTC';
create type mood as enum ('sad','ok'); create domain nn as int not null check (value > 0); create domain dt as text check (length(value) < 4);
create table e (id int, i int, n numeric(4,1), v varchar(3), c char(2), d date, ts timestamptz, u uuid, j jsonb, a int[], b bool, m mood, r int4range, x nn, y dt, by bytea, rc regclass, iv interval, ip inet, va varchar(2)[], f float8, s smallint);
\set VERBOSITY default
copy e (id, i, n, v, x) from stdin with (on_error ignore, log_verbosity verbose);
1	1	1.25	abc	1
2	x	1.25	abc	1
3	1	12345	abc	1
4	1	NaN	abcd	1
5	1	1	abc   	1
6	99999999999	1	abc	1
7	1	1	abc	0
8	1	1	abc	\N
9	\N	\N	\N	9
\.
copy e (id, c, d, ts, u, j, x) from stdin with (on_error ignore, log_verbosity verbose);
11	ab	2024-02-30	now	\N	\N	1
12	abc	\N	\N	\N	\N	1
13	ab	2024-02-29	2024-01-01 99:00	\N	\N	1
14	ab	\N	\N	zz	\N	1
15	ab	\N	\N	a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11	{"a":	1
16	ab	2024-02-29	2024-01-01 10:00+00	a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11	{"a": 1}	1
\.
copy e (id, a, b, m, r, y, x) from stdin with (on_error ignore, log_verbosity verbose);
21	{1,x}	\N	\N	\N	\N	1
22	{1,2	\N	\N	\N	\N	1
23	\N	maybe	\N	\N	\N	1
24	\N	\N	happy	\N	\N	1
25	\N	\N	\N	[5,1)	\N	1
26	\N	\N	\N	\N	long	1
27	{1,2}	t	sad	[1,5]	abc	1
\.
copy e (id, by, rc, iv, ip, va, f, s, x) from stdin with (on_error ignore, log_verbosity verbose);
31	\\xzz	\N	\N	\N	\N	\N	\N	1
32	\N	nosuch	\N	\N	\N	\N	\N	1
33	\N	\N	1 foo	\N	\N	\N	\N	1
34	\N	\N	\N	1.2.3	\N	\N	\N	1
35	\N	\N	\N	\N	{abc}	\N	\N	1
36	\N	\N	\N	\N	\N	1e999	\N	1
37	\N	\N	\N	\N	\N	\N	40000	1
38	\\x01	e	1 day	1.2.3.4	{ab}	1e3	4	1
\.
select * from e order by id;
create table f (a int, b text, c int default 7);
copy f from stdin with (on_error ignore, format csv);
1,"x
y",3
z,"x
y",3
2,q,
\.
copy f from stdin with (on_error ignore, reject_limit 1);
x	1	1
y	1	1
\.
copy f from stdin with (on_error ignore, reject_limit 2, log_verbosity silent);
x	1	1
y	1	1
5	1	1
\.
copy f from stdin with (on_error ignore, log_verbosity silent, default '\D');
6	1	\D
x	1	\D
\.
copy f from stdin with (on_error ignore);
6	1
\.
copy f from stdin with (on_error ignore);
6	1	1	1
\.
copy f from stdin with (on_error stop);
x	1	1
\.
copy f from stdin with (reject_limit 3);
copy f from stdin with (format binary, on_error ignore);
create function tf() returns trigger language plpgsql as $$ begin raise notice '% % %', tg_when, tg_level, tg_op; return new; end $$;
create trigger t1 before insert on f for each statement execute function tf(); create trigger t2 after insert on f for each row execute function tf(); create trigger t3 after insert on f for each statement execute function tf();
copy f from stdin with (on_error ignore) where a > 7;
x	1	1
7	1	1
8	1	1
\.
select * from f; 
