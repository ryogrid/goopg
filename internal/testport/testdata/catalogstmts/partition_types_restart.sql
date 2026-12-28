-- Bounds of an enum type that another database has too, and that got labels between others, after a restart.
create database other;
\connect other
create type en as enum ('b', 'n18', 'a', 'n17');
create table l (v en) partition by list (v);
\connect postgres
create type en as enum ('a', 'b');
do $$ begin for i in 1..20 loop execute format('alter type en add value ''n%s'' after ''a''', i); end loop; end $$;
create table l (v en, n int) partition by list (v);
create table l1 partition of l for values in ('b', 'n18');
create table l2 partition of l for values in ('a');
create table l3 partition of l default;
create table r (v en, n int) partition by range (v);
create table r1 partition of r for values from ('a') to ('n17');
create table r2 partition of r for values from ('n17') to ('b');
\restart
insert into l values ('b', 1), ('a', 2), ('n18', 3);
select tableoid::regclass, * from l order by n;
insert into r values ('n20', 1), ('n18', 2), ('n17', 3), ('n16', 4), ('n1', 5);
select tableoid::regclass, * from r order by n;
select * from r where v >= 'n17' order by n;
explain (costs off) select * from r where v = 'n18';
explain (costs off) select * from l where v = 'n18';
insert into l values ('n18', 6) returning tableoid::regclass, *;
