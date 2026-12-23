-- The fields that name the object of an error.
\set VERBOSITY verbose
\set SHOW_CONTEXT never
create schema s1;
create domain s1.nn as int not null;
create domain pos as int constraint cc check (value > 0);
create table s1.p (a int primary key, b int not null, c int constraint ck check (c > 0), d s1.nn default 1, e pos,
  f text unique, g int unique nulls not distinct);
create table ch (a int references s1.p, x int unique deferrable initially deferred);
insert into s1.p (a) values (1);
insert into s1.p (a, b, c) values (1, 1, -1);
insert into s1.p (a, b, d) values (1, 1, null);
insert into s1.p (a, b, e) values (1, 1, -1);
insert into s1.p (a, b, f) values (1, 1, 'x');
insert into s1.p (a, b, g) values (1, 1, 2);
insert into s1.p (a, b, f, g) values (2, 1, 'x', 1);
insert into s1.p (a, b) values (3, 1);
update s1.p set b = null;
update s1.p set c = -1;
update s1.p set e = -1;
insert into s1.p (a, b, f) values (1, 1, 'x') on conflict (f) do update set b = null;
copy s1.p (a, b) from stdin;
9	\N
\.
insert into ch values (7);
insert into ch values (1);
update ch set a = 9;
delete from s1.p;
update s1.p set a = 10;
insert into ch values (77) \bind \g
begin;
insert into ch values (null, 1), (null, 1);
commit;
create table et (r int, exclude (r with =));
insert into et values (1);
insert into et values (1);

-- partitions
create table pt (a int, b int) partition by range (a);
insert into pt values (1);
create table pt1 partition of pt for values from (0) to (10);
insert into pt1 values (20);
create table ptd partition of pt default;
insert into pt values (20, 1), (1, null);
create table pt2 partition of pt for values from (10) to (30);
create table pt3 (a int, b int);
insert into pt3 values (500, 1);
alter table pt attach partition pt3 for values from (100) to (200);

-- existing rows
alter table pt alter b set not null;
alter table pt add constraint zz check (b > 5);
insert into pt3 values (500, 1);
create unique index u3 on pt3 (b);
alter domain pos add check (value > 100);
insert into s1.p (a, b, e) values (5, 5, 5);
alter domain pos add check (value > 100);

select 0::pos;
select null::s1.nn;

-- PL/pgSQL
do $$ begin raise exception 'x' using column = 'c1', constraint = 'c2', datatype = 'd', table = 't', schema = 's'; end $$;
do $$ begin raise exception 'x' using column = 'c1', column = 'c2'; end $$;
do $$ declare s text; t text; k text; n text; y text;
begin
  insert into s1.p (a, b, c) values (1, 1, -1);
exception when others then
  get stacked diagnostics s = schema_name, t = table_name, k = column_name, n = constraint_name, y = pg_datatype_name;
  raise notice '% % [%] % [%]', s, t, k, n, y;
end $$;
