-- Subqueries that get the row they are evaluated for as a whole: every column
-- that they read must be in it, at its place.
create table t (id int, k int, v int);
create table b (id int, k int);
create table c (id int, k int);
insert into t select i, i, 0 from generate_series(1, 3) i;
insert into b select i, 3 from generate_series(1, 3) i;
insert into c select * from b;
-- UPDATE: the subquery reads both tables, one of them, or none
begin;
with w as (update t t6 set v = case when t6.id in (select b.id from b where t7.id = t6.k) then 100 else 1 end from b t7 where t6.id = t7.id returning t6.*) select * from w order by id;
with w as (update t t6 set v = case when t6.id in (select b.id from b where t6.k = 2) then 100 else 1 end from b t7 where t6.id = t7.id returning t6.*) select * from w order by id;
with w as (update t t6 set v = case when t6.id in (select b.id from b where t7.id = 2) then 100 else 1 end from b t7 where t6.id = t7.id returning t6.*) select * from w order by id;
with w as (update t t6 set v = case when t6.id in (select b.id from b where b.id = 2) then 100 else 1 end from b t7 where t6.id = t7.id returning t6.*) select * from w order by id;
with w as (update t t6 set v = case when exists (select from b where b.id = t6.id and t7.id = t6.k) then 100 else 1 end from b t7 where t6.id = t7.id returning t6.*) select * from w order by id;
with w as (update t t6 set v = case when t6.id not in (select b.id from b where t7.id = t6.k and b.id < 3) then 100 else 1 end from b t7 where t6.id = t7.id returning t6.*) select * from w order by id;
with w as (update t t6 set v = (array(select t6.k + t7.k from b where b.id = t6.id))[1] from b t7 where t6.id = t7.id returning t6.*) select * from w order by id;
with w as (update t t6 set v = (select count(*) from b where b.id = t6.id and t7.id = t6.k) from b t7 where t6.id = t7.id returning t6.*) select * from w order by id;
with w as (update t t6 set (v, k) = (select b.id + t6.k, t7.k from b where b.id = t6.k and exists (select from c where c.id = t6.id)) from b t7 where t6.id = t7.id returning t6.*) select * from w order by id;
rollback;
-- nobody reads the rows
begin;
with w as (update t t6 set v = case when t6.id in (select b.id from b where t7.id = t6.k) then 100 else 1 end from b t7 where t6.id = t7.id) select 1;
select * from t order by id;
rollback;
-- INSERT, DELETE, MERGE
begin;
with w as (insert into c select t6.id, case when t6.id in (select b.id from b where t7.id = t6.k) then 100 else 1 end from t t6, b t7 where t6.id = t7.id returning *) select * from w order by id;
with w as (delete from c using t t6, b t7 where t6.id = t7.id and c.id = t6.id and (t6.id in (select b.id from b where t7.id = t6.k and b.id < 3) or t6.k = 77) returning c.*) select * from w order by id, k;
with w as (merge into t using b t7 on t.id = t7.id when matched and exists (select from b where b.id = t.k and b.id < 3) then update set v = case when t.id in (select b.id from b where t7.id = t.k) then 100 else 1 end when matched then delete returning merge_action(), t.*) select * from w order by id;
rollback;
begin;
with w as (merge into t using (select t7.id, t7.id in (select b.id from b where b.k = t7.k) as p from b t7) s on t.id = s.id when matched and s.p then update set v = 5 when not matched then insert values (9, 9, 9) returning t.*) select * from w order by id;
rollback;
-- RETURNING
begin;
with w as (update t t6 set v = 1 from b t7 where t6.id = t7.id returning t6.id, t6.id in (select b.id from b where t7.id = t6.k) as p, exists (select from b where b.k = t6.k and t7.id = 3) as q, array(select b.id + t7.k from b where b.id = t6.k) as r) select * from w order by id;
with w as (delete from t t6 using b t7 where t6.id = t7.id returning t6.id, t6.id in (select b.id from b where t7.id = t6.k) as p) select * from w order by id;
with w as (insert into t select id, id, 0 from b returning id, id in (select b.id from b where b.k = t.k) as p) select * from w order by id;
rollback;
-- subqueries in subqueries, several WITH queries
begin;
with w as (update t t6 set v = case when t6.id in (select b.id from b where exists (select from c where c.id = b.id and c.id = t6.k and t7.id in (select c2.id from c c2 where c2.id = t6.id))) then 100 else 1 end from b t7 where t6.id = t7.id returning t6.*) select * from w order by id;
with s as (select id, k from b), w as (update t t6 set v = case when t6.id in (select s.id from s where s.id = t6.k and t7.k = 3) then 100 else 1 end from b t7 where t6.id = t7.id returning t6.*), x as (insert into c select w.id, case when w.v in (select 100 from b where b.id = w.k) then 7 else 8 end from w, b t7 where w.id = t7.id returning *) select w.*, x.k as xk from w join x using (id) order by id;
with w as (update t t6 set v = case when t6.id in (select b.id from b where t7.id = t6.k) then 200 else 1 end from b t7 where t6.id = t7.id returning t6.*) insert into c select w.id, case when w.id in (select b.id from b where b.id = w.k and t7.k = 3) then w.v else 0 end from w, b t7 where w.id = t7.id returning *;
with w as (insert into c values (11, 11) returning *) update t t6 set v = case when t6.id in (select b.id from b where t7.id = t6.k) then 300 else 1 end from b t7 where t6.id = t7.id and exists (select from w) returning t6.*;
rollback;
-- in a function
create function changed(f int) returns setof t language sql as $$ with w as (update t t6 set v = case when t6.id in (select b.id from b where t7.id = t6.k and b.id >= f) then 100 else 1 end from b t7 where t6.id = t7.id returning t6.*) select * from w $$;
create function changes(f int) returns text language plpgsql as $$ declare r text; begin with w as (update t t6 set v = case when t6.id in (select b.id from b where t7.id = t6.k and b.id >= f) then 100 else 1 end from b t7 where t6.id = t7.id returning t6.*) select string_agg(w::text, ' ' order by id) into r from w; return r; end $$;
begin; select * from changed(2) order by id; select changes(3); rollback;
prepare p as with w as (update t t6 set v = case when t6.id in (select b.id from b where t7.id = t6.k and b.id >= $1) then 100 else 1 end from b t7 where t6.id = t7.id returning t6.*) select * from w order by id;
begin; execute p (2); execute p (3); rollback;
-- a WITH query in the subquery that reads the outer row
select t6.id, t6.id in (with q as (select t6.k as x) select b.id from b, q where b.id = q.x) as p, exists (with q as (select t6.k as x) select from b, q where b.id = q.x and t7.id = 2) as e, array(with q as (select t6.k as x) select b.id + q.x from b, q where b.id = t7.id) as a from t t6, b t7 where t6.id = t7.id order by t6.id;
select t6.id, sum(case when t6.id in (with q as (select t6.k as x) select b.id from b, q where b.id = q.x) then t7.k else 0 end) from t t6, b t7 where t6.id = t7.id group by t6.id order by t6.id;
select t6.id from t t6, b t7 where t6.id = t7.id order by array(with q as (select -t6.k as x) select q.x from q);
begin;
update t t6 set v = case when t6.id in (with q as (select t6.k as x) select b.id from b, q where b.id = q.x) then 100 else 1 end from b t7 where t6.id = t7.id returning t6.*;
with w as (update t t6 set v = case when t6.id in (with q as (select t6.k as x) select b.id from b, q where b.id = q.x and t7.k = 3) then 200 else 1 end from b t7 where t6.id = t7.id returning t6.*) select * from w order by id;
rollback;
-- several columns from one subquery
create table t2 (id int, k int, v int); create table b2 (id int, k int, z int);
insert into t2 select i, i + 10, i + 20 from generate_series(1, 2) i; insert into b2 select i, i + 30, i + 40 from generate_series(1, 2) i;
begin; update t2 t6 set (v, k) = (select 5, t7.k) from b2 t7 where t6.id = t7.id returning t6.*; rollback;
begin; update t2 t6 set (v, k) = (select t7.z, t7.k) from b2 t7 where t6.id = t7.id returning t6.*, t7.*; rollback;
begin; update t2 t6 set (v, k) = (select t7.z, 1) from b2 t7 where t6.id = t7.id returning t6.*, t7.*; rollback;
begin; update t2 t6 set (v, k) = (select t6.v, t6.k) from b2 t7 where t6.id = t7.id returning t6.*, t7.*; rollback;
set enable_mergejoin = off;
begin; update t2 t6 set (v, k) = (select t7.z, t7.k) from b2 t7 where t6.id = t7.id returning t6.*, t7.*; rollback;
set enable_hashjoin = off;
begin; update t2 t6 set (v, k) = (select t7.z, t7.k) from b2 t7 where t6.id = t7.id returning t6.*, t7.*; rollback;
begin; update t2 t6 set (v, k) = (select t7.z, t7.k) from b2 t7 returning t6.*, t7.*; rollback;
