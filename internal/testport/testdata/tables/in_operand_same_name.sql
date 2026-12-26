-- The operand of IN (SELECT …) in the condition of a join is the column of its table,
-- also when a subquery on the other side has a column of that name.
create table so (a int, b int);
insert into so select g % 4, g from generate_series(1, 12) g;
analyze so;
select count(*) from (select a as c from so group by 1) x
  left join (select b as c from so union all select b from so) y on x.c in (select 2);
select count(*) from (select a as c from so limit 5) x
  left join (select b as c from so union all select b from so) y on x.c not in (select 2);
select x.c, count(y.c) from (select a as c from so group by 1) x
  left join (select b as c, a from so union all select b, a from so) y on x.c in (select 2) and y.c in (select a from so) group by 1 order by 1;
select count(*) from (select a as c from so group by 1) x
  where not exists (select from (select b as c from so union all select b from so) y where x.c in (select 2));
select count(*) from (select a as c from so group by 1) x
  left join (select b as c from so union all select b from so) y
  on x.c = 1 or exists (select from so z where z.b = x.c and z.a > 1);
drop table so;
