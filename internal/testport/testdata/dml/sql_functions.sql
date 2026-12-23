-- SQL functions that change rows, and what a function sees of the changes that
-- the same statement has made.
create table t(tid int, balance int);
insert into t values (1,100),(2,200),(3,300),(3,301);
-- the first row is the result, but all are changed
create function upd(sid int) returns int language sql as $$ update t set balance = balance + 1 where tid = sid returning balance $$;
create function val(sid int) returns int language sql as $$ select balance from t where tid = sid order by 1 $$;
create function del(sid int) returns int language sql as $$ with d as (delete from t where tid=sid returning balance) select balance from d $$;
create function mrg(sid int) returns int language sql as $$ merge into t using (values (1)) v on tid = sid when matched then update set balance = balance+10 returning balance $$;
select upd(3), val(3);
select * from t order by 1,2;
select * from val(3);
select val(99), upd(99);
select mrg(3);
select * from t order by 1,2;
select del(3);
select * from t order by 1,2;
-- the last statement must return rows
create function bad() returns int language sql as $$ insert into t values (1,1) $$;
create function bad() returns int language sql as $$ merge into t using (values (1)) v on true when matched then delete $$;
create function updset(sid int) returns setof int language sql as $$ update t set balance = balance + 1 where tid <= sid returning balance $$;
select updset(2);
select * from updset(2);
create function mrgset(sid int) returns table(a text, x int, y int) language sql as $$ merge into t using (values (1)) v on tid = sid when matched then update set balance = balance+10 returning merge_action(), t.* $$;
select * from mrgset(1);
select mrgset(2);
-- each statement and each volatile function sees the changes before it
create function sumof(s int) returns int language plpgsql as $$ begin return (select sum(balance) from t where tid = s); end $$;
create function sumstable(s int) returns int stable language plpgsql as $$ begin return (select sum(balance) from t where tid = s); end $$;
create function insset(s int) returns setof int language sql as $$ insert into t values (s,1); insert into t values (s,2); select balance from t where tid=s order by 1 $$;
insert into t values (3,1000);
select sumof(3), upd(3), sumof(3), upd(3), sumof(3), sumstable(3);
begin; select val(3), upd(3), val(3); select val(3), upd(3), val(3); commit;
select * from insset(5);
select insset(6);
select tid, upd(tid), val(tid) from t where tid < 3 order by 1;
-- functions with arguments from a sibling, alone in a LATERAL subquery
create function pair(a int, b int) returns table(x int, y int) language sql as $$ select $1, $2 $$;
create function mrg3(sid int, balance int, delta int, out action text, out tid int, out new_balance int) language sql as $$
  merge into t using (values ($1,$2,$3)) as v(sid,balance,delta) on tid = v.sid
  when matched then update set balance = t.balance + v.delta
  when not matched then insert (balance, tid) values (v.balance + v.delta, v.sid)
  returning merge_action(), t.* $$;
select m.* from (values (1,0,3),(9,4,3)) v(sid,balance,delta), lateral (select action, tid, new_balance from mrg3(sid, balance, delta)) m;
select m.* from (values (1,2),(3,4)) v(a,b), lateral (select x, y from pair(a, b)) m;
select v.a, s.x from (values (1),(2)) v(a) left join lateral (select x, y from pair(v.a, 7)) s on s.x = 1;
select a, (select sum(y) from (values (1),(2)) w(b), lateral (select x, y from pair(v.a, b)) s) from (values (1),(2)) v(a);
select a, (select sum(x) from (values (1),(2)) w(b), (select x, y from pair(v.a, 7)) s) from (values (1),(2)) v(a);
select a, (select sum(x + b) from (values (1),(2)) w(b), pair(v.a, b)) from (values (1),(2)) v(a);
select a, (select string_agg(b || ':' || g, ' ') from (values (1),(2)) w(b), generate_series(b, v.a + 1) g) from (values (1),(2)) v(a);
select a, (select string_agg(m, '-') from regexp_split_to_table(v.a, ',') m) from (values ('1,2'),('3')) v(a);
-- a name in the body is a column first, then a parameter
create table c(id int, amount int, note text);
insert into c values (1,10,'a'), (2,20,'b');
create function f1(id int, amount int) returns bigint language sql as $$ select count(*) from c where id = id and amount >= 0 $$;
create function f2(id int, k int) returns bigint language sql as $$ select count(*) from c where c.id = f2.id and amount > k $$;
create function f3(id int, amount int, note text) returns c language sql as $$ insert into c (id, amount, note) values (id, amount, note) returning * $$;
create function f4(k int, amount int) returns int language sql as $$ update c set amount = f4.amount where id = k returning amount $$;
create function f5(k int) returns setof c language sql as $$ select id, sum(amount)::int as k, max(note) from c group by id order by k desc limit k $$;
create function f6(k int) returns int language sql as $$ select k + z.k from (select k) z $$;
create function f7(r c) returns text language sql as $$ select r.note || (r).id || f7.r.amount $$;
create function f8(r c) returns setof c language sql as $$ select r.id, r.amount, r.note union all select c.* from c where c.id = r.id $$;
create function f9(n int, d text default 'x''n') returns text language sql as $$ select 'n' || n || d from generate_series(1, n) order by 1 limit 1 $$;
create function f10(c c) returns setof int language sql as $$ select c.id from c order by 1 $$;
create function f11(k int) returns setof int language sql as $$ with w as (select id from c where id > k), x(k) as (values (77)) select id from w union all select k from x order by 1 $$;
create function f12(k int) returns bool language sql as $$ select exists (select from c where id = k) and k in (select id from c) and k = any (array[k, 5]) $$;
create function f13(k int) returns int language sql as $$ select case k when 1 then k * 10 else -k end $$;
select f1(1, 5), f2(1, 5), f2(1, 10);
select f3(3, 30, 'c');
select f4(1, 11);
select * from f5(2);
select f6(4), f9(2), f12(1), f12(9), f13(1), f13(2);
select f7(c), f7(row(5,6,'z')::c) from c order by 1;
select * from f8(row(1,2,'q')::c) order by 1, 2;
select f10(row(1,2,'q')::c);
select * from f11(1);
create procedure p1(id int, amount int) language sql as $$ insert into c values (id, amount, 'p'); update c set note = note || p1.id where c.id = p1.id $$;
call p1(8, 80);
select * from c order by 1;
-- a composite result from the columns of a statement
create type two as (a int, b text);
create type one as (a int);
create function h1() returns two language sql as $$ select 1, 'x,y' $$;
create function h2() returns two language sql as $$ select row(1, 'x')::two $$;
create function h3() returns setof two language sql as $$ select 1, 'x' union all select 2, null $$;
create function h4() returns c language sql as $$ delete from c where id = 8 returning * $$;
create function h5() returns one language sql as $$ select 1 $$;
create function h6() returns one language sql as $$ select row(1)::one $$;
create function h7() returns setof c language sql as $$ select c from c order by id $$;
select h1(), h2(), h4(), h5(), h6();
select h3();
select h7();
create function h8(k int) returns c language sql as $$ select * from c where id = k $$;
select h8(2), h8(99);
select * from h8(2);
select * from h8(99);
create function h9(out d date, out n numeric, out a int[], out b bool, out v varchar, out f float8) returns setof record language sql as $$ values (date '2020-1-2', 9.50, array[1,2], true, 'x', 1e10), ('2019-1-2', 10, null, false, null, 9) $$;
select *, d + 1, a[1], not b from h9() order by n;
select max(d), max(n), max(f) from h9();
