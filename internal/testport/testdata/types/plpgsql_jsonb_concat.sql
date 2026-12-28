-- || of jsonb and of what a function returns, in the expressions of PL/pgSQL. It was the
-- concatenation of the texts.
\set VERBOSITY terse
create table seen (n int, t text, b jsonb, j json);
create function arg_t(text) returns text language sql as 'select ''t:'' || $1';
create function arg_b(jsonb) returns text language sql as 'select ''b:'' || jsonb_typeof($1) || jsonb_array_length($1)';
create function own(jsonb) returns jsonb language plpgsql as 'begin return jsonb_build_array($1); end';
do $$
declare j jsonb := '[7]'; js json := '[8]'; e jsonb := '[]'; o jsonb := '{"k": 1}'; t text; b jsonb; x json; v varchar; i int := 5; r record;
begin
  -- targets
  t := '[]'::jsonb || jsonb_build_array(1, j); b := '[]'::jsonb || jsonb_build_array(1, j); x := '[]'::jsonb || jsonb_build_array(1, j); v := '[]'::jsonb || jsonb_build_array(1, j);
  raise notice '1 % % % %', t, b, x, v;
  t := '[]'::jsonb || jsonb_build_object('a', j); b := '[]'::jsonb || jsonb_build_object('a', j); x := '[]'::jsonb || jsonb_build_object('a', j);
  raise notice '2 % % %', t, b, x;
  t := o || jsonb_build_object('a', j, 'k', 2); b := o || jsonb_build_object('a', j, 'k', 2); x := o || jsonb_build_object('a', j, 'k', 2);
  raise notice '3 % % %', t, b, x;
  t := e || to_jsonb(j); b := e || to_jsonb(i); x := e || to_jsonb(js);
  raise notice '4 % % %', t, b, x;
  t := e || own(j); b := own(j) || own(j); x := own(j) || e;
  raise notice '5 % % %', t, b, x;
  t := '[]'::jsonb || jsonb_build_array(1, 2); b := jsonb_build_array() || jsonb_build_array(1) || jsonb_build_object('b', j); x := jsonb_agg(z) || j from generate_series(1, 2) z;
  raise notice '6 % % %', t, b, x;
  t := e || jsonb_set(o, '{k}', j); b := e || jsonb_strip_nulls('{"a": null}') || jsonb_extract_path(o, 'k'); x := e || coalesce(j, e) || greatest(j, e);
  raise notice '7 % % %', t, b, x;
  t := e || case when i > 3 then jsonb_build_array(i) else j end; b := e || (o -> 'k') || (j -> 0); x := '[1]' || jsonb_build_array(2) || '[3]';
  raise notice '8 % % %', t, b, x;
  -- other types keep their operator
  t := 'x' || jsonb_build_array(i)::text; v := i || 'x' || j::text; t := t || json_build_array(i);
  raise notice '9 % %', t, v;
  t := array[1] || array_append(array[2], i); v := '{1}'::int[] || i;
  raise notice '10 % %', t, v;
  -- conditions
  if e || jsonb_build_array(1) = '[1]' then raise notice '11 if'; else raise notice '11 else'; end if;
  if jsonb_array_length(e || own(j)) = 1 and (e || own(j)) @> '[[7]]' then raise notice '12 if'; else raise notice '12 else'; end if;
  case e || jsonb_build_array(i) when '[4]' then raise notice '13 four'; when '[5]' then raise notice '13 five'; else raise notice '13 else'; end case;
  while jsonb_array_length(e) < 3 loop e := e || jsonb_build_array(jsonb_array_length(e)); end loop;
  raise notice '14 %', e;
  for r in select * from jsonb_array_elements(e || to_jsonb(j)) loop raise notice '15 %', r; end loop;
  -- arguments
  raise notice '16 % % %', arg_t((j || jsonb_build_array(1))::text), arg_b(j || jsonb_build_array(1, j)), pg_typeof(j || own(j));
  raise notice '17 %', j || jsonb_build_object('n', null);
  raise notice '18 %', format('%s', j || jsonb_build_array(null));
  insert into seen values (1, j || jsonb_build_array(1), j || jsonb_build_array(1), (j || jsonb_build_array(1))::json);
  execute 'insert into seen values (2, $1, $2)' using j || jsonb_build_array(2), j || jsonb_build_array(2);
end $$;
select * from seen order by n;
create function ret_t(j jsonb) returns text language plpgsql as $$ begin return '[]'::jsonb || jsonb_build_array(j) || jsonb_build_object('b', j); end $$;
create function ret_b(j jsonb) returns jsonb language plpgsql as $$ begin return '[]'::jsonb || jsonb_build_array(j) || jsonb_build_object('b', j); end $$;
create function ret_j(j jsonb) returns json language plpgsql as $$ begin return '[]'::jsonb || jsonb_build_array(j) || jsonb_build_object('b', j); end $$;
create function ret_out(j jsonb, out t text, out b jsonb) language plpgsql as $$ begin t := j || jsonb_build_array(j); b := j || jsonb_build_array(j); end $$;
create function ret_set(j jsonb) returns setof text language plpgsql as $$ begin return next j || jsonb_build_array(1); return query select (j || jsonb_build_array(2))::text; end $$;
select ret_t('[7]'), ret_b('[7]'), ret_j('[7]'), ret_out('[7]'), ret_set('[7]');
-- in a loop, with a kept plan
do $$ declare j jsonb := '[]'; begin for i in 1..8 loop j := '[]'::jsonb || jsonb_build_array(i, j); end loop; raise notice '%', j; end $$;
create function trg() returns trigger language plpgsql as $$ begin new.b := new.b || jsonb_build_array(new.n); new.t := new.b || jsonb_build_array(new.n); return new; end $$;
create trigger t before insert on seen for each row execute function trg();
insert into seen (n, b) values (3, '[0]'), (4, '{"a": 1}') returning n, t, b;
drop table seen;
drop function trg, ret_t, ret_b, ret_j, ret_out, ret_set, own, arg_t, arg_b;
