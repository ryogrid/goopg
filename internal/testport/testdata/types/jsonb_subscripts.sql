create table t(id int, j jsonb, k text, i int, s int2); insert into t values (1, '{"x": {"y": [1,2]}, "a": [5,6]}', 'x', 1, 0), (2, '[7,8]', '1', 1, 1);
create index on t((j['x']));
explain (costs off, verbose) select j['x'], j['x']['y'][1], j[k], j[i], j[s], j[k||'x'], (j->'x')['y'], j[i+1], j['a'::varchar], j[null], j['1'], (j['x']) ->> 'y' from t where j['x'] is not null and j[k]['y'] = '3' order by j['a'];
select j['x'], j['x']['y'][1], j[k], j[i], j[s], j[k||'x'], (j->'x')['y'], j[i+1], j['a'::varchar], j[null], j['1'], (j['x']) ->> 'y' from t order by id;
explain (costs off, verbose) select j['x'], count(*), max(j['a']::text) from t group by j['x'];
explain (costs off, verbose) select (select j from t limit 1)['a'];
create view v as select j['x'], j['x']['y'] as b, j[i], jsonb_extract_path(j, 'x') from t;
\d+ v
\d t
prepare p(text, int) as select j[$1], j[$2] from t order by id; explain (verbose, costs off) execute p('x', 1); execute p('x', 1);
set plan_cache_mode = force_generic_plan; explain (verbose, costs off) execute p('x', 1); execute p('x', 1);
select j[1.5] from t; select j[true] from t; select j[1:2] from t; select j['a':'b'] from t;
do $$ declare j jsonb := '{"a": [1,2], "b": {"c": 3}}'; begin raise notice '% % %', j['a'][1], j['b']['c'], j['a'][-1]; j['b']['d'] := '4'; raise notice '%', j; end $$;
update t set j['new'] = '1' where id = 1 returning j['new'];
explain (verbose, costs off) update t set j['x'][k] = j['a'][i];
create index on t(id) where j[1] = '4';
alter table t add constraint c check (j['x'] is not null or j[0] is not null or (j->'a')[k] is null), add column g jsonb generated always as (j['x']) stored;
\d t
select pg_get_indexdef('t_j_idx'::regclass);
explain (costs off, verbose) update t set k = 'z' returning j['x'], j['x']['y'];
