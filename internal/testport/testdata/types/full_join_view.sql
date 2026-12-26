-- The conditions of a FULL JOIN are not looked at before the view is read.
create table a (id int, k int, s text);
create view q1 as select t2.id as y, 'a' as u from a t2 full join (select t6.k as y from a t6 group by t6.k) t5 on 5 = 3;
\d q1
create view q2 as select t2.id as y, 'a' as u from a t2 full join (select distinct t6.k as y from a t6) t5 on true;
\d q2
create view q3 as select t2.id as y, 'a' as u from a t2 full join (select t6.k as y from a t6 group by t6.k) t5 on t2.id = t5.y;
\d q3
select t2.id as y, 'a' as u from a t2 full join (select t6.k as y from a t6 group by t6.k) t5 on 5 = 3;
select * from q1;
create view q4 as select t2.id as y, 'a' as u, t5.* from a t2 full join a t5 on t2.id < t5.k and t2.s > 'a';
\d q4
select * from q4;
prepare p as select t2.id from a t2 full join a t5 on t2.id < t5.k;
create view q5 as select * from (select t2.id as y, 'a' as u from a t2 full join (select t6.k as y from a t6 group by t6.k) t5 on 5 = 3) x;
insert into a values (1, 2, 'x');
select * from q5;
create function f() returns setof int language sql as 'select t2.id from a t2 full join a t5 on t2.id < t5.k';
create function g() returns setof int language sql as 'select t2.id from a t2 full join a t5 on 5 = 3';
select * from g();
create materialized view m as select t2.id as y, 'a' as u from a t2 full join a t5 on 5 = 3;
select * from m;
