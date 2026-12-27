-- ANALYZE leaves values of more than 1024 bytes out of the lists of pg_stats and counts them as distinct
create table tw(id int, w text, v text, x text, e text);
insert into tw select i, repeat('x', 1700), case when i % 3 = 0 then repeat(chr(65 + i % 26), 1500) else 'n' || i % 5 end, repeat(chr(65 + i % 20), 1019 + i % 3), case when i % 4 = 0 then repeat('y', 1021) end from generate_series(1, 2000) i;
analyze tw;
select attname, null_frac, n_distinct, most_common_vals is null as no_mcv, array_length(most_common_vals::text::text[], 1) as mcv, max(length(u.v)) as longest, histogram_bounds is null as no_hist, correlation from pg_stats left join lateral unnest(most_common_vals::text::text[]) u(v) on true where tablename = 'tw' group by 1, 2, 3, 4, 5, 7, 8 order by 1;
-- A list of a table that is only sampled. That of b has few values or none, as the sample falls.
create table ts(a int, b int); alter table ts alter a set statistics 10, alter b set statistics 10;
insert into ts select case when i % 10 < 6 then i % 7 else i end, i % 13 from generate_series(1, 30000) i;
analyze ts;
select attname, case when attname = 'a' then array_length(most_common_vals::text::text[], 1)::text else (coalesce(array_length(most_common_vals::text::text[], 1), 0) < 8)::text end as mcv from pg_stats where tablename = 'ts' order by attname;
explain (costs off) select t.id from tw t join tw u on t.w = u.w and t.id = u.id;
