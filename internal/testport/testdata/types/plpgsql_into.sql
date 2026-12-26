\set VERBOSITY terse
create function r1(x int) returns text language plpgsql as $$ begin return '[' || x; end $$; select r1(3);
create function r2(x int[]) returns text language plpgsql as $$ begin return '(' || x[1] || ')'; end $$; select r2('{4,5}');
create function r3() returns text language plpgsql as $$ declare a text := '['; b text; begin b := '[' || a || ']'; if b = '[[]' then return ']'; end if; perform '[' || a; return '(' ; end $$; select r3();
do $$ declare a numeric(5,1); b varchar(3); c int; d date; e text; r record; f char(4); g int[]; begin
select 1.26, 'ab', 2.7, '2020-01-02' into a,b,c,d; raise notice '% % % %', a,b,c,d;
select 5, now() is null, 12 into e, b, f; raise notice '% % [%]', e, b, f;
select 3.5::numeric into c; raise notice '%', c; select '{1,2}' into g; raise notice '%', g[2];
select 'abcd' into b; end $$;
do $$ declare c int; begin select 'x1' into c; end $$;
do $$ declare c int; begin execute 'select 2.5' into c; raise notice '%', c; execute 'select 7::text' into c; raise notice '%', c + 1; end $$;
create table rt(a int, b text); do $$ declare c numeric(4,1); x varchar(2); begin insert into rt values (1,'y') returning a, b into c, x; raise notice '% %', c, x; update rt set a = a returning b || 'zzz' into x; end $$;
do $$ declare c date; begin select timestamp '2020-01-02 03:04' into c; raise notice '%', c; end $$;
do $$ declare b bool; begin select 't'::text into b; raise notice '%', b; select 1 into b; raise notice '%', b; end $$;
