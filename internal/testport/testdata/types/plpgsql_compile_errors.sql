\set SHOW_CONTEXT always
create function a1() returns int language plpgsql as $x$ declare a nosuch; begin end $x$;
do $$ declare a nosuch; begin end $$;
do 'declare b text = ''x''; a nosuch; begin end';
do $$ begin raise notice '%'; end $$;
do $$ declare c constant int := 1; begin c := 2; end $$;
set check_function_bodies = off;
create function a3() returns int language plpgsql as $$ declare c constant int := 1; begin
c := 2; end $$; select a3(); do $$ begin perform a3(); end $$;
create function a4() returns trigger language plpgsql as $$ begin raise notice '%'; end $$; create table t(a int); create trigger t before insert on t for each row execute function a4(); insert into t values (1);
create function a6() returns int language sql as $$ select nosuch $$; select a6();
create function b1(a int, out b int) language plpgsql as $$ declare a int := a + 1; b text := 'x'; begin raise notice '% % %', a, b, $1; b := 'y'; end $$; select b1(5);
create function b2() returns int language plpgsql as $$ declare a int; a text; begin end $$; select b2();
create function b3() returns void language plpgsql as $$ begin
 return 5; end $$; select b3();
create function b4() returns int language plpgsql as $$ begin return; end $$; select b4();
create function b5() returns setof int language plpgsql as $$ begin return 1; end $$; select b5();
create function b6() returns int language plpgsql as $$ begin return next 1; end $$; select b6();
create function b7() returns int language plpgsql as $$ begin return query select 1; end $$; select b7();
create procedure b8() language plpgsql as $$ begin return 1; end $$; call b8();
create function b9(out a int) language plpgsql as $$ begin a := 1; return a; end $$; select b9();
create function b10(out a int) returns setof int language plpgsql as $$ begin a := 1; return next a; end $$; select b10();
create function b11() returns setof int language plpgsql as $$ begin return next; end $$; select b11();
set check_function_bodies = on;
create function d3() returns void language plpgsql as $$ begin
 return 5; end $$;
create function d4() returns int language plpgsql as $$ begin return; end $$;
create function d5() returns setof int language plpgsql as $$ begin return 1; end $$;
create function d6() returns int language plpgsql as $$ begin return next 1; end $$;
create procedure d8() language plpgsql as $$ begin return 1; end $$;
create function d2() returns int language plpgsql as $$ declare a int; a text; begin end $$;
create function d9() returns int language plpgsql as $$ begin raise notice '%'; end $$;
create function d10() returns void language plpgsql as $$ begin null; return; end $$; select d10();
create function d11() returns trigger language plpgsql as $$ begin return; end $$;
create procedure d12(inout a int) language plpgsql as $$ begin a := 3; return; end $$; call d12(1);
do $$ begin null; if true then continue; end if; end $$;
