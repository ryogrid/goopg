-- an EXISTS beside a join is checked at the scan that it reads, by a hash table only if that is cheaper and allowed
create table a(id int, k int, s text); insert into a select i, nullif(i % 5, 3), chr(97 + i % 4) from generate_series(1, 12) i;
create table b(id int, k int, s text); insert into b select i % 7, i % 4, chr(97 + i % 3) from generate_series(1, 14) i;
create table o(k int, tag text); insert into o select i, 't' || i from generate_series(1, 2000) i;
create table i1(j int, v int); insert into i1 select i % 500, i % 50 from generate_series(1, 3000) i;
create table i2(j int, w int); insert into i2 select i % 400, i % 60 from generate_series(1, 2500) i;
analyze a; analyze b; analyze o; analyze i1; analyze i2;
explain (costs off) select 1 from b o, a t where exists (select 1 from b x where x.id = t.id and x.s = t.s offset 0);
explain (costs off) select 1 from b o, a t where exists (select 1 from b x where x.id = t.id and x.s = t.s and x.k > random());
explain (costs off) select 1 from b o join a t on o.k = t.k where not exists (select 1 from b x where x.id = t.id and x.s = t.s limit 1 offset 1);
explain (costs off) select 1 from b o left join a t on o.id = t.k and exists (select 1 from b x where x.id = t.id and x.s = t.s offset 0);
explain (costs off) select 1 from b o cross join a t where t.k = (select count(*) from b x where x.id = t.id);
explain (costs off) select tag from o where exists (select 1 from i1 a where a.j = k and exists (select 1 from i2 b where b.j = k and b.w = a.v));
explain (costs off) select tag from o where exists (select 1 from i1 a where a.j = k and not exists (select 1 from i2 b where b.j = k and b.w = a.v offset 0));
select count(*), sum(k) from o where exists (select 1 from i1 a where a.j = k and exists (select 1 from i2 b where b.j = k and b.w = a.v));
select count(*), sum(k) from o where exists (select 1 from i1 a where a.j = k and not exists (select 1 from i2 b where b.j = k and b.w = a.v offset 0));
select o.id, o.s, t.id, t.k from b o, a t where exists (select 1 from b x where x.id = t.id and x.s = t.s offset 0) and o.id = 3 order by 1, 2, 3, 4;
select o.id, o.s, t.id, t.k from b o left join a t on o.id = t.k and exists (select 1 from b x where x.id = t.id and x.s = t.s offset 0) order by 1, 2, 3, 4;
