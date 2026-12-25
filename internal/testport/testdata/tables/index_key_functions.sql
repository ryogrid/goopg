-- EXTRACT, CAST and the other functions with a syntax of their own are index and
-- partition keys without extra parentheses.
create table ikf (d date, t text, n numeric, i int);
create index ikf1 on ikf (extract(year from d));
create index ikf2 on ikf (cast(n as int), substring(t from 1 for 2) desc nulls last, trim(t) collate "C" text_pattern_ops);
create index ikf3 on ikf (i, coalesce(t, 'x'), overlay(t placing 'a' from 1));
create index ikf4 on ikf (extract(year from d) + 1);
create index ikf4 on ikf (current_date);
create index ikf4 on ikf (i) where d < current_date;
create index ikf5 on ikf (position('a' in t)) where cast(n as int) > 3;
create index ikf6 on ikf (cast(n as numeric(5, 2)), nullif(i, 3), greatest(i, 4));
create unique index ikf7 on ikf (extract(month from d)) include (i);
select pg_get_indexdef(indexrelid) from pg_index where indrelid = 'ikf'::regclass order by 1;
insert into ikf values ('2001-01-01') on conflict (extract(month from d)) do nothing;
insert into ikf values ('2002-01-01') on conflict (extract(month from d)) do nothing;
select * from ikf;
create table ikfp (d date, i int, n numeric) partition by range (extract(year from d), cast(n as int));
create table ikfp1 partition of ikfp for values from (2000, 1) to (2010, 2);
insert into ikfp values ('2005-01-01', 1, 5);
select tableoid::regclass, * from ikfp;
select pg_get_partkeydef('ikfp'::regclass);
drop table ikf, ikfp;
