-- The FROM list of a data-modifying WITH query does not read the target.
create table a (id int, k int); create table b (id int, k int);
delete from a t2 using b t3, generate_series(1, least(id, 4)::int) t4(k) where t2.k = t3.id;
delete from a t2 using generate_series(1, id) t4(k) where t2.k = t4.k;
delete from a t2 using generate_series(1, least(id, 4)) t4(k) where t2.k = t4.k;
update a t2 set k = 1 from b t3, generate_series(1, id) t4(k) where t2.k = t3.id;
update a t2 set k = 1 from b t3, lateral (select id) t4(k) where t2.k = t3.id;
with w as (delete from a t2 using b t3, generate_series(1, id) t4(k) where t2.k = t3.id returning t2.id) select * from w;
with w as (update a t2 set k = 1 from b t3, generate_series(1, t2.id) t4(k) where t2.k = t3.id returning t2.id) select * from w;
merge into a t2 using (b t3 join generate_series(1, id) t4(k) on true) on t2.k = t3.id when matched then delete;
insert into a values (1, 1), (2, 2); insert into b values (1, 5), (2, 6), (3, 7);
with x as (select 1 as q), w as (update a set k = b.k from b, x where b.id = a.id and x.q = b.id returning a.*) select * from w;
with x as (delete from b where id = 1 returning id, k), w as (update a set k = -x.k from x where x.id = a.id returning a.*) select * from w;
with w as (with y as (select 2 as q) update a set k = 9 from y where q = a.id returning a.*) select * from w;
with w as (delete from a using nosuch returning a.*) select * from w;
with w as (delete from a using (select id from a) z where z.id = a.id returning z.*) select * from w;
with recursive r(n) as (select 1 union all select n + 1 from r where n < 3), w as (update b set k = r.n from r where r.n = b.id returning b.*) select * from w order by 1;
