-- A user's operator = or <> decides IN, ANY, ALL, CASE x WHEN, NULLIF and IS DISTINCT FROM too, also over a subquery.
create type e1 as enum ('a','b','c'); create type e2 as enum ('c','b','a'); create type c1 as (x int, y text); create type c2 as (x int, y text);
create function eq12(e1,e2) returns bool language sql immutable as $$ select $1::text = 'a' and $2::text = 'b' $$;
create function ne12(e1,e2) returns bool language sql immutable as $$ select not ($1::text = 'a' and $2::text = 'b') $$;
create operator = (leftarg=e1, rightarg=e2, function=eq12); create operator <> (leftarg=e1, rightarg=e2, function=ne12);
create function eqet(e1,text) returns bool language sql immutable as $$ select $1::text || 'x' = $2 $$;
create operator = (leftarg=e1, rightarg=text, function=eqet);
create function eqcc(c1,c2) returns bool language sql immutable as $$ select ($1).x = ($2).x + 1 $$;
create operator = (leftarg=c1, rightarg=c2, function=eqcc);
create function ltit(int,text) returns bool language plpgsql immutable as $$ begin return $1 < coalesce(length($2), 100); end $$;
create operator < (leftarg=int, rightarg=text, function=ltit);
create table t (id int, e e1, c c1, f e2, s text); insert into t select i, case when i%7>0 then (array['a','b','c']::e1[])[1+i%3] end, row(i,'k')::c1, (array['a','b','c']::e2[])[1+i%2], 'ax' from generate_series(1,60) i;
-- lists
select count(*) from t where e = any(array['b','c']::e2[]); select id from t where c = any(array[row(7,'k')]::c2[]);
select count(*) from t where e in ('b'::e2, 'a'::e2); select count(*) from t where e in ('b'::e2, 'a'::e2, null); select count(*) from t where e not in ('b'::e2, 'a'::e2); select count(*) from t where e not in ('b'::e2); select count(*) from t where e in ('b'::e2);
select count(*) from t where e in ('b'::e2, f); select count(*) from t where e in ('b'::e2, 'c'::e2, f); select count(*) from t where e not in ('b'::e2, 'c'::e2, f); select count(*) from t where e in (s, 'bx'::text); select count(*) from t where e in ('ax'::text, 'bx'::text); select count(*) from t where e in ('a','b');
select count(*) from t where e in ('a'::e1, 'b'::e2); select count(*) from t where e in ('b', 'b'::e2); select count(*) from t where e in ('c', 'b'::e1, f);
select count(*) from t where e = any(array['ax']::text[]); select count(*) from t where e = any('{b,a}'); select count(*) from t where e = any(array['ax','bx']); select count(*) from t where e <> all(array['b','c']::e2[]); select count(*) from t where e <> any(array['b','c']::e2[]); select count(*) from t where e = all(array['b']::e2[]); select count(*) from t where not e = any(array['b','c']::e2[]); select count(*) from t where e = any(null::e2[]); select count(*) from t where e = any('{}'::e2[]); select count(*) from t where e <> all(array['ax']::text[]);
select id from t where id < any(array['abc','ab']) order by 1; select id from t where id < all(array['abc','ab',null]) order by 1; select id from t where id < all(array['abc','abcd']::text[]) order by 1; select count(*) from t where id < any(array[3,4]);
-- subqueries
select count(*) from t where e in (select 'b'::e2); select count(*) from t where e = any(select 'b'::e2 union all select 'c'); select count(*) from t where e not in (select 'b'::e2); select count(*) from t where e not in (select f from t where f <> 'b'); select count(*) from t where e <> all (select 'b'::e2); select count(*) from t where e <> any (select f from t);
select count(*) from t where e in (select f from t u where u.id = t.id); select count(*) from t where e in (select f from t u where u.id = t.id + 1); select count(*) from t where e not in (select f from t u where u.id = t.id + 1); select count(*) from t where e in (select f from t where false); select count(*) from t where e not in (select f from t where false);
select id from t where c in (select row(i,'z')::c2 from generate_series(3,5) i) order by 1; select count(*) from t where e in (select 'b'); select id from t where id < any (select 'abc') order by 1; select id from t where id < all (select s from t) order by 1; select id, e in (select 'b'::e2) from t where id < 9 order by 1;
select count(*) from t left join t u on t.id = u.id and u.e in (select 'b'::e2); select count(*) from t where e in (select e from t); select count(*) from t where e in (values ('b'::e2), ('a')); select count(*) from t where e in (select f from t order by id limit 1);
-- grouping and windows
select e, e in ('b'::e2,'a'::e2) i, e = any(array['b']::e2[]) a, e in (select 'b'::e2) s, max(e) in ('b'::e2, 'c'::e2) m, min(f) = 'b' from t group by e order by e;
select e from t group by e having e in ('b'::e2,'a'::e2); select e from t group by e having max(e) in (select 'b'::e2); select e from t group by e in ('b'::e2,'a'::e2), e order by e;
select id, max(e) over (partition by e) in ('b'::e2,'c'::e2) w, first_value(e) over (order by id) = any (array['b']::e2[]) x from t where id < 6 order by 1;
-- other places
select id, case e when 'b'::e2 then 1 when 'a'::e1 then 2 else 3 end, nullif(e, 'b'::e2), e is distinct from 'b'::e2, e is not distinct from 'b'::e2 from t where id < 9 order by 1;
select count(*) from t a join t b using (id) where a.e = b.f; create table w1 (k e1); create table w2 (k e2); insert into w1 values ('a'),('b'); insert into w2 values ('a'),('b'); select * from w1 where k = (select k from w2 where k='b');
create table ch (e e1 check (e in ('b'::e2, 'c'::e2))); insert into ch values ('a'); insert into ch values ('b');
create index on t (id) where e in ('b'::e2,'c'::e2); create index ei on t ((e in ('b'::e2,'c'::e2)));
create view v as select id, e in ('b'::e2,'a'::e2) i, e = any (array['b']::e2[]) a, e in (select 'b'::e2) s, e not in ('b'::e2) n from t; select * from v where id < 5 order by 1;
create function p() returns text language plpgsql as $$ declare a e1 := 'a'; b e2 := 'b'; r text := ''; begin if a in ('b'::e2, 'c'::e2) then r := r || '1'; end if; if a = any (array[b]) then r := r || '2'; end if; if a in (b) then r := r || '3'; end if; if a in (b, b) then r := r || '4'; end if; if a not in (b, b) then r := r || '5'; end if; if a in (select 'b'::e2) then r := r || '6'; end if; r := r || (case a when b then '7' else '-' end); return r; end $$; select p();
prepare q(e2, e2[]) as select count(*) from t where e in ($1, $1) and e = any ($2); execute q('b', '{b}'); 
update t set s = 'u' where e in ('b'::e2,'c'::e2) and id < 10 returning id; delete from t where e in (select 'b'::e2) and id < 10 returning id;
