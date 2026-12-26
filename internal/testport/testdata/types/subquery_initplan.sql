-- A condition with the value of a sublink moves into a view: its InitPlan stays with the
-- query that the condition is written in. The columns of the view have names of their own.
create table li(sk int, p numeric, d numeric); insert into li select i%2000, i, 0.1 from generate_series(1,20000) i;
create table su(sk int primary key, n text); insert into su select i, 's' from generate_series(0,1999) i;
analyze li; analyze su;
create view r0 (sno, tot) as select sk, sum(p*(1-d)) from li group by sk;
create view r1 (sno, pp) as select sk, p from li offset 0;
create view r2 (sno, pp) as select distinct sk, d from li;
create view r4 as select sno, tot from r0 union all select sno, tot * 2 from r0;
set enable_hashjoin=off; set enable_mergejoin=off;
-- TPC-H Q15
explain (costs off) select su.sk, n, tot from su, r0 where su.sk = sno and tot = (select max(tot) from r0) order by su.sk;
explain (costs off, verbose) select su.sk, n, tot from su, r0 where su.sk = sno and tot = (select max(tot) from r0) order by su.sk;
select su.sk, n, tot from su, r0 where su.sk = sno and tot = (select max(tot) from r0) order by su.sk;
explain (costs off) select * from r0 where tot = (select max(tot) from r0);
explain (costs off) select * from r0 a join r0 b using (sno) where sno = (select max(sk) from su);
select * from r0 a join r0 b using (sno) where sno = (select max(sk) from su);
explain (costs off) select * from r0 where tot = any (array(select p from li where sk = 1));
-- through the arms of a UNION ALL
explain (costs off) select * from r4 where sno = (select max(sk) from li);
select count(*) from r4 join su on su.sk = r4.sno where sno > (select 1000);
-- through an EXCEPT, whose arms have InitPlans of their own
explain (costs off) select * from (select sno from r0 where tot > (select 7.0) except select sk from su where sk = (select 8)) x where sno = (select 3);
-- the names of sort keys and parameters
explain (costs off) select su.sk, n, tot from su, r0 where su.sk = sno order by su.sk desc, tot;
explain (costs off) select sno, n from su, r0 where su.sk = sno order by sno;
explain (costs off) select su.sk, n from su, r1 where su.sk = sno order by su.sk;
explain (costs off) select su.sk, n from su, r2 where su.sk = sno order by su.sk;
explain (costs off) select su.sk, n, tot from su, (select sk as sno, sum(p) as tot from li group by sk) x where su.sk = sno order by su.sk;
