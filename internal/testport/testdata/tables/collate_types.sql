-- COLLATE is only for types that have a collation, and a column merged with that of a child has the same type modifier and collation.
create type e1 as enum ('z','a'); create type c1 as (x int, y text); create domain dt as text; create domain di as int; create domain de as e1;
create table a (e e1, c c1, d dt, i di, de de, t text, b char(3), n name, ia int[], ta text[], q "char", j jsonb);
-- 1
create index on a (c collate "C"); create index on a (d collate "C"); create index on a (i collate "C"); create index on a (de collate "C"); create index on a (ia collate "C"); create index on a (ta collate "C"); create index on a (n collate "C"); create index on a (q collate "C"); create index on a (j collate "C");
create index on a ((e) collate "C"); create index on a ((case when i=1 then e end) collate "C");
-- 2
select e collate "C" from a; select c collate "C" from a; select d collate "C" from a; select i collate "C" from a; select de collate "C" from a; select ta collate "C" from a; select ia collate "C" from a; select q collate "C" from a; select '{a}'::e1[] collate "C";
select 1 from a order by e collate "C"; select 1 from a where e collate "C" = 'a';
-- 3
create table b1 (x dt collate "C"); create table b2 (x di collate "C"); create table b3 (x de collate "C"); create table b4 (x e1[] collate "C"); create table b5 (x text[] collate "C"); create table b6 (x int[] collate "C"); create table b7 (x name collate "C"); create table b8 (x char(4) collate "C"); create table b9 (x "char" collate "C"); create table b10 (x a collate "C"); create table b11 (x numeric(4,1) collate "C");
alter table a add column z1 e1 collate "C"; alter table a add column z2 text collate "C";
create type cd as (x text collate "C");
create table p (e e1, t text) partition by range (e collate "C"); create table p (e e1, t text) partition by range (t collate "C"); create table p2 (e e1) partition by list ((e) collate "C");
-- 4
create table par (a int); create table chi (a int, v varchar(5), n numeric(5,2), t text collate "C", g text, ch char(3), ar int[], dd dt) inherits (par);
alter table par add column v varchar(5); alter table par add column n numeric; alter table par add column n numeric(5,2); alter table par add column t text; alter table par add column g varchar; alter table par add column ch char(4); alter table par add column ar text[]; alter table par add column ar int[]; alter table par add column dd text; alter table par add column dd dt;
-- 5
create table pe (x int) partition by list (x); create table pe1 partition of pe for values in ('1'::text); create table pd (x de) partition by list (x); create table pd1 partition of pd for values in ('a'::e1); create table pd2 partition of pd for values in ('z');
create table pc (x c1) partition by range (x); create table pc1 partition of pc for values from (row(1,'a')) to (row(2,'a')::c1);
create table pn (x numeric) partition by range (x); create table pn1 partition of pn for values from (1::int) to (2.5::float8); create table pn2 partition of pn for values from ('3'::text) to (4);
create table px (x text) partition by list (x); create table px1 partition of px for values in ('a'::e1); create table px2 partition of px for values in (5);
