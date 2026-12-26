-- no join of three of the relations is allowed, as the anti join and the joins of the nullable side come first
set client_min_messages=warning; create schema empty_level; set search_path to empty_level;
create table a(k int, v int, w int); create table b(k int, v int, w int);
insert into a select i%50, i%7, i from generate_series(1,300) i; insert into b select i%30, i%7, i from generate_series(1,300) i;
analyze a; analyze b;
explain (costs off) select x.k, y.w, p.w, q.k from (b x left join a y on x.v = y.k) right join (a p left join b q on p.k = q.k) on x.k = q.k where q.k is null;
explain (costs off) select x.k, y.w, z.v, p.w, q.k from (b x left join a y on x.v = y.k left join b z on y.v = z.k) right join (a p left join b q on p.k = q.k) on x.k = q.k where q.k is null and p.w < 60;
select x.k, y.w, z.v, p.w, q.k from (b x left join a y on x.v = y.k left join b z on y.v = z.k) right join (a p left join b q on p.k = q.k) on x.k = q.k where q.k is null and p.w < 34 order by p.w;
