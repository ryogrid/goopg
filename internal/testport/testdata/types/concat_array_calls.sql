-- P18-146: || takes the type of an array function or of ARRAY(SELECT ...), also of a folded one
create type mood as enum ('zz', 'mm');
create table b(id int, s text, ss text[], m mood, ms mood[], n int, ns int[]); insert into b values (1, null, '{q}', 'mm', '{zz}', null, '{1}'), (2, 'y', null, null, null, 2, null), (3, 'a', '{}', 'zz', '{}', 3, '{3,4}');
select id, array_remove('{a,b}'::text[], s) || s from b order by 1;
select id, array_remove(ss, s) || s, s || array_remove(ss, 'q'), array_append(ss, s) || s, array_cat(ss, ss) || s, array_replace(ss, 'q', 'z') || s, trim_array(ss, 0) || s, (ss || ss) || s, string_to_array('a,b', ',') || s, regexp_split_to_array('a b', ' ') || s from b order by 1;
select id, array_prepend(s, ss) || s, array_prepend(m, ms) || m, m || array_append(ms, m), array_remove(ms, m) || m, array_fill(m, array[2]) || m, array_fill(7, array[2]) || n, array_positions(ns, 3) || n, regexp_match('ab', 'a') || s, parse_ident('a.b') || s, array_reverse(ns) || n, array_sort(ns) || n from b order by 1;
select id, coalesce(ss, '{}'::text[]) || s, case when id > 0 then ss end || s, (select array_agg(x) from unnest(ss) x) || s, array(select s) || s, nullif(ss, '{zz}') || s, greatest(ss, '{}'::text[]) || s, ss[1:1] || s, array(select n) || n, n || array(select n) from b order by 1;
select array_agg(s) || null::text, null::text || array_agg(s), array_agg(n) || null::int, array_agg(m) || null::mood from b;
select id, array_remove('{1,2}'::int[], id) || null::int, null::int || array_remove('{1,2}'::int[], id), array_append(ns, 1) || 2.5, array_cat(ns, ns) || 2.5 from b order by 1;
select null::int[] || array(select 1), array(select 1) || null::int[], array(select 1) || 2, array(select 1) || null, array(select 1) || null::int, null::text[] || array(select 'x'::text), array(select 1 where false) || null::int, array(select 'zz'::mood) || null::mood;
select id, string_to_array('a,b', ',') = array['a', 'b'], string_to_array('a,b', ',') || array['c'], 'x'::text || string_to_array('a,b', ','), string_to_array(s, ',') || 'x'::text, string_to_array(s, ',') || ss, array_to_string(string_to_array('a,b', ',') || s, '-', '*') from b order by 1;
select id from b where (array_remove(ss, 'q') || s) is null order by 1;
select id from b where array_length(string_to_array('a,b', ',') || s, 1) = 3 order by 1;
select current_schemas(false) || 'x'::name, array_to_json(ss || s), to_jsonb(array_remove(ss, 'z') || s) from b order by id;
explain (verbose, costs off) select string_to_array('a,b', ',') || s, string_to_array('a,b', ',') from b;
