CREATE TABLE base_tbl (a int PRIMARY KEY, b text DEFAULT 'Unspecified'); INSERT INTO base_tbl SELECT i, 'Row ' || i FROM generate_series(-2, 2) g(i);
CREATE VIEW rw_view1 AS SELECT b AS bb, a AS aa FROM base_tbl;
CREATE FUNCTION rw_view1_aa(x rw_view1) RETURNS int AS $$ SELECT x.aa $$ LANGUAGE sql;
select rw_view1_aa(v) from rw_view1 v; 
UPDATE rw_view1 v SET bb='Updated row 2' WHERE rw_view1_aa(v)=2 RETURNING rw_view1_aa(v), v.bb;
create function bt(x base_tbl) returns int language sql as 'select x.a'; select bt(b) from base_tbl b; select bt(v) from rw_view1 v; select bt(base_tbl.*) from base_tbl; select (b).bt from base_tbl b;
create table rt(a int, b text);  create function ty(rt) returns text language sql as $$select 'rt'$$; create function ty(text) returns text language sql as $$select 'text'$$; create function ty2(record) returns text language plpgsql as $$begin return 'record'; end$$;
create function tf() returns trigger language plpgsql as $$declare r rt; q record; begin raise notice '% % %', ty(NEW), ty2(NEW), 1; r := NEW; raise notice '% % %', ty(r), ty2(r), r; q := NEW; raise notice '%', ty2(q); if NEW is distinct from OLD then raise notice 'diff'; end if; if TG_OP = 'UPDATE' and OLD = NEW then raise notice 'same'; end if; return NEW; end$$;
create trigger t before insert or update on rt for each row execute function tf(); insert into rt values (1, 'x y'); update rt set b = 'z,'; update rt set a = 1; select * from rt;
create type st as (total int, n int); create function f1(s st) returns int language sql as 'select (s).total'; select f1(row(5,2)::st); create type en as enum ('a'); create function f2(en) returns text language sql as $$select 'e' || $1$$; select f2('a'); select f2('a'::en);
create function s1(anyarray, anyarray) returns anyarray language plpgsql immutable as $$begin return $1 || $2; end$$; create function f1(anyarray) returns anyarray language sql immutable as 'select $1';
create aggregate a1(anyarray) (stype = anyarray, sfunc = s1, finalfunc = f1);
create function ea(x real[]) returns real[] language sql as 'select x';  select pg_typeof(a1(array[1.0::real])), pg_typeof(a1(array[1::int8]));
create function ff(int) returns text language sql as $$select 'r' || $1$$; create aggregate a2(int) (stype = int, sfunc = int4pl, initcond = 1, finalfunc = ff); select a2(x), pg_typeof(a2(x)), length(a2(x)) from generate_series(1,3) x;
create table pk1 (a int, b int) partition by range (plusone(a)); create function plusone(int) returns int language sql immutable as 'select $1+1';create table pk1 (a int, b int) partition by range (plusone(a));
create function plusv(int) returns int language sql as 'select $1+1';create table pk2 (a int, b int) partition by range (plusv(a)); create table pk1a partition of pk1 for values from (0) to (10); insert into pk1 values (1,1); insert into pk1 values (9,1); select * from pk1a; select * from pk1 where plusone(a) = 2; create index on pk1 (plusone(b)); create index on pk1 (nofn(b)); create index on pk1(a) where nofn(a) = 1; 
\d pk1
create table ix(a int, b text); create index on ix (nofn(a)); create index on ix(a) where nofn(a) = 1; create index on ix ((a+nocol));
