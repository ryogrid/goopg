-- The subtype of a range type: types of users, names of more than one word, and the
-- operators of such ranges.
create schema d;
create domain d.dom as int;
create type color as enum ('c', 'b', 'a');
create type comp as (x int);
create domain ts as timestamp;
create type r1 as range (subtype = d.dom);
create type r2 as range (subtype = color);
create type r3 as range (subtype = double precision);
create type r4 as range (subtype = timestamp with time zone);
create type r5 as range (subtype = timestamp(3) with time zone);
create type r6 as range (subtype = d.nosuch);
create type r7 as range (subtype = character varying);
create type r9 as range (subtype = comp);
create type r10 as range (subtype = int4[]);
create type r11 as range (subtype = _int4);
create type r12 as range (subtype = box);
create type r13 as range (subtype = r1);
create type r14 as range (subtype = ts);
create type r15 as range (subtype = national character varying, collation = "C");
create type r16 as range (subtype = int, subtype_opclass = int4_ops);
create type r17 as range (subtype = d.dom, multirange_type_name = r17m);
create type r18 as range (subtype = dec(3,1));
create type r19 as range (subtype = int, collation = "C");
create type r20 as range (subtype = int, subtype_opclass = text_ops);
select rngtypid::regtype, rngsubtype::regtype, rngmultitypid::regtype, rngcollation::regcollation,
  (select opcname from pg_opclass where oid = rngsubopc), typalign
  from pg_range join pg_type t on t.oid = rngtypid where rngtypid >= 16384 order by rngtypid;
select '[1,3)'::r1, '[c,a]'::r2, pg_typeof(lower('[1,3)'::r1)), pg_typeof(upper('[c,b]'::r2)), '[1.5,2.5]'::r3;
select '[a,b]'::r2;
select '[a,x]'::r2;
select '[1,x]'::r1;
create table t (r r2, i int, k int4range, e r1);
insert into t values ('[c,b]', 1, '[1,4]', '[1,3)'), ('[b,a]', 2), ('[c,a]', 3), ('(,b)', 4), ('[b,b)', 5), ('[a,]', 6), ('[b,b]', 7);
\d t
select i, r, lower(r), upper(r) from t order by r, i;
select i from t where r @> 'b'::color order by i;
select i from t where r && '[a,a]' order by i;
select i from t where 'b'::color <@ r order by i;
select i, r * '[b,)', r - '[b,)' from t where i <> 6 order by i;
select i from t where r = '[c,a]' or r > '[b,b]' order by i;
select r, count(*) from t group by r order by r;
select k * '[2,3]', k + '[5,6]', '[0,9]' * k, e + '[3,4)', lower(e) + 1 from t where i = 1;
select k + r from t;
select k + 1 from t;
select pg_typeof(1::d.dom), pg_typeof(array[1::d.dom]);
