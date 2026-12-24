-- Assignments to elements and slices of arrays, to fields, and to parts of these.
create type pair as (x int, y text);
create type deep as (p pair, n int[], ps pair[]);
create domain posints as int[] check (value[1] > 0);
create domain dpair as pair check ((value).x > 0);
create table t (id int, a int[], b text[], c pair, d deep, ps pair[], pi posints, dp dpair, v varchar(3)[], pt point);
insert into t (id) values (1);
insert into t values (2, '{1,2,3}', '{a,b}', '(1,one)', '("(1,one)","{1,2}","{""(1,one)""}")', '{"(1,one)","(2,two)"}', '{1,2}', '(1,one)', '{abc}', '(1,2)');
-- elements
update t set a[2] = 20, b[3] = 'c "q"';
select id, a, b from t order by id;
update t set a[-1] = 0 where id = 2;
select a from t where id = 2;
update t set a[2.4] = 5, a[1::int8] = 6 where id = 1;
update t set a['1'] = '7' where id = 1;
select a from t where id = 1;
update t set a = null where id = 1;
update t set a[1][2] = 5 where id = 1;
select a, array_dims(a) from t where id = 1;
update t set a[1][3] = 5 where id = 1;
update t set a[1] = 5 where id = 1;
update t set a[null] = 5 where id = 1;
update t set a[2:null] = '{1}' where id = 1;
update t set a[2] = null where id = 2;
select a from t where id = 2;
update t set a[1] = 'x';
update t set a[1] = true;
update t set a['x'] = 1;
update t set a[true] = 1;
update t set a = '{1}', a[1] = 2;
update t set a[1] = 2, a = '{1}';
update t set id = 1, id = 2;
update t set id[1] = 1;
update t set a[1][1][1][1][1][1][1] = 1;
update t set a[134217728] = 1 where id = 2;
-- slices
update t set a = '{1,2,3,4,5}';
update t set a[2:3] = '{20,30,40}' where id = 1;
update t set a[:2] = array[7,8], a[5:] = '{9}' where id = 2;
select id, a from t order by id;
update t set a[2:3] = '{1}';
update t set a[3:2] = '{1}';
update t set a[2:3] = null;
update t set a[7:8] = '{70,80}' where id = 1;
select a from t where id = 1;
update t set a = null where id = 1;
update t set a[1:2][3:4] = '{1,2,3,4}' where id = 1;
select a from t where id = 1;
update t set a = null where id = 1;
update t set a[1:] = '{1}' where id = 1;
update t set a[2:3] = 5;
update t set a[2:3] = array['a'];
-- fields
update t set c.x = 5;
select id, c from t order by id;
update t set c.y = 'a, "b" \ ()', c.x = null;
select id, c, (c).y from t order by id;
update t set c.z = 1;
update t set a.z = 1;
update t set c.x = 'q';
update t set c.x = true;
update t set c.* = row(1,2);
update t set t.a = '{1}';
update t set nosuch.a = 1;
update t u set u.id = 1;
update t u set t.id = 1;
update t set c.x = default;
update t set a[1] = default;
update t set c = default, id = default where false;
-- nested
update t set d.p.x = 3, d.n[3] = 4, d.ps[2].y = 'z';
select id, d from t order by id;
update t set ps[1].x = 9, ps[3] = row(3,'three'), ps[2].y = 'zwei';
select id, ps from t order by id;
update t set ps[1:2].x = 1;
update t set d.p.x.y = 1;
update t set d.p = row(1,2);
select id, d from t order by id;
-- old values on the right side
update t set a = '{1,2,3}';
update t set a[1] = a[2], a[2] = a[1], c.x = (c).x + a[3];
select id, a, c from t order by id;
-- domains
update t set pi[1] = 3, pi[2] = 4;
update t set pi[1] = 0, pi[2] = 5;
update t set pi[1] = 0, pi[1] = 5;
update t set pi[1] = -1;
update t set dp.x = 4, dp.y = 'four';
update t set dp.x = -4;
select id, pi, dp from t order by id;
-- lengths
update t set v[1] = 'abcd';
update t set v[1] = 'ab '::text, v[2] = 'abc   '::varchar;
select id, v from t order by id;
-- points
update t set pt[0] = 5;
update t set pt[1] = null;
select id, pt from t order by id;
update t set pt[2] = 5;
-- several columns
update t set (id, a[1], c.x) = (id + 10, 100, 200);
select id, a, c from t order by id;
update t set (a[1], a[2], c.y) = (select 1, 2, 'sub');
select id, a, c from t order by id;
update t set (a[1], a[2]) = (1, default);
update t set (a[1], a) = (1, '{1}');
update t set (id, nosuch) = (1, 2);
-- INSERT
delete from t;
insert into t (id, a[1], a[2], c.x, d.p.y) values (1, 10, 20, 5, 'y'), (2, 11, 21, 6, 'yy');
insert into t (id, a[2], pi[1], dp.x) values (3, 5, 1, 1);
insert into t (id, a[1:2], ps[2].x) select g, array[g, g], g from generate_series(4, 5) g;
select id, a, c, d, ps, pi, dp from t order by id;
insert into t (id, pi[1]) values (1, 0);
insert into t (a, a[1]) values ('{1}', 2);
insert into t (a[1], a) values (2, '{1}');
insert into t (id, id) values (1, 2);
insert into t (a[1]) values (default);
insert into t (c.x) values (default);
insert into t (a[1]) values ('x');
insert into t (a[1]) values (true);
insert into t (a[1]) select true;
insert into t (c.x) select 'q'::text;
insert into t (a[1], a[2]) values (1);
insert into t (a[1]) values (1, 2);
insert into t (nosuch[1]) values (1);
-- ON CONFLICT and MERGE
create table u (id int primary key, a int[], c pair);
insert into u values (1, '{1,2}', '(1,a)');
insert into u values (1, '{5,6}', '(2,b)') on conflict (id) do update set a[1] = excluded.a[2], c.y = (excluded.c).y returning *;
insert into u values (1) on conflict (id) do update set u.a = null;
insert into u values (1) on conflict (id) do update set a = null, a = '{}';
merge into u using (values (1, 7), (2, 8)) s(i, n) on id = i
  when matched then update set a[2] = n, c.x = n
  when not matched then insert (id, a[1], a[2], c.y) values (i, n, n + 1, 'new');
select * from u order by id;
merge into u using (values (1)) s(i) on id = i when matched then update set u.a = null;
merge into u using (values (1)) s(i) on id = i when matched then update set a[1] = default;
merge into u using (values (5)) s(i) on id = i when not matched then insert (id, a[1]) values (i, default);
merge into u using (values (5)) s(i) on id = i when not matched then insert (id, a[1], a) values (i, 1, '{}');
merge into u using (values (1)) s(i) on id = i when matched then update set a[1] = 1, a = null;
-- views, prepared statements, functions
create view w as select id, a as arr, c from u;
update w set arr[1] = 77, c.x = 78 where id = 1;
insert into w (id, arr[1], arr[2]) values (3, 1, 2);
select * from w order by id;
prepare p as update u set a[$1] = $2, c.y = $3 where id = $4 returning *;
execute p (2, 5, 'prep', 1);
select name, parameter_types from pg_prepared_statements;
create function f(i int, n int) returns setof u language sql as 'update u set a[i] = n, c.x = n where id = 1 returning *';
select * from f(3, 33);
do $$ begin update u set a[1] = 1, c.y = 'do' where id = 2; end $$;
select * from u order by id;
-- in a WITH, and with FROM
with x as (update u set a[1] = 0 returning *) select * from x order by id;
update u set a[1] = s.n, c.x = s.n from (values (1, 100), (2, 200)) s(i, n) where s.i = u.id;
select * from u order by id;
