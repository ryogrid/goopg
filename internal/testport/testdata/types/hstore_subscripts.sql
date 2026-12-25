-- Subscripts of hstore, and arrays of it.
create extension hstore;
create type ch as (n int, h hstore);
create domain dh as hstore check (value ? 'a');
create table ts (id int, h hstore, c ch, d dh, a hstore[]);
insert into ts (id, h['x'], h['y'], c.h['q']) values (1, 'one', null, 'deep');
insert into ts (id, h, d) values (2, 'a=>1', 'a=>5');
select * from ts order by id;
update ts set h['new'] = id, h['x'] = upper(h['x']), c.h['z'] = 'zz' where id = 1;
update ts set d['a'] = 'six', d['b'] = 7::text where id = 2;
update ts set h[null] = 'a';
update ts set h['a']['b'] = 'a';
update ts set h['a':'b'] = 'a';
update ts set h['a'] = 5.5, h[1] = true where id = 2;
update ts set h['a'] = array[1];
update ts set h[array['a']] = 'x';
select * from ts order by id;
select h['a'], (h)['x'], h[1], h['a'::varchar], h[null], (c).h['q'], d['b'], ('k=>v'::hstore)['k'] from ts order by id;
select h['a'] || '!' as x, pg_typeof(h['a']) from ts where h['x'] is not null or h['a'] = '5.5' order by h['x'];
explain (costs off, verbose) select h['a'] from ts where h['a'] = '5.5';
create view vts as select id, h['a'] as v, h['x'] from ts;
select * from vts order by id;
select h['a'][1] from ts;
select h[2:3] from ts;
select h[:] from ts;
do $$ declare h hstore := 'a=>1'; k text := 'b'; n text; r ts; begin
  h['b'] := 'two'; h[k || 'c'] := null; n := h[k]; raise notice '% % %', h, n, h['a'];
  select * into r from ts where id = 1; r.h['x'] := 'plpgsql'; raise notice '%', r.h;
  if h['a'] = '1' then raise notice 'yes'; end if;
end $$;
do $$ declare h hstore; begin h['b'] := 1; raise notice '%', h; h[null] := 1; end $$;
create table th (h hstore, a hstore[]);
insert into th values ('b=>1,a=>2', '{b=b}');
insert into th values ('b=>1,a=>2', '{"b=>1,a=>2"}');
copy th from stdin;
a=>1	{b=b}
\.
copy th from stdin;
b=>1,a=>1	{"b=>1,a=>2",b=>c}
\.
select * from th;
select a[1] = 'a=>2,b=>1', a[1] -> 'b', a = array['a=>2,b=>1'::hstore] from th;
copy th to stdout;
