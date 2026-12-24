-- Assignments to parts of variables in PL/pgSQL.
create function failing(code text) returns text language plpgsql as $$
begin
  execute 'do ' || quote_literal(code);
  return 'no error';
exception when others then return sqlstate || ' ' || sqlerrm;
end $$;
create type pair as (x int, y text);
create type deep as (p pair, n int[], ps pair[]);
create domain posints as int[] check (value[1] > 0);
create table t (id int, a int[], c pair, d deep);
do $$
declare a int[] := '{1,2,3}'; b text[]; i int := 2; s text;
begin
  a[i] := 20; a[i + 2] = 40; raise notice '%', a;
  a[2:3] := array[7, 8]; raise notice '%', a;
  a[:i] := '{70,80}'; raise notice '%', a;
  a[-1] := 5; raise notice '%', a;
  b[2] := 'x "y"'; raise notice '% %', b, array_dims(b);
  b[3] := i; b['1'] := now() is null; raise notice '%', b;
  b[1:2] := array['p', 'q'];
  b[a[2] - 79] := 'nested'; raise notice '%', b;
  a := null; a[1:2] := '{1,2}'; a[1] := null; raise notice '%', a;
  a := '{{1,2},{3,4}}'; a[2][1] := 30; raise notice '%', a;
end $$;
select failing($$ declare a int[]; begin a[null] := 1; end $$);
select failing($$ declare a int[] := '{{1}}'; begin a[1] := 1; end $$);
select failing($$ declare a int[]; begin a[1] := 'x'; end $$);
select failing($$ declare a int; begin a[1] := 1; end $$);
select failing($$ declare a int[]; begin a[1].x := 1; end $$);
do $$
declare d deep; p pair; ps pair[]; r record;
begin
  d.p.x := 1; d.n[2] := 5; d.ps[1].y := 'one'; raise notice '%', d;
  d.p := row(3, 'three'); raise notice '% %', d, d.p;
  p.x := 7; p.y := 'seven'; raise notice '%', p;
  ps[1] := p; ps[2].x := 8; ps[2].y := 'eight'; raise notice '%', ps;
  ps[1].y := null; raise notice '% %', ps, ps[1];
  select 1 as i, '{1,2}'::int[] as arr, p as q into r;
  r.arr[2] := 22; r.q.y := 'in record'; raise notice '% % %', r, r.arr, r.q;
end $$;
select failing($$ declare r record; begin select 1 as i into r; r.z[1] := 2; end $$);
select failing($$ declare p pair; begin p.z.a := 2; end $$);
select failing($$ declare p deep; begin p.p.zz := 2; end $$);
select failing($$ declare v posints := '{1}'; begin v[2] := 5; raise notice '%', v; v[1] := -1; end $$);
create function trg() returns trigger language plpgsql as $$
begin
  new.a[1] := new.id; new.c.x := new.id * 2; new.d.n[2] := 3;
  return new;
end $$;
create trigger trg before insert or update on t for each row execute function trg();
insert into t values (5, '{1,2}', '(1,a)') returning *;
update t set id = 6 returning *;
