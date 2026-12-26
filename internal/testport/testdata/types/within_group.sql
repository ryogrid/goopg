-- Ranks of a hypothetical row (descending, NULLs, several columns), checked fractions,
-- and direct arguments with grouping sets.
create table a (id int, s text, n numeric); insert into a select i, nullif(substr('abcd', 1+i%4, 1), 'c'), nullif(i%5,3)/2.0 from generate_series(1,12) i;
select rank(null::text) within group (order by s), rank(null::text) within group (order by s nulls first), rank('b') within group (order by s nulls first), rank('b') within group (order by s desc), dense_rank('b') within group (order by s desc), percent_rank('b') within group (order by s desc), cume_dist('b') within group (order by s desc), cume_dist('b') within group (order by s), cume_dist(null::text) within group (order by s) from a;
select rank('b', 1) within group (order by s, n desc), dense_rank('b', 1) within group (order by s, n desc), percent_rank('b', 1) within group (order by s, n desc), cume_dist('b', 1) within group (order by s, n desc) from a;
select dense_rank(null::text, 1) within group (order by s, n desc), dense_rank('z', null) within group (order by s, n desc), percent_rank(null::text, null) within group (order by s nulls first, n desc), cume_dist(null::text, 0.5) within group (order by s desc, n desc) from a;
select rank(1) within group (order by id), percent_rank(1) within group (order by id), cume_dist(1) within group (order by id), dense_rank(1) within group (order by id) from a where false;
select rank(1) within group (order by id) filter (where false) from a;
select percentile_disc(1.5) within group (order by id) from a;
select percentile_cont(-0.1) within group (order by id) from a;
select percentile_cont(array[0.5, 1.5]) within group (order by id) from a;
select percentile_disc(array[0.5, 2]) within group (order by id) from a;
select percentile_disc('nan'::float8) within group (order by id) from a;
select percentile_disc(null::float8) within group (order by id), percentile_disc(array[null, 0.5]) within group (order by id) from a;
select percentile_disc(1.5) within group (order by id) from a where false;
select s, rank(s) within group (order by s), dense_rank(s) within group (order by s desc) from a group by s order by s;
select cume_dist(1) within group (order by id desc), percentile_disc(0.5) within group (order by s), percentile_disc(0.5) within group (order by s desc), mode() within group (order by s desc), mode() within group (order by s) from a;
select s, rank(s) within group (order by s) from a group by rollup (s) order by s;
select s, rank('b') within group (order by s) filter (where id < 0), rank(s) within group (order by s) filter (where id > 11) from a group by s order by s;
select percentile_disc('{}'::float8[]) within group (order by id), percentile_cont('{{0,0.5},{null,1}}'::float8[]) within group (order by id), percentile_disc('{{0,0.5},{null,1}}'::float8[]) within group (order by s) from a;
select percentile_cont('{0.5,null}'::float8[]) within group (order by id*interval '1 day') from a;
select (select rank(x.id) within group (order by a.id) from a) from a x where id < 3;
select (select rank(x.id) within group (order by a.id desc) from a where false) from a x where id < 3;
select s, id%2, rank(s||'a') within group (order by s), rank(id%2) within group (order by id), dense_rank(coalesce(s,'c'), id%2+1) within group (order by s, id) from a group by cube (s, id%2) order by 1,2;
select s, dense_rank(2) within group (order by id desc), rank(7) within group (order by id desc), rank(7) within group (order by id), percent_rank(7) within group (order by id desc), cume_dist(7) within group (order by id desc) from a group by s order by s;
select dense_rank(2) within group (order by id desc), rank(2) within group (order by id desc nulls last), dense_rank(7) within group (order by id) from a;
select dense_rank(null) within group (order by id desc), rank(null) within group (order by id desc nulls last), rank(null) within group (order by id) from a;
select rank('b') within group (order by s desc), rank('b',5) within group (order by s desc, id), dense_rank('b',5) within group (order by s , id desc) from a;
