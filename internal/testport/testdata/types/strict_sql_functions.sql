-- A strict SQL function that is not inlined gives NULL for a NULL argument that only comes at run time.
create type mood as enum ('low', 'high');
create type ver as (a int, b int);
create table t(k int, m mood, w ver);
insert into t values (null, null, null), (1, 'low', '(1,2)'), (2, 'high', '(,)');
create function f1(int) returns int language sql immutable strict as $$select case $1 when 1 then 1 else 3 end$$;
create function f2(int) returns int language sql stable strict as $$select coalesce($1, 3)$$;
create function f3(int) returns bool language sql immutable strict as $$select $1 is null$$;
create function f4(int) returns bool language sql immutable strict as $$select $1 in (1, 2) or true$$;
create function f5(int) returns int[] language sql immutable strict as $$select array[$1]$$;
create function f6(int) returns text language sql immutable strict as $$select concat($1, 'x')$$;
create function f7(int) returns bool language sql immutable strict as $$select $1 is distinct from 1$$;
create function f8(int) returns ver language sql immutable strict as $$select row($1, 2)::ver$$;
create function f9(int, int) returns int language sql immutable strict as $$select $1$$;
create function f10(int) returns bigint language sql strict as $$select count(*) from t where k is distinct from $1$$;
create function f11(int, variadic int[]) returns int language sql immutable strict as $$select coalesce($1, 0) + cardinality($2)$$;
select k, f1(k), f2(k), f3(k), f4(k), f5(k), f6(k), f7(k), f8(k), f9(7, k), f10(k), f11(k, 1, 2), f11(1, k), f11(1, variadic null::int[]) from t order by k;
select sum(f2(k)), count(f4(k)) from t;
select k from t where f3(k) or f4(k) order by k;
select x.k, f2(t.k) from (values (1), (5)) x(k) left join t on t.k = x.k order by 1;
-- without a result, but with an effect
create table log(k int);
create function note(int) returns void language sql strict as $$insert into log values ($1)$$;
select note(k) from t order by k;
select * from log order by k;
-- as the function of a cast and of an operator
create function mood_int(mood) returns int language sql immutable strict as $$select case $1 when 'low' then 1 else 2 end$$;
create cast (mood as int) with function mood_int(mood) as assignment;
select m, m::int from t order by m;
create table n(i int); insert into n select m from t returning i;
create function same(mood, int) returns bool language sql immutable strict as $$select coalesce($1::int, 0) = coalesce($2, 0)$$;
create operator == (leftarg = mood, rightarg = int, function = same);
select m, k, m == k from t order by k;
-- in PL/pgSQL, in a default and in an index
do $$ declare i int; begin raise notice '% %', f2(i), f3(i); i := f1(i); raise notice '%', i; end $$;
create index on t (f1(k));
insert into t values (null, null, null);
select count(*) from t where f1(k) is null;
create aggregate s(int) (sfunc = f9, stype = int);
select s(k order by k desc) from t;
