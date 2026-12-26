-- Rows of records and composite types as arguments and results of functions
create type two4 as (f1 int4, f2 int4);
create type nest as (a int, b two4);
do $$ declare d nest; r record; begin d := row(1, row(2,3)); raise notice '% %', (d).b.f2, (d.b).f2; select d as x, 1 as y into r; raise notice '%', (r.x).b; raise notice '%', (r.x).b.f1; raise notice '%', r.x.a; end $$;
create function getf1(x record) returns int language plpgsql as $$ begin return x.f1; end $$;
select getf1(1);
select getf1(row(1,2)), getf1(row(3,4)::two4), getf1(t) from (values (7,8)) t(f1,f2);
create table tt4(f1 int, f2 text); insert into tt4 values (5,'x');
select getf1(tt4) from tt4;
create function getf2(record) returns int language plpgsql as $$ begin return $1.f2; end $$;
select getf2(row(1,2)); select getf2(row(1,2)::two4);
create function ret4(int) returns two4 language plpgsql as $$ declare r record; begin
 case $1 when 1 then return row(1,2); when 2 then return row(1,2::int8); when 3 then return row(1); when 4 then select 1 as a, 2 as b into r; return r; when 5 then select 1 as a, 2.5 as b into r; return r; when 6 then return null; when 7 then return row(1,2)::two4; when 8 then return ret4(1); when 9 then return (select row(1,2)); when 10 then return 5; when 11 then return row('1', 2); when 12 then return r; else return '(1,2)'; end case; end $$;
select ret4(1); select ret4(2); select ret4(3); select ret4(4); select ret4(5); select ret4(6); select ret4(7); select ret4(8); select ret4(9); select ret4(10); select ret4(11); select ret4(12); select ret4(13);
create function rs4(int) returns setof two4 language plpgsql as $$ declare r record; v two4; t tt4; begin
 case $1 when 1 then return next row(1,2); when 2 then return next row(1,2::int8); when 3 then return next v; when 4 then return next r; when 5 then return next t; when 6 then return next null; when 7 then return next 4; else for r in select 1, 2 loop return next r; end loop; end case; end $$;
select rs4(1); select rs4(2); select rs4(3); select rs4(4); select rs4(5); select rs4(6); select rs4(7); select rs4(8);
create function rt4(int) returns tt4 language plpgsql as $$ declare r tt4; begin select * into r from tt4 limit 1; if $1 = 1 then return r; end if; return row(1,'b'::text); end $$;
select rt4(1), rt4(2); alter table tt4 drop column f1; select rt4(1); select rt4(2);
do $$ declare r record; x record; begin r := ret4(1); raise notice '% %', r, r.f2; r := (select t from (select 1 as q) t); raise notice '%', r; end $$;
drop function getf1, getf2, ret4, rs4, rt4; drop table tt4; drop type nest, two4;
create function getf1(x record) returns int language plpgsql as $$ begin return x.f1; end $$;
select getf1(row(1,2));
select getf1(1);
drop function getf1;
create type two4 as (f1 int4, f2 int4);
create type nest as (a int, b two4);
do $$ declare d nest; begin d := row(1, row(2,3)); raise notice '%', (d).b.f2; end $$;
do $$ declare d nest; begin d := row(1, row(2,3)); raise notice '%', (d.b).f2; end $$;
do $$ declare d nest; begin d := row(1, row(2,3)); raise notice '%', d.b; end $$;
do $$ declare d nest; begin d.b := row(2,3); raise notice '%', (d.b).f1; end $$;
do $$ declare d nest; begin d.b.f1 := 7; raise notice '%', (d.b).f1; raise notice '%', (d.b).f1 + 1; raise notice '%', (d.b) = row(7,null)::two4; end $$;
do $$ declare d nest; begin raise notice '%', (d.b).f1; end $$;
do $$ declare r record; begin select row(1,2)::two4 as x, 1 as y into r; raise notice '%', (r.x).f2; end $$;
drop type nest, two4;
