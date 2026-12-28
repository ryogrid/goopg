-- Every way into a field of a variable of a composite type or of a table's, and of NEW
-- and OLD, converts the value and checks the domain of the field.
\set SHOW_CONTEXT never
create domain pos as int check (value > 0);
create domain nn as int not null;
create domain short as varchar(3) check (value <> 'bad');
create domain posarr as int[] check (value[1] > 0);
create table u(id int, p pos, n nn default 1, s short, v varchar(3), b bpchar(4), m numeric(4,1), d date, a posarr);
create type c as (id int, p pos, n nn, s short, v varchar(3), b bpchar(4), m numeric(4,1), d date, a posarr);
create type inner_t as (x pos, y varchar(2));
create type outer_t as (k int, i inner_t);
create table w(k int, i inner_t);
-- run a body and report the outcome
create function t(decl text, body text) returns text language plpgsql as $f$
declare o text;
begin
  execute 'create or replace function run() returns text language plpgsql as $b$ declare ' || decl || ' begin ' || body || ' end $b$';
  select run() into o; return o;
exception when others then return sqlstate || ' ' || sqlerrm;
end $f$;
create table forms(n int, f text);
insert into forms values
 (1, '%T := %V;'), (2, 'select %V into %T;'), (3, 'select 1, %V into k, %T;'), (4, 'execute $q$select %V$q$ into %T;'),
 (5, 'execute $q$select 1, %V$q$ into k, %T;'), (6, 'for %T in select %V loop exit; end loop;'), (7, 'for k, %T in select 1, %V loop exit; end loop;'),
 (8, 'open cu for select %V; fetch cu into %T;'), (9, 'open cu for select 1, %V; fetch cu into k, %T;'),
 (10, 'insert into ret values (1) returning %V into %T;'), (11, 'foreach %T in array array[%V] loop exit; end loop;'),
 (12, 'for k, %T in execute $q$select 1, %V$q$ loop exit; end loop;'), (13, 'call pr(%V, %T);'), (14, 'update ret set a = 1 returning 1, %V into k, %T;');
create table ret(a int); insert into ret values (1);
create table vals(fld text, v text);
insert into vals values ('p','-7'), ('p','7'), ('p','null::int'), ('p','7.6'), ('p','''5'''), ('p','''x'''::text), ('n','null::int'), ('n','null'), ('n','3'),
 ('s','''abcd'''), ('s','''bad'''::text), ('s','''ab'''), ('s','''abc  '''), ('v','''abcd'''), ('v','''abc  '''), ('v','12345'), ('b','''abcdef'''), ('b','''ab'''), ('b','''ab''::text'), ('m','12345.6'), ('m','1.26'), ('m','1.26::float8'),
 ('d','now()::timestamp - now()::timestamp + ''2020-01-02 03:04''::timestamp'), ('d','''2020-01-02 03:04''::text'), ('d','5'), ('a','array[-1]'), ('a','array[1,2]'), ('a','array[2.6]'), ('a','''{-3}''::text');
create procedure pr(x anyelement, inout y anyelement) language plpgsql as $$ begin y := x; end $$;
select ty, n, v.fld, v.v, t('k int; cu refcursor; r ' || ty || ' := row(1, 1, 1, null, null, null, null, null, null);',
  replace(replace(f, '%T', 'r.' || v.fld), '%V', v.v) || ' return r::text || coalesce(r.' || v.fld || '::text, ''null'');')
from (values ('u'), ('c')) x(ty), forms, vals v where n <> 13 and (ty = 'u' or n in (1, 3)) and (n in (1, 2, 11) or v.v in ('-7', '''abcd''', 'null::int', 'array[-1]')) order by ty, n, v.fld, v.v collate "C";
-- records without a value yet
select ty, v.fld, v.v, t('k int; r ' || ty || ';', 'r.' || v.fld || ' := ' || v.v || '; return r::text;') from (values ('u'), ('c')) x(ty), vals v order by ty, v.fld, v.v collate "C";
select n, t('k int; cu refcursor; r c;', replace(replace(f, '%T', 'r.p'), '%V', '-7') || ' return r::text;') from forms order by 1;
-- whole rows
create table wf(n int, f text);
insert into wf values (1, 'r := %V;'), (2, 'select %S into r;'), (3, 'execute $q$select %S$q$ into r;'), (4, 'for r in select %S loop exit; end loop;'),
 (5, 'open cu for select %S; fetch cu into r;'), (6, 'insert into ret values (1) returning %S into r;'), (7, 'for r in execute $q$select %S$q$ loop exit; end loop;'), (8, 'r := row(1,1,1); r := %V;'), (9, 'select %V into r;'), (10, 'foreach r in array array[%V] loop exit; end loop;'), (11, 'q := %V; r := q;');
create table wv(v text);
insert into wv values ('1, -7'), ('1, 7'), ('1, 7, null::int'), ('1, 7, 3'), ('1'), ('1, 7.6, 3'), ('1, 7, 3, ''abcd'''), ('1, 7, 3, ''bad'''), ('1, 7, 3, ''ab'', ''abcd'''), ('1, 7, 3, ''ab'', ''abc  '', ''a'', 1.26, ''2020-01-01''::date, array[-1]'), ('1, 7, 3, ''ab'', ''abc  '', ''a'', 1.26, ''2020-01-01''::date, array[1]'), ('1, 7, 3, ''ab'', ''abc'', ''a'', 12345.6'), ('1, ''7''::text, 3');
select ty, n, v, t('k int; cu refcursor; q record; r ' || ty || ';', replace(replace(f, '%V', 'row(' || v || ')'), '%S', v) || ' return r::text;')
from (values ('u'), ('c')) x(ty), wf, wv where ty = 'u' or n in (1, 2, 11) order by ty, n, v collate "C";
-- nested
select ty, a, t('r ' || ty || ';', a || ' return r::text;') from (values ('w'), ('outer_t')) x(ty),
 (values ('r.i := row(-1, ''ab'');'), ('r.i.x := -1;'), ('r.i.x := 1; r.i.y := ''abc'';'), ('r.i := row(1, ''abc'');'), ('r := row(1, row(-1, ''ab''));'), ('r := row(1, row(1, ''ab''));'), ('r.i.x := 1; r.i.x := null;'),
  ('select row(-1, ''ab'') into r.i;'), ('select 1, row(-1, ''ab'') into r;'), ('select row(-1, ''ab'')::inner_t into r.i;'), ('r.i.x := 2; select 5, r.i into r;')) y(a) order by ty, a collate "C";
-- get diagnostics
select t('r ' || x || ';', 'perform 1 from ret where false; get diagnostics r.p = row_count; return r::text;') from (values ('u'), ('c')) y(x);
select t('r u;', 'perform 1 from ret; get diagnostics r.v = pg_context; return r::text;');
select t('r u; k int;', 'perform 1 from ret where false; get diagnostics k = row_count, r.p = row_count; return r::text;');
-- the value before a refused assignment stays
select n, t('k int := 0; cu refcursor; r u := row(1, 1, 1);', 'begin ' || replace(replace(f, '%T', 'r.p'), '%V', '-7') || ' exception when check_violation then null; end; return r::text || k;') from forms where n <> 13 order by 1;
-- NEW and OLD
create function tr(op text, rec text, body text) returns text language plpgsql as $f$
declare o text;
begin
  truncate u; insert into u(id, p) values (1, 1);
  execute 'create or replace function trf() returns trigger language plpgsql as $b$ declare k int; cu refcursor; q record; begin ' || body || ' return ' || case when op = 'delete' then 'old' else 'new' end || '; end $b$';
  execute 'create or replace trigger tg before insert or update or delete on u for each row execute function trf()';
  begin
    execute case op when 'insert' then 'insert into u(id, p) values (9, 5)' when 'update' then 'update u set id = 9' else 'delete from u' end || ' returning u::text' into o;
  exception when others then o := sqlstate || ' ' || sqlerrm; end;
  execute 'drop trigger tg on u';
  return coalesce(o, 'none') || ' / ' || coalesce((select string_agg(u::text, ' ' order by u::text) from u), '');
end $f$;
select op, rec, n, v.fld, v.v, tr(op, rec, replace(replace(f, '%T', rec || '.' || v.fld), '%V', v.v))
from (values ('insert'), ('update'), ('delete')) x(op), (values ('new'), ('old')) y(rec), forms, vals v where n <> 13 and (op = 'insert' or n < 4) and v.v in ('-7', '7.6', '''abcd''', 'null::int', 'array[-1]') order by op, rec, n, v.fld, v.v collate "C";
select op, tr(op, 'new', a) from (values ('insert'), ('update'), ('delete')) x(op), (values ('select 7 into new.p; if new.id = 9 then select -7 into new.p; end if;'), ('begin select -7 into new.p; exception when check_violation then null; end;'),
 ('begin select 77, -7 into new.id, new.p; exception when check_violation then null; end;'), ('begin new.p := -7; exception when check_violation then null; end;'),
 ('perform 1 from ret where false; get diagnostics new.p = row_count;'), ('new.p := 3; select new.* into q; raise notice ''%'', q;'), ('new.a := array[1,2]; new.a[1] := -1;'), ('new.a[1] := -1;'), ('new.a[1] := 4;'), ('new := null;')) y(a) order by op, a collate "C";
-- char(n)
do $$ declare r c; s u; begin
  r.b := 'ab'; s.b := 'ab';
  raise notice '[%] [%] [%] [%] [%]', r.b::text, s.b::text, r.b || 'x', length(s.b), r.b = 'ab';
end $$;
-- an element of a domain over an array with a length
create domain rates as numeric(4,2)[] check (value[1] < 50);
create table rt(id int, r rates);
do $$ declare r rates; f rt; begin r[1] := 1.23456; f.r[2] := 1.23456; raise notice '% %', r, f; end $$;
do $$ declare f rt; begin f.r[1] := 121; end $$;
do $$ declare f rt; begin f.r[1] := 60; end $$;
-- NEW and OLD assigned as whole rows, and the fields after it
create table t(id int, p pos, s varchar(3)); create table o(id int, p pos, s varchar(3));
insert into o values (1, 2, 'abc');
create function whole() returns trigger language plpgsql as $$ declare r t; begin
 case tg_argv[0]
 when 'select' then select * into new from o; new.p := 9; raise notice '% %', new, new::text;
 when 'variable' then r := row(5, 6, 'x'); new := r; raise notice '% %', new, new.p; new.id := 8; raise notice '%', new; insert into o select new.*;
 when 'null' then new := null; raise notice '%', new; new := old; raise notice '%', new; select old.id into new.id;
 when 'for' then for new in select * from o order by id loop raise notice '% %', new, new.id; end loop;
 when 'none' then select * into old from o where false; raise notice '% %', old, old.p; select * into new from o where false; raise notice '% %', new, new.p;
 when 'old' then old := new; old.p := 44; raise notice '%', old;
 end case;
 raise notice '% %', tg_argv, array_length(tg_argv, 1); return new; end $$;
create trigger a before insert on t for each row execute function whole('select', '', ' a b', 'NULL', 'x"\{,}'); insert into t values (3, 3, 'c'); drop trigger a on t;
create trigger a before insert on t for each row execute function whole('variable'); insert into t values (3, 3, 'c'); drop trigger a on t;
create trigger a before update on t for each row execute function whole('null'); update t set p = p + 100; drop trigger a on t;
create trigger a before insert on t for each row execute function whole('for'); insert into t values (3, 3, 'c'); drop trigger a on t;
create trigger a before insert on t for each row execute function whole('none'); insert into t values (3, 33, 'c'); drop trigger a on t;
create trigger a before update on t for each row execute function whole('old'); update t set p = 2 where id = 8; drop trigger a on t;
table t; table o;
