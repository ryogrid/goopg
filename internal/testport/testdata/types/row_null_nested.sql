-- P18-140: a field that is itself a row is not NULL if all of its fields are
create table a(id int, k int); create table b(id int, m int, s text); insert into a values (1, 1), (2, 2), (3, null); insert into b values (1, 1, 'x'), (2, 2, null);
create view v as select a.id, b.m, b as r from a left join b on a.id = b.id;
select 1, id from v where v is not null;
select 2, id from v t1 where t1.r is not null;
select 3, id, t1 is null, t1 is not null, t1.r is null, t1.r is not null, not (t1 is null) from v t1 order by id;
select 4, a.id from a join b on a.id = b.id where row(a.id, b) is not null order by 2;
select 5, a.id from a join b on a.id = b.id where row(a.id, b.*) is not null order by 2;
select 6, a.id from a left join b on a.id = b.id and b.id = 9 where row(b, 1) is null order by 2;
select 7, row(row(null, null), 1) is not null, row(row(null, null)) is null, row(null::b) is null, row('(,,)'::b) is null, row('(,,)'::b, 1) is not null;
select 8, id from (select a.id, b as r from a left join b on a.id = b.id offset 0) q where q is not null order by 2;
create domain db as b;
create table c(id int, r b, d db); insert into c values (1, null, null), (2, row(null, null, null), row(null, null, null)), (3, row(1, null, 'x'), row(1, null, 'x')), (4, row(1, 2, 'x'), row(1, 2, 'x'));
select id, r is null, r is not null, d is null, d is not null, row(r) is null, row(r) is not null, row(r, id) is not null, row(row(r)) is null from c order by id;
select id, c is null, c is not null, row(c) is not null, row(c.*) is not null, row(row(null)) is null from c order by id;
select t.id from c t left join c u on u.id = t.id + 1 where row(t.id, u) is not null order by 1;
select t.id from c t left join c u on u.id = t.id + 1 where row(u, null) is null order by 1;
select count(*) filter (where x is not null) from (select id, r from c) x;
do $$ declare x record; begin for x in select id, r from c order by id loop raise notice '% % %', x.id, x is null, x is not null; end loop; end $$;
