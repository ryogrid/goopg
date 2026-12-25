-- A subquery with computed outputs on the nullable side of an outer join is pulled up
-- and its table keeps the paths of its indexes, also without a NOT NULL column.
create table coa (i int, j int, t text);
create table cob (i int, j int, t text);
insert into coa select nullif(g % 50, 7), g, 'x' || g from generate_series(1, 60) g;
insert into cob select nullif(g, 9), nullif(g % 5, 2), 'x' || g from generate_series(1, 2000) g;
create index on cob (i);
create index on cob (t);
analyze coa, cob;
explain (costs off) select a.i, s.k from coa a left join (select coalesce(j, 1) as k, i from cob) s on s.i = a.i where a.j < 3;
explain (costs off) select a.i, s.* from (select coalesce(j, 1) as k, true as linked, i from cob) s right join coa a on s.i = a.i where a.j < 3;
explain (costs off) select a.i, s.linked from coa a left join (select true as linked, x.t from cob x join coa y on y.i = x.i) s on s.t = a.t where a.j < 3;
select a.i, a.j, s.k, s.i from coa a left join (select coalesce(j, 1) as k, i from cob) s on s.i = a.i where a.j < 12 order by 2;
select a.i, a.j, s.* from (select coalesce(j, 1) as k, true as linked, i from cob) s right join coa a on s.i = a.i and s.k > 1 where a.j < 12 order by 2;
select a.i, a.j, s.k from coa a left join (select coalesce(j, 1) as k, i from cob) s on s.i = a.i or s.i is null and a.i is null where a.j < 12 order by 2;
select count(*), count(s.k), count(s.l), count(s.i) from coa a full join (select 1 as k, coalesce(i, 0) as l, i from cob) s on s.i = a.i;
select count(*), count(s.k), count(s.l), count(b.k) from coa a left join (select 1 as k, coalesce(t, '') as l, i from cob) s on s.i = a.i
  left join (select 2 as k, i, j from cob) b on b.i = s.k + a.j and b.j < 4;
select count(*), count(s.k), count(s.m) from coa a left join (select x.k, coalesce(x.k, 5) as m, y.i from coa y left join (select 3 as k, t from cob where j > 1) x on x.t = y.t) s on s.i = a.i;
select count(*), count(s.k) from coa a left join (select 1 as k, i, j from cob) s on (s.i, s.j) = (a.i, a.j);
drop table coa, cob;
