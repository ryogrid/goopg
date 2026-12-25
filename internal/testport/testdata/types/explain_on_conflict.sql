create table t1(a int primary key, b int, c text); create unique index t1b on t1(b); create unique index t1c on t1 (lower(c)) where b > 0;
\pset format unaligned
explain (costs off) insert into t1 values (1,2,'z') on conflict (a) do update set b = 3 where t1.b = 1 and excluded.c = 'x';
explain (costs off,verbose) insert into t1 values (1,2,'z') on conflict (a) do update set b = 3 where t1.b = 1 and excluded.c = 'x';
explain (costs off) insert into t1 as q values (1,2,'z') on conflict (a) do update set b = 3 where q.b = 1 or excluded.c = 'x';
explain (costs off) insert into t1 values (1,2,'z') on conflict do nothing;
explain (costs off) insert into t1 values (1,2,'z') on conflict (lower(c)) where b > 0 do nothing;
explain (costs off) insert into t1 values (1,2,'z') on conflict on constraint t1_pkey do nothing;
explain (analyze, costs off, timing off, summary off, buffers off) insert into t1 values (1,2,'z') on conflict do nothing;
explain (analyze, costs off, timing off, summary off, buffers off) insert into t1 values (1,2,'z') on conflict do nothing;
explain (analyze, costs off, timing off, summary off, buffers off) insert into t1 values (1,2,'z') on conflict (a) do update set c = 'y' where t1.a = 2;
explain select 1; explain select 1, 'a'::text, 2::int8; explain select 'a';
drop table t1;

