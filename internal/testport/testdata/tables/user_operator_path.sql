-- IN, ANY and the like find a user's operator by search_path; OPERATOR(schema.op) means that one, also in pg_catalog.
create schema s1; create schema s2;
create type s1.e1 as enum ('a','b'); create type s1.e2 as enum ('b','a');
create function s1.f(s1.e1,s1.e2) returns bool language sql immutable as $$ select $1::text='a' and $2::text='b' $$;
create function s2.f(s1.e1,s1.e2) returns bool language sql immutable as $$ select $1::text='b' and $2::text='a' $$;
create operator s1.= (leftarg=s1.e1, rightarg=s1.e2, function=s1.f); create operator s2.= (leftarg=s1.e1, rightarg=s1.e2, function=s2.f);
create table s1.t (e s1.e1); insert into s1.t values ('a'),('b');
-- path s1
set search_path = s1; select e, e in ('b'::e2, 'b'::e2) i, e = any (array['b']::e2[]) a, e in (select 'b'::e2) s, case e when 'b'::e2 then 1 else 0 end c, nullif(e, 'b'::e2) n, e is distinct from 'b'::e2 d from t;
-- path s2
set search_path = s2; select e, e in ('b'::s1.e2, 'b'::s1.e2) i, e = any (array['b']::s1.e2[]) a, e in (select 'b'::s1.e2) s, case e when 'b'::s1.e2 then 1 else 0 end c, nullif(e, 'b'::s1.e2) n, e is distinct from 'b'::s1.e2 d from s1.t;
select e, e operator(s1.=) any (array['b']::s1.e2[]) a, e operator(s1.=) all (array['b']::s1.e2[]) b, e operator(s2.=) any (array['a']::s1.e2[]) c from s1.t;
-- path neither
set search_path = public; select e, e = 'b'::s1.e2 from s1.t; select e from s1.t where e in ('b'::s1.e2); select e from s1.t where e = any (array['b']::s1.e2[]); select e from s1.t where e in (select 'b'::s1.e2); select nullif(e, 'b'::s1.e2) from s1.t; select e is distinct from 'b'::s1.e2 from s1.t;
select e, e operator(s1.=) any (array['b']::s1.e2[]) a, e operator(s1.=) (select 'b'::s1.e2) b from s1.t;
-- both, order
set search_path = s2, s1; select e, e in ('b'::e2, 'b'::e2), e = any (array['a']::e2[]) from t; set search_path = s1, s2; select e, e in ('b'::e2, 'b'::e2), e = any (array['a']::e2[]) from t;
create schema s3; create operator s3.= (leftarg=int, rightarg=int, function=int4lt); set search_path = s3, pg_catalog; select 1 in (2,3), 1 = any(array[2,3]), 1 operator(pg_catalog.=) any (array[1]); set search_path = pg_catalog, s3; select 1 in (2,3), 1 = any(array[2,3]); set search_path = s3; select 1 in (2,3), 1 = any(array[2,3]), 1 in (select 2);
-- prepared over a changed path
set search_path = s1; prepare q as select e from s1.t where e in ('b'::s1.e2, 'b'::s1.e2); execute q; set search_path = s2; execute q;
-- a built-in one by its schema
create operator s3.- (rightarg=int, function=int4abs); set search_path = s3, pg_catalog; select 1 = 2, 1 operator(pg_catalog.=) 2, 1 operator(pg_catalog.=) any (array[2]), 1 operator(pg_catalog.=) all (array[2]), 1 operator(s3.=) 2, 1 operator(s3.=) any (array[2]);
