-- The elements of ARRAY(SELECT char(n)) compare as char(n), and string_agg takes a char(n) as text.
create table t (c char(6), v varchar(5), i int, d char(3)[]);
insert into t values ('a', 'a', 1, '{a,b}'), ('b', 'b', 2, '{c}'), (null, null, 3, null);
select i from t where c = any (array(select c from t where i < 3)) order by 1;
select i from t where v = any (array(select c from t where i < 3)) order by 1;
select i from t where 'a' = any (array(select c from t where i < 3)) order by 1;
select i from t where 'a  '::text = any (array(select c from t where i < 3)) order by 1;
select i from t where c = any (array(select c::text from t where i < 3)) order by 1;
select i from t where c <> all (array(select c from t where i = 1)) order by 1;
select i from t where c = any (array_append(d, c)) order by 1;
select i from t where c = any (d || d) order by 1;
select string_agg(c, ',' order by i) || '|', string_agg(v, c order by i) || '|' from t;
select string_agg(distinct c, ',' order by c) from t;
select string_agg(coalesce(c, 'z'), '-' order by c desc) from t;
select i, string_agg(c, ',') over (order by i) || '|' from t order by i;
-- A number compares with the elements of a numeric array by value.
create table u (i int, b bigint, s smallint, n numeric, na numeric[]);
insert into u values (1, 1000000000000000, 1, 1.0, '{1.00,2.0}'), (2, 2, 2, 2.00, '{1.0,3.0}'), (3, 3, 3, null, '{null}');
create domain amount as numeric;
select i from u where i = any (array(select n from u)) order by 1;
select i from u where s = any (na) order by 1;
select i from u where i = any (na || 7) order by 1;
select i from u where i <> all (na) order by 1;
select i from u where i = any ('{1.0,3.00}'::numeric[]) order by 1;
select i from u where b = any ('{1e15,3.0}'::float8[]) order by 1;
select i from u where i <> all (array(select n from u where i = 1)) order by 1;
select 1 = any ('{1.0}'::amount[]), 9007199254740993 = any ('{9007199254740992.0}'::numeric[]);
prepare p(numeric[]) as select i from u where i = any ($1) order by 1;
execute p('{1.0,2.00}');
