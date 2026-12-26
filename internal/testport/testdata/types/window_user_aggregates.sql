-- An aggregate that a user created can be used as a window function.
create aggregate mysum(int4) (sfunc = int4pl, stype = int4);
create aggregate mycount(*) (sfunc = int8inc, stype = int8, initcond = '0');
create aggregate sum2(int8, int8) (sfunc = int8_sum2, stype = int8);
create function int8_sum2(int8, int8, int8) returns int8 language sql as 'select coalesce($1, 0) + $2 * $3';
create aggregate sum2(int8, int8) (sfunc = int8_sum2, stype = int8);
create aggregate last_of(anyelement) (sfunc = keep_last, stype = anyelement);
create function keep_last(anyelement, anyelement) returns anyelement language sql as 'select $2';
create aggregate last_of(anyelement) (sfunc = keep_last, stype = anyelement);
create function join_all(text, variadic text[]) returns text language sql as $$select coalesce($1, '') || array_to_string($2, '+') || ';'$$;
create aggregate joined(variadic text[]) (sfunc = join_all, stype = text);
create table w (g int, x int);
insert into w select i % 3, nullif(i, 5) from generate_series(1, 9) i;

select g, x, mysum(x) over (partition by g order by x), mycount(*) over (order by g, x rows 2 preceding),
  sum2(x, g) over (order by g, x), last_of(x) over (order by g, x rows between current row and 1 following),
  joined(x::text, g::text) over (order by g, x rows 1 preceding) from w order by g, x;
select x, mysum(x) filter (where x > 2) over (order by x) + 1 as s from w order by x desc limit 3;
select last_of('a'::text) over () from w limit 1;
select g, mysum(sum(x)::int) over (order by g) from w group by g order by g;
create view wv as select g, mysum(x) over (partition by g) from w;
select * from wv order by 1, 2 limit 2;
drop aggregate mysum(int4);
explain (verbose, costs off) select mysum(x) over (order by x) from w;

-- One with the name of a built-in function.
create schema s;
create aggregate s.count(int4) (sfunc = int4pl, stype = int4);
select x, s.count(x) over (order by x), count(x) over (order by x) from w order by x;

select mysum(distinct x) over () from w;
select mysum(x order by x) over () from w;
select mycount() over () from w;
select mysum(*) over () from w;
select mysum('a'::text) over () from w;
select mysum(mysum(x) over ()) over () from w;
create aggregate my_rank(variadic "any" order by variadic "any") (stype = internal, sfunc = ordered_set_transition_multi, finalfunc = rank_final, finalfunc_extra, hypothetical);
select my_rank(3) within group (order by x) over () from w;
select my_rank(3) over () from w;
