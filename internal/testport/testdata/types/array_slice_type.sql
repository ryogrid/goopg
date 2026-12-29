-- P18-119: a slice has the type of its array, also below ANY and ALL
create type mood as enum ('zz', 'mm', 'aa');
create domain ints as int[];
create table a (id int, m mood, a int[], ms mood[], v ints, n varchar(3)[], ch char(2)[]);
insert into a values (1, 'zz', '{1,2,3}', '{aa,zz}', '{1,2}', '{abc,1}', '{a,bb}'), (2, 'mm', '{5}', '{mm}', '{}', '{}', '{}'), (3, 'aa', null, null, null, null, null);
select id from a where id = any ((a)[1:2]) order by id;
select id, id = any (a[1:2]) as x, m = any (ms[1:1]) as y, id <> all (a[2:]) as z, m < all ((ms)[1:2]) as w from a order by id;
select pg_typeof(a[1:1]), pg_typeof(ms[:1]), pg_typeof(v[1:1]), pg_typeof(n[1:1]), pg_typeof(ch[1:1]) from a limit 1;
select id, v[1:1] || 5 as v, n[1:2] || 'x'::text as n, id = any (v[1:1]) as e, 'a' = any (ch[1:1]) as c from a order by id;
select 3 <> all (('{1,2,3}'::int[])[1:2]), 3 = any (('{1,2,3}'::int[])[2:3]), 'mm' = any ((array['mm', 'aa']::mood[])[2:2]);
select id, array_length(v[1:1], 1), cardinality(n[2:]), array(select unnest(a[2:3])) as u from a order by id;
select x.id from a x join a y on x.id = any (y.a[1:2]) order by 1;
explain (costs off) select id = any (a[1:2]) from a where m = any ((ms)[1:2]);
select id from a where id = any (id[1:2]);
select id from a where id = any (a[1]);
create domain ints2 as ints; create table b (v ints2); insert into b values ('{1,2,3}');
select pg_typeof(v[1:2]), pg_typeof(v[1]), (select pg_typeof(indkey[0:0]) from pg_index limit 1), (select pg_typeof(proargtypes[0:1]) from pg_proc limit 1), v[2:3] from b;
select x, pg_typeof(x) from (select v[1:2] as x from b) s; select max(v[1:2]), pg_typeof(max(v[1:2])) from b;
