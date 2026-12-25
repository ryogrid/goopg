-- %TYPE and %ROWTYPE in PL/pgSQL.
create type tcol as (p int, q text); create domain dpos as int check (value > 0);
create table tyt(a int, b numeric(5,2), c varchar(3), d dpos, e tcol, f int[], g char(4)); insert into tyt values (1,2.5,'x',3,'(1,z)','{1,2}','ab');
do $$ declare x tyt.b%type; begin x := 1.234; raise notice '%', x; end $$;
do $$ declare x tyt%rowtype; begin select * into x from tyt; raise notice '% % %', x, x.b, x.e; x.b := 1.239; raise notice '%', x.b; end $$;
do $$ declare y numeric(4,1); x y%type; z y%type[]; begin x := 1.26; z := '{1.26}'; raise notice '% %', x, z; end $$;
do $$ declare x tyt.b%type[]; begin x := '{1.234}'; raise notice '%', x; end $$;
do $$ declare x tyt.d%type; begin x := -1; end $$;
do $$ declare x public.tyt.c%type; begin x := 'abcd'; end $$;
do $$ declare x tyt.e%type; begin x := '(5,y)'; raise notice '% %', x, x.q; end $$;
do $$ declare x tyt.f%type; y tyt.g%type := 'k'; begin x := '{5}'; raise notice '% [%]', x || 1, y; end $$;
do $$ declare x nosuch%type; begin end $$;
do $$ declare x nosuch%rowtype; begin end $$;
do $$ declare x public.nosuch%rowtype; begin end $$;
do $$ declare x nosuch.a%type; begin end $$;
do $$
declare
 y int;
 x tyt.zz%type; begin end $$;
do $$ declare a int; begin declare a text; b a%type := 'q'; begin raise notice '%', b; end; end $$;
do $$ begin for i in 1..2 loop declare k i%type := 2.6; begin raise notice '%', k; end; end loop; end $$;
do $$ declare r record; s r%type; begin s := row(1,2); raise notice '%', s; end $$;
create function tf(p numeric(3,1), out o text) as $$ declare x p%type := 1.234; y o%type; begin o := x || '|' || pg_typeof(y); end $$ language plpgsql; select tf(1);
create function tf2(p tyt) returns text as $$ declare x p%type := p; y tyt[]; z tyt%rowtype[]; begin x.a := 9; y := array[x]; z := y; return z; end $$ language plpgsql; select tf2(t) from tyt t;
create function tf3() returns text as $$ declare x tyt.zz%type; begin return 1; end $$ language plpgsql;
create function tf4() returns text as $$
declare x tyt.a%type := 3;
begin return x; end $$ language plpgsql; select tf4();
create function tf5() returns trigger as $$ declare x tyt; n tg_op%type; begin n := tg_op; raise notice '% %', n, new.b; return new; end $$ language plpgsql;
create trigger t before insert on tyt for each row execute function tf5(); insert into tyt(b) values (1);
create table "Q t"("A b" int); do $$ declare x "Q t"."A b"%type := '7'; begin raise notice '%', x+1; end $$;
drop table "Q t"; drop function tf2; drop table tyt cascade; drop type tcol; drop domain dpos; drop function tf, tf4, tf5;
-- The length and the precision of fields.
create domain dpos as int check (value > 0); create type tcol as (b numeric(5,2), c varchar(3), d dpos);
do $$ declare x numeric(5,2)[]; begin x := '{1.234}'; raise notice '%', x; end $$;
do $$ declare x numeric(5,2)[]; begin x := array[1.234]; raise notice '%', x; end $$;
do $$ declare x tcol; begin x.b := 1.239; raise notice '%', x.b; end $$;
do $$ declare x tcol; begin x := row(1.239,'a',1); raise notice '%', x.b; end $$;
do $$ declare x tcol; begin x.c := 'abcd'; raise notice '%', x.c; end $$;
do $$ declare x tcol; begin x := row(1.2,'abcd',1); raise notice '%', x.c; end $$;
do $$ declare x dpos; begin x := -1; end $$;
do $$ declare x varchar(3); begin x := 'abcd'; end $$;
drop type tcol; drop domain dpos;
create table ty3(b numeric(5,2), c varchar(3), f numeric(4,1)[]); insert into ty3 values (1,'a','{1}');
do $$ declare r record; begin select * into r from ty3; r.b := 1.239; raise notice '% %', r.b, r; end $$;
do $$ declare r record; begin select * into r from ty3; r.f := '{1.29}'; raise notice '% %', r.f, r; end $$;
do $$ declare r record; begin select * into r from ty3; r.c := 'abcd'; end $$;
do $$ declare x numeric(3,1); begin x := '1234.5'; end $$;
do $$ declare x numeric(3,1); begin x := 1234.5; end $$;
do $$ declare x numeric(5,2)[]; begin x[2] := 1.239; raise notice '%', x; end $$;
do $$ declare x varchar(2)[]; begin x := array['abc']; end $$;
do $$ declare x int; begin x := 'z'; end $$;
drop table ty3;
