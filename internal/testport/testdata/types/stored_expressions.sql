-- The expressions that DDL stores are analyzed when they are stored. The errors of CHECK
-- and generated columns are shown without position, which goopg does not have for them.
create function try(statement text) returns void language plpgsql as $$
begin
  execute statement;
  raise notice 'ok';
exception when others then
  raise notice '%: %', sqlstate, sqlerrm;
end $$;
\pset tuples_only on
create table g1(a int, b int);
select try('create table b1(a int check (nosuch(a)))');
create table b2(a int default nosuch());
select try('create table b3(a int, check (lower(a) = ''x''))');
select try('create table b4(a int check (a + ''x''::text > 1))');
create table b5(a int default 'x'::text || 1);
create table b6(a int default true);
select try('create table b7(a int check (a))');
select try('create table b8(a int check (nocol > 1))');
create table b9(a int default a);
alter table g1 add check (nosuch(a) > 1);
alter table g1 alter b set default nosuch(1);
alter table g1 alter b set default 'x'::text;
alter table g1 add c int default nosuch(1);
select try('create table b10(a int, b int generated always as (nosuch(a)) stored)');
create index on g1 (nosuch(a));
create index on g1(a) where nosuch(a);
create domain dd as int check (nosuch(value));
create domain de as int default nosuch();
create domain de as int default true;
select try('create table b11(a int check (a in (select 1)))');
select try('create table b12(a int check (sum(a) > 1))');
select try('create table b12(a int check (row_number() over () > 1))');
select try('create table b12(a int check (generate_series(1, a) > 1))');
create table b13(a int default (select 1));
create table b14(a int default sum(1));
create table b15(a int default row_number() over ());
create policy p1 on g1 using (nosuch(a));
create trigger t1 before insert on g1 for each row when (nosuch(new.a)) execute function nosuch();
create statistics s1 on (nosuch(a)), b from g1;
create table pt(a int) partition by range (nosuch(a));
create table pt2(a int) partition by range (a);
create table pt21 partition of pt2 for values from (nosuch()) to (5);
-- Assignment casts of defaults.
create table ok(a int default 2.6, b text default 5, c varchar(3) default 'ab', d date default now(), e int8 default 1::int2,
  f int[] default '{1}', g numeric(4,1) default 1.25, h int check (h is null or h > 0));
insert into ok default values;
select a, b, c, d = current_date, e, f, g, h from ok;
-- The table that is being made, by its name and as a type.
create table own(a int check (own.a > 0), b int, check (own.a > own.b));
create function positive(own) returns bool language plpgsql as $$ begin return $1.b >= 0; end $$;
alter table own add check (positive(own.*));
insert into own values (1, -1);
insert into own values (1, 0);
select satisfies_hash_partition('own'::regclass, 4, 0, variadic array[]::int[]);
