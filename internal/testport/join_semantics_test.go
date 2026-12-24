package testport

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// joinSemanticsSetup: t0 to t4 are the tables of scripts/join-fuzz.py.
const joinSemanticsSetup = `create table t0(a int, b int); create table t1(a int primary key, b int, c int); create table t2(a int, b int, d int not null);
create table t3(a int not null unique, e int); create table t4(a int, b int, f int); create index on t4(a); create index on t2(b,a);
insert into t1 values (1,1,1),(2,2,null),(3,null,2),(4,1,3),(5,null,null);
insert into t2 values (1,1,1),(1,2,2),(2,null,3),(null,1,1),(null,null,2),(3,3,0);
insert into t3 values (1,1),(2,null),(3,2),(6,3);
insert into t4 values (1,null,1),(2,2,2),(2,2,2),(null,3,null),(4,1,0);
create table l1(a int, b int); insert into l1 select i, i from generate_series(1,3) i;
create table st(id int primary key, v int); insert into st select i, i*10 from generate_series(1,5000) i;
create table sb(id int, v int); create index on sb(id); insert into sb select i%500, i from generate_series(1,5000) i;
create table dd(x int, y int); insert into dd values (1,10),(1,11),(2,20);
create table zz(x int); insert into zz values (0),(1),(2),(3);
create table f1(id int, v int); create table f2(id int, w int); create table f3(id int, k int);
insert into f1 values (1,1),(2,2); insert into f2 values (2,2),(3,3); insert into f3 values (3,3),(4,4);
create table a(x int, y int); create table b(x int, z int); create table c(x int, w int);
insert into a values (1,1),(2,2),(3,3); insert into b values (1,1),(2,2); insert into c values (1,1),(2,2),(2,3);
create table pt(id int) partition by list(id); create table pt1 partition of pt for values in (2);
create table pt2(id int) partition by list(id); create table pt21 partition of pt2 for values in (2); create table pt22 partition of pt2 for values in (3);
insert into pt values (2); insert into pt2 values (2),(3);
create view usv as select x as q1, (select y from dd t where t.x = i8.x) as t_sub from dd i8;
create sequence sq;
create view vb as select d as w from t2; create view vd as select w from vb; create view vr(n) as select length(vb::text) from vb; create view vs as select a, b, c from t1;
analyze t0; analyze t1; analyze t2; analyze t3; analyze t4; analyze l1; analyze st; analyze sb; analyze dd; analyze zz; analyze f1; analyze f2; analyze f3; analyze a; analyze b; analyze c;`

// joinSemanticsQueries: section of docs/design/postgres-fdw/12, statement, and
// known = true while goopg still differs under one of the settings.
var joinSemanticsQueries = []struct {
	section string
	known   bool
	sql     string
}{
	// A CTE that reads an outer row, named from a query level further in.
	{"2.1", false, "SELECT o.a, (WITH c AS MATERIALIZED (SELECT o.a*10 AS k) SELECT (SELECT k FROM c)) FROM t1 o"},
	{"2.1", false, "SELECT o.a, (WITH c AS MATERIALIZED (SELECT o.a*10 AS k FROM t2) SELECT sum((SELECT max(k)+r.a FROM c)) FROM t2 r) FROM t1 o"},
	{"2.1", false, "SELECT o.a, (WITH c AS MATERIALIZED (SELECT o.a*10 AS k), d AS MATERIALIZED (SELECT k+o.a AS m FROM c) SELECT (SELECT m FROM d)+(SELECT sum(k) FROM c, d)) FROM t1 o"},
	{"2.1", false, "SELECT o.a, (WITH RECURSIVE c(k) AS (SELECT o.a UNION ALL SELECT k+1 FROM c WHERE k<o.a+3) SELECT (SELECT sum(k) FROM c)) FROM t1 o"},

	{"2.8", false, "select r1.f, count(*) from t4 r1 where not exists (select 1 from t1 r5 where (exists (select 1 from t3 r6 where r6.e = r1.f) and r1.f <= r5.c)) group by 1"},
	{"2.8", false, "select r8.a, r8.e from t0 full join t3 r8 on t0.a = r8.e where r8.a in (select (select 1 from t1 r17 where r17.b = r16.a limit 1) from t4 r16)"},
	{"2.8", false, "select r2.a from t3 r2 where exists (select 1 from t3 r3 where r3.a+1 = r2.a and r3.e = r2.e) and exists (select 1 from t2 r4 where r4.b = r2.e)"},

	// Conditions on the outer row, HAVING without aggregates.
	{"7", false, "select a, (select sum(r2.a) from t4 r2 where r1.a < 2 and r2.f > 0) from t1 r1"},
	{"7", false, "select r1.a, s.a from t1 r1, lateral (select r2.a from t4 r2 where r1.a < 3 and r2.f > 0 order by 1 limit 1) s"},
	{"7", false, "select a from t1 r1 where r1.a in (select r2.a from t4 r2 where r1.a < 3 and r2.f > 0 offset 0)"},
	{"7", false, "select a, array(select r2.a from t4 r2 join t3 r3 on r3.a = r2.a where r1.a < 3 order by 1) from t1 r1"},
	{"7", false, "select a, (select count(*) from t4 r2 where r1.a < 2) from t1 r1"},
	{"7", false, "select b, count(*) from t4 group by b having exists (select 1 from t1 where a = 1)"},
	{"7", false, "select b, count(*) from t4 group by b having exists (select 1 from t1 where a = 100)"},
	{"7", false, "select b, count(*) from t4 group by b having b > (select min(a) from t1) and count(*) > 1"},
	{"7", false, "select b, count(*) from t4 group by b having exists (select 1 from t1 where t1.a = t4.b)"},
	{"7", false, "with c as (select 3 as x) select b, count(*) from t4 group by b having b < (select x from c)"},
	{"7", false, "RESET ALL; EXPLAIN (COSTS OFF) select a, (select sum(r2.a) from t4 r2 where r1.a < 2 and r2.f > 0) from t1 r1"},
	{"7", false, "RESET ALL; EXPLAIN (COSTS OFF) select b, count(*) from t4 group by b having exists (select 1 from t1 where a = 1)"},

	// Equivalence classes with a constant.
	{"7", false, "select r1.a, r2.d from t1 r1, t2 r2 where r1.a = r2.a and r1.a = 1"},
	{"7", false, "select r1.a, r2.d from t1 r1 left join t2 r2 on r1.a = r2.a where r1.a = 5"},
	{"7", false, "select r1.a, r2.d from t1 r1 left join t2 r2 on r1.a = r2.a + 1 where r1.a = 2"},
	{"7", false, "select r1.a, r2.d from t1 r1 left join t2 r2 on r1.a + 1 = r2.a where r1.a + 1 = 2"},
	{"7", false, "select r1.a, r2.a from t1 r1 left join t2 r2 on false"},
	{"7", false, "select r1.a, r2.a from t1 r1 left join t2 r2 on r1.a = r2.a and false"},
	{"7", false, "select r1.a, r2.a from t1 r1 left join t2 r2 on 1 = (select 1)"},
	{"7", false, "select r1.a, r2.a from t1 r1 left join t2 r2 on 1 = (select 2)"},
	{"7", false, "select r1.a from t1 r1 where r1.a = 1 and r1.a = 2"},
	{"7", false, "select a, r2.d from t1 r1 full join t2 r2 using (a) where a = 1"},
	{"7", false, "select r1.a, (select count(*) from t2 r3 left join t4 r4 on r3.d = r4.a where r3.d = r1.b) from t1 r1"},
	{"7", false, "select r1.a from t1 r1 where r1.a = 2 or exists (select 1 from t2 r3 left join t0 r4 on r3.d = r4.a where r3.d = r1.b)"},
	{"7", false, "select r1.a, r2.d from t1 r1, t2 r2 where r1.a = r2.a and r1.a = 1 and exists (select 1 from t4 r3 where r3.a = r2.a)"},
	{"7", false, "select r1.a, r2.d from t1 r1, t2 r2 where r1.a = r2.a and exists (select 1 from t3 r3 where r3.a = r2.a and r3.a = 1)"},
	{"7", false, "select r1.a from t1 r1 where r1.a = 2 and not exists (select 1 from t2 r2 where r2.a = r1.a and r2.d = 9)"},
	{"7", false, "RESET ALL; EXPLAIN (COSTS OFF) select * from st r1 join sb r2 on r1.id = r2.id where r1.id = 7"},
	{"7", false, "RESET ALL; EXPLAIN (COSTS OFF) select * from st r1 left join sb r2 on r1.id = r2.id + 100 where r1.id = 7"},
	{"7", false, "RESET ALL; EXPLAIN (COSTS OFF) select * from t1 r1 left join t2 r2 on false"},
	{"7", false, "RESET ALL; EXPLAIN (COSTS OFF) select r1.* from st r1 where r1.id = 7 and exists (select 1 from sb r2 where r2.id = r1.id)"},

	// FULL joins, and conditions above outer joins, in the join search.
	{"8", false, "select r1.a, r2.d from t1 r1 full join t2 r2 on r1.a < r2.a"},
	{"8", false, "select r1.a, r2.a from t1 r1 full join t4 r2 on true"},
	{"8", false, "select r1.a, r2.a from t1 r1 full join t4 r2 on false"},
	{"8", false, "select r1.a, r2.a, r2.b from t1 r1 full join t4 r2 on r1.a = r2.a and r1.b < 2"},
	{"8", false, "select r1.a, r2.a, r3.a from t1 r1 full join t2 r2 on r1.a = r2.a full join t4 r3 on r3.a = r2.b"},
	{"8", false, "select r1.a, r2.a, r3.a from t1 r1 full join t2 r2 on r1.a = r2.a join t3 r3 on r3.a = coalesce(r1.a, r2.a)"},
	{"8", false, "select r1.a, r2.a, r3.a from t1 r1 left join (t2 r2 full join t4 r3 on r2.a = r3.a) on r1.a = r3.a"},
	{"8", false, "select r1.a, r2.a from t1 r1 full join t2 r2 on r1.a = r2.a where r1.b = 1 or r2.b is null"},
	{"8", false, "select r1.a, r2.a from t1 r1 full join t2 r2 on r1.a = r2.a where r2.d = 1"},
	{"8", false, "select a, r1.b, r2.d from t1 r1 full join t2 r2 using (a) where a > 1"},
	{"8", false, "select s.id, sb.v from st s full join sb on s.id = sb.id where s.id > 4990 or s.id is null"},
	{"8", false, "select count(*), sum(r1.id), sum(r2.id) from st r1 full join st r2 on r1.id = r2.id"},
	{"8", false, "select r1.a, r2.b, r3.a from t1 r1 left join t2 r2 on r1.a = r2.a join t3 r3 on r3.e = r2.b or r2.b is null"},
	{"8", false, "select r2.a, r3.a from t2 r2 right join t3 r3 on r2.a = r3.a where coalesce(r2.b, 1) in (select e from t3)"},
	{"8", false, "select r2.a, r3.a from t3 r3 left join t2 r2 on r2.a = r3.a where coalesce(r2.b, 1) in (select r4.e from t3 r4 where r4.a = r3.a)"},
	{"8", false, "select r1.a, r2.a, r3.e from t1 r1 left join t2 r2 on r1.a = r2.a left join t3 r3 on r3.a = r2.b where exists (select 1 from t4 r4 where r4.b is not distinct from r3.e and r4.a = r1.a)"},
	{"8", false, "select r1.a, r2.a from t1 r1 left join t2 r2 on true and r1.a = r2.a join t3 r3 on true"},
	{"8", false, "select r1.a, r2.a, r3.a from t1 r1 left join (t2 r2 join t3 r3 on true) on r1.a = r2.a and r3.e = r1.b"},
	{"8", false, "RESET ALL; EXPLAIN (COSTS OFF) select * from st r1 full join sb r2 on r1.id = r2.id"},
	{"8", false, "RESET ALL; EXPLAIN (COSTS OFF) select * from st r1 left join (sb r2 left join st r3 on r2.v = r3.id) on r1.id = r2.id where r1.v = 50"},
	{"8", false, "RESET ALL; EXPLAIN (COSTS OFF) select * from t1 r1 left join t2 r2 on r1.a = r2.a left join st r3 on r3.id = r2.b"},
	{"8", false, "RESET ALL; EXPLAIN (COSTS OFF) select count(*) from st r1 full join (t1 r2 join t3 r3 on true) on r1.id = r2.a"},

	// Reported once, not seen any more.
	{"1", false, "SELECT r2.b, count(*) FROM t1 r1 LEFT JOIN t2 r2 ON r1.a=r2.a GROUP BY r2.b"},
	{"1", false, "SELECT a FROM t1 WHERE EXISTS (SELECT 1 FROM t2 WHERE t2.a=t1.a AND EXISTS (SELECT 1 FROM t1 WHERE t1.b=t2.b))"},
	{"1", false, "SELECT * FROM t1 r1 LEFT JOIN t2 r2 ON r1.a=r2.a LEFT JOIN t3 r3 ON r1.b=r3.a AND r2.b=1"},
	{"1", false, "SELECT * FROM t1 r1 RIGHT JOIN t2 r2 ON r1.a<>r2.a"},
	{"1", false, "SELECT * FROM t1 r1 RIGHT JOIN t2 r2 ON r1.a<>r2.a AND r1.b<>r2.b"},
	{"1", false, "SELECT r2, r2 IS NULL, r1 FROM t1 r1 LEFT JOIN t2 r2 ON r1.a=r2.a"},
	{"1", false, "SELECT r2, r2 IS NULL, r1 FROM t1 r1 FULL JOIN t2 r2 ON r1.a=r2.a"},
	{"1", false, "SELECT r1.a, r2.d, r3.e FROM t1 r1 LEFT JOIN (t2 r2 JOIN t3 r3 ON r2.a=r3.a) ON r1.a=r2.a"},
	{"1", false, "SELECT r1.* FROM t1 r1 LEFT JOIN t2 r2 ON r1.a=r2.a WHERE r2.a IS NULL"},
	{"1", false, "SELECT r1.*, r2.d FROM t1 r1 LEFT JOIN t2 r2 ON r1.a=r2.a WHERE r2.b IS NULL"},
	{"1", false, "SELECT r1.* FROM t1 r1 LEFT JOIN t2 r2 ON r1.a=r2.a AND r1.b=r2.b WHERE r2.d IS NULL"},
	{"1", false, "SELECT r1.* FROM t1 r1 LEFT JOIN t2 r2 ON r1.a=r2.a OR r1.b=r2.b WHERE r2.d IS NULL"},
	{"1", false, "SELECT r1.* FROM t1 r1 LEFT JOIN t2 r2 ON r1.b IS NOT DISTINCT FROM r2.b WHERE r2.d IS NULL"},
	{"1", false, "SELECT r1.* FROM t1 r1 LEFT JOIN t2 r2 ON r1.a=r2.a LEFT JOIN t3 r3 ON r3.a=r2.a WHERE r3.a IS NULL"},
	{"1", false, "SELECT r2.* FROM t1 r1 RIGHT JOIN t2 r2 ON r1.a=r2.a WHERE r1.a IS NULL"},
	{"1", false, "SELECT * FROM t1 r1 FULL JOIN t2 r2 ON r1.a=r2.a WHERE r1.a IS NULL"},
	{"1", false, "SELECT r1.* FROM t1 r1 LEFT JOIN (SELECT a, 1 AS k FROM t2) r2 ON r1.a=r2.a WHERE r2.k IS NULL"},

	// The parameter of a nested loop and a column of the outer query.
	{"2.0", false, "SELECT o.a, (SELECT sum(s.v) FROM l1 i JOIN st s ON s.id=i.a+o.a WHERE i.b<=o.b) FROM l1 o"},
	{"2.0", false, "SELECT o.a FROM l1 o WHERE EXISTS (SELECT 1 FROM l1 i JOIN st s ON s.id=i.a+o.a WHERE s.v=(i.a+o.a)*10 AND i.b<>o.b)"},
	{"2.0", false, "SELECT o.a, (SELECT sum(s.v) FROM l1 i LEFT JOIN st s ON s.id=i.a+o.a WHERE i.b<=o.b) FROM l1 o"},
	{"2.0", false, "SELECT o.a, x.* FROM l1 o, LATERAL (SELECT i.a AS i, s.v FROM l1 i JOIN st s ON s.id=i.a+o.a OFFSET 0) x"},
	{"2.0", false, "SELECT o.a, (SELECT sum(s.v) FROM l1 i JOIN st s ON s.id=i.a+o.a) FROM l1 o"},
	{"2.0", false, "SELECT o.a, (SELECT sum((SELECT sum(s.v) FROM l1 i JOIN st s ON s.id=i.a+o.a WHERE i.b<=m.b)) FROM l1 m) FROM l1 o"},
	{"2.0", false, "SELECT o.a, (SELECT sum(s.v) FROM l1 i JOIN st s ON s.id=i.a AND s.v>o.b*10) FROM l1 o"},
	{"2.0", false, "SELECT o.a, (SELECT sum(s.v) FROM l1 i JOIN st s ON s.id=i.a AND s.v>(SELECT max(z.x)*o.b FROM zz z WHERE z.x<=o.a)) FROM l1 o"},
	{"2.0", false, "SELECT o.a, (SELECT sum(s.v) FROM l1 i JOIN st s ON s.id=i.a AND s.v>(SELECT max(z.x)*5 FROM zz z WHERE z.x<=s.id)*o.a) FROM l1 o"},
	{"2.0", false, "SELECT o.a, (SELECT sum(s.v) FROM l1 i JOIN sb s ON s.id=i.a+o.a WHERE i.b<=o.b) FROM l1 o"},
	{"2.0", false, "SELECT o.a, (SELECT sum(s.v) FROM l1 i JOIN sb s ON s.id=i.a+o.a) FROM l1 o"},
	{"2.0", false, "SELECT o.a, (SELECT sum(s.v) FROM l1 i LEFT JOIN sb s ON s.id=i.a AND s.v>o.b*700) FROM l1 o"},
	{"2.0", false, "SELECT o.a, (SELECT sum(s.v) FROM l1 i JOIN sb s ON s.id=i.a AND s.v>o.b*700) FROM l1 o"},
	{"2.0", false, "SELECT o.a, (SELECT sum(s.v) FROM l1 i JOIN (sb s JOIN zz z ON z.x=s.v%4) ON s.id=i.a+o.a WHERE i.b<=o.b) FROM l1 o"},
	{"2.0", false, "SELECT o.a, (SELECT sum(s.v) FROM l1 i JOIN (SELECT * FROM st UNION ALL SELECT * FROM sb) s ON s.id=i.a+o.a WHERE i.b<=o.b) FROM l1 o"},
	{"2.0", false, "SELECT o.a, (SELECT sum(s.v) FROM l1 i JOIN st s ON s.id=i.a AND i.a<>o.a JOIN sb t ON t.id=s.id+o.a) FROM l1 o"},
	// EXPLAIN names both kinds.
	{"2.0", false, "RESET ALL; SET enable_hashjoin=off; SET enable_mergejoin=off; EXPLAIN (COSTS OFF) SELECT o.a, (SELECT sum(s.v) FROM l1 i JOIN st s ON s.id=i.a+o.a WHERE i.b<=o.b) FROM l1 o"},
	{"2.0", false, "RESET ALL; SET enable_hashjoin=off; SET enable_mergejoin=off; EXPLAIN (COSTS OFF) SELECT o.a, (SELECT sum(s.v) FROM l1 i JOIN st s ON s.id=i.a AND s.v>o.b*10) FROM l1 o"},
	{"2.0", false, "RESET ALL; SET enable_hashjoin=off; SET enable_mergejoin=off; EXPLAIN (COSTS OFF) SELECT o.a, (SELECT sum(s.v) FROM l1 i JOIN sb s ON s.id=i.a+o.a WHERE i.b<=o.b) FROM l1 o"},

	// Outer references of a sublink are columns of the clause.
	{"2.1", false, "SELECT r1.*, r2.* FROM t1 r1 LEFT JOIN t2 r2 ON r1.b=r2.a AND (SELECT count(*) FROM t2 r3 WHERE r3.d<r2.d) <> r1.b"},
	{"2.1", false, "SELECT r1.*, r2.* FROM t1 r1 LEFT JOIN t2 r2 ON r1.b=r2.a AND (SELECT r2.d) + r1.b = 3"},
	{"2.1", false, "SELECT 3 FROM t3 r1 LEFT JOIN t1 r3 ON r1.a<>r3.a WHERE r1.e=(SELECT count(*) FROM t4 r5 WHERE 1<>r3.c)"},
	{"2.1", false, "SELECT 1 FROM t2 r1 LEFT JOIN t3 r2 ON r1.a < ANY (SELECT 1 FROM t1 r6 JOIN t3 r7 ON true WHERE r7.a=r2.e)"},

	// References below nodes that walkExprTree did not visit.
	{"2.2", false, "SELECT 1 FROM t1 r1 WHERE EXISTS (SELECT 1 FROM t4 r5 LEFT JOIN t4 r6 ON r5.a=r6.f WHERE r6.f=r1.b AND 1 IS DISTINCT FROM r1.a)"},
	{"2.2", false, "SELECT 1 FROM t3 r1 JOIN t1 r5 ON true WHERE (SELECT 1 FROM t3 r7 WHERE 1=r1.e ORDER BY 1 LIMIT 1) IS DISTINCT FROM r5.b"},
	{"2.2", false, "SELECT r1.a, (SELECT count(*) FROM t2 r2 WHERE (r2.a=r1.a) IS NOT TRUE) FROM t1 r1"},
	{"2.2", false, "SELECT r1.a, (SELECT count(*) FROM t2 r2 WHERE (r1.a::text COLLATE \"C\")='1') FROM t1 r1"},
	{"2.2", false, "SELECT r1.a, (SELECT count(*) FROM t2 r2 WHERE r2.a IN (r1.a, r1.b)) FROM t1 r1"},
	{"2.2", false, "SELECT r1.a, (SELECT count(*) FROM t2 r2 WHERE 'a_1' LIKE 'a#_1' ESCAPE (CASE WHEN r1.a=1 THEN '#' ELSE '!' END)) FROM t1 r1"},

	// NULL elements of ANY and ALL.
	{"2.3", false, "SELECT 1 <> ALL (ARRAY[2,NULL]), 1 < ALL (ARRAY[2,NULL]), 3 < ANY (ARRAY[2,NULL]), 1 = ANY (ARRAY[2,NULL]), 2 <> ANY (ARRAY[2,NULL]), 1 = ALL (ARRAY[1,NULL])"},
	{"2.3", false, "SELECT 3 < ALL (ARRAY[2,NULL]), 1 < ANY (ARRAY[2,NULL]), 2 <> ALL (ARRAY[2,NULL]), 1 = ALL (ARRAY[2,NULL]), 1 <> ANY (ARRAY[2,NULL])"},
	{"2.3", false, "SELECT 1 <> ALL (SELECT e+1 FROM t3), 0 < ALL (SELECT e FROM t3), 3 < ANY (SELECT e FROM t3), 9 = ANY (SELECT e FROM t3), 9 NOT IN (SELECT e FROM t3)"},
	{"2.3", false, "SELECT NULL::int <> ALL (SELECT a FROM t0), NULL::int < ANY (SELECT a FROM t0), NULL::int < ALL (SELECT a FROM t1), NULL::int < ANY (SELECT a FROM t1), NULL::int < ALL ('{}'::int[]), 1 < ANY (NULL::int[])"},
	{"2.3", false, "SELECT 1 FROM t1 r1 JOIN t2 r2 ON true WHERE NOT r2.d < ANY (SELECT r5.f FROM t4 r5)"},
	{"2.3", false, "SELECT a FROM t1 r1 WHERE r1.b <> ALL (SELECT f FROM t4 r5 WHERE r5.a=r1.a OR r5.a IS NULL)"},
	// Rows: each operator with its own comparison.
	{"2.3", false, "SELECT (1,2) <> ALL (VALUES (1,2),(3,4)), (1,2) < ANY (VALUES (1,2),(3,4)), (1,2) = ALL (VALUES (1,2)), (1,2) = ANY (VALUES (1,2)), (1,5) NOT IN (VALUES (1,2))"},
	{"2.3", false, "SELECT ('a'::text,'b'::text) ~ ANY (SELECT 'a'::text,'b'::text)"},
	{"2.3", false, "SELECT (1,2) <> ALL (SELECT a,b FROM t2)"},
	{"2.3", false, "SELECT (1,2) <> ANY (SELECT a,b FROM t2)"},
	{"2.3", false, "SELECT (1,2) = ALL (SELECT a,b FROM t2)"},
	{"2.3", false, "SELECT (1,2) < ALL (SELECT a,b FROM t2)"},
	{"2.3", false, "SELECT (1,2) >= ANY (SELECT a,b FROM t2)"},
	{"2.3", false, "SELECT (1,2) NOT IN (SELECT a,b FROM t2)"},
	{"2.3", false, "SELECT (9,NULL::int) <> ALL (SELECT a,b FROM t2)"},
	{"2.3", false, "SELECT (9,NULL::int) < ANY (SELECT a,b FROM t2)"},
	{"2.3", false, "SELECT (0,NULL::int) < ALL (SELECT a,b FROM t2)"},
	{"2.3", false, "SELECT a, (a,b) > ALL (SELECT x.a, x.b FROM t2 x WHERE x.a=t2.a) FROM t2"},
	{"2.3", false, "SELECT (1,2) <> ALL (SELECT a,b FROM t2 WHERE false), (1,2) < ANY (SELECT a,b FROM t2 WHERE false)"},
	{"2.3", false, "SELECT NOT (1,2) = ALL (SELECT a,b FROM t2 WHERE false)"},
	{"2.3", false, "SELECT a FROM t2 WHERE (a,b) <> ALL (SELECT x.a, x.b FROM t2 x WHERE x.b=2)"},

	// Clauses at the wrong side of an outer join.
	{"2.4", false, "SELECT * FROM t1 r1 LEFT JOIN t4 r2 ON (1=r1.b OR (1<>r1.c AND r2.a=1))"},
	{"2.4", false, "SELECT * FROM t1 r1 RIGHT JOIN t4 r2 ON (1=r2.b OR (1<>r2.f AND r1.a=1))"},
	{"2.4", false, "SELECT r1.a, r2.a, r3.a FROM t1 r1 JOIN t2 r3 ON r1.a=r3.a LEFT JOIN t4 r2 ON (r1.b=1 AND r2.b=2) OR (r1.b=2 AND r2.b=1)"},
	{"2.4", false, "SELECT r1.* FROM t1 r1 WHERE NOT EXISTS (SELECT 1 FROM t2 r2 WHERE (r2.a=1 AND r1.b=1) OR (r2.a=2 AND r1.b=2))"},
	{"2.4", false, "SELECT r1.* FROM t1 r1 WHERE EXISTS (SELECT 1 FROM t2 r2 WHERE (r2.a=1 AND r1.b=1) OR (r2.a=2 AND r1.b=2))"},
	{"2.4", false, "SELECT r1.a, r3.a FROM t1 r1 LEFT JOIN (t2 r2 LEFT JOIN t3 r3 ON r2.a=r3.a) ON (r1.b=1 AND r3.a IS NULL) OR (r1.b=2 AND r3.a=1)"},
	{"2.4", false, "SELECT r1.a, r3.a FROM t1 r1 LEFT JOIN (t2 r2 JOIN t3 r3 ON (r2.a=1 AND r3.a=1) OR (r2.a=2 AND r3.a=3)) ON r1.a=r2.a"},
	{"2.4", false, "SELECT r1.a, r3.a FROM t1 r1 LEFT JOIN t2 r2 ON r1.a=r2.a JOIN t3 r3 ON (r1.a=1 AND r3.a=1) OR (r1.b=2 AND r3.a=3)"},
	{"2.4", false, "SELECT 1 FROM t1 r1 LEFT JOIN t1 r2 ON r1.a=r2.b WHERE r2.a = ANY (SELECT 2 FROM t3 r3 WHERE r3.e=r1.b)"},
	{"2.4", false, "SELECT 1 FROM t4 r1 LEFT JOIN t3 r2 ON r1.b<>1 WHERE EXISTS (SELECT 1 FROM t3 r13 WHERE r13.a=r1.f AND r13.e=r2.a)"},
	{"2.4", false, "SELECT r6.a FROM t1 r1 JOIN t3 r2 ON false RIGHT JOIN t3 r6 ON r2.a=r6.a"},
	{"2.4", false, "SELECT r1.a,r2.a FROM t4 r1 LEFT JOIN t3 r2 ON r1.b<>1 WHERE EXISTS (SELECT 1 FROM t3 r13 WHERE r13.a=r1.f AND r13.e IS NOT DISTINCT FROM r2.a)"},
	{"2.4", false, "SELECT r1.a,r2.a FROM t4 r1 LEFT JOIN t3 r2 ON r1.b<>1 WHERE NOT EXISTS (SELECT 1 FROM t3 r13 WHERE r13.a=r1.f AND r13.e IS NOT DISTINCT FROM r2.a)"},
	{"2.4", false, "SELECT r1.a,r2.a,r3.a FROM t4 r1 LEFT JOIN t3 r2 ON r1.b<>1 LEFT JOIN t1 r3 ON r3.a=r2.e WHERE r1.a IN (SELECT r13.a FROM t3 r13 WHERE r13.e IS NOT DISTINCT FROM r3.a)"},
	{"2.4", false, "SELECT r1.a,r2.a FROM t4 r1 LEFT JOIN t3 r2 ON r1.b<>1 WHERE EXISTS (SELECT 1 FROM t3 r13 WHERE r13.a=r1.f AND r2.a IS NULL)"},
	{"2.4", false, "SELECT r6.a,r1.a FROM t3 r6 LEFT JOIN (t1 r1 JOIN t3 r2 ON false) ON r2.a=r6.a"},
	{"2.4", false, "SELECT r6.a,r1.a FROM t3 r6 LEFT JOIN (t1 r1 JOIN t3 r2 ON r1.a=r2.a AND 1=2) ON r2.a=r6.a"},
	{"2.4", false, "SELECT r6.a,r1.a FROM t3 r6 LEFT JOIN t1 r1 ON r1.a=r6.a JOIN t3 r2 ON false"},
	{"2.4", false, "SELECT r6.a,r1.a FROM t3 r6 LEFT JOIN t1 r1 ON r1.a=r6.a LEFT JOIN t3 r2 ON false"},
	{"2.4", false, "SELECT r6.a FROM t1 r1 JOIN t3 r2 ON (SELECT false) RIGHT JOIN t3 r6 ON r2.a=r6.a"},
	{"2.4", false, "SELECT r6.a FROM t1 r1 JOIN t3 r2 ON NULL FULL JOIN t3 r6 ON r2.a=r6.a"},

	{"2.5", false, "SELECT r1.a, r3.a FROM t3 r1 JOIN t3 r2 ON r1.a=r2.a FULL JOIN t4 r3 ON r1.e=r3.a"},
	{"2.5", false, "SELECT r1.a, r3.a FROM t3 r1 JOIN t3 r2 ON r1.a=r2.a AND r1.e=2 RIGHT JOIN t4 r3 ON r1.e=r3.a"},
	{"2.5", false, "SELECT r1.a, r3.a, r4.a FROM t3 r1 JOIN t3 r2 ON r1.a=r2.a AND r1.e=2 LEFT JOIN t1 r5 ON r5.a=r1.a JOIN t1 r4 ON r4.a<>r1.a RIGHT JOIN t4 r3 ON r1.e=r3.a"},
	{"2.5", false, "SELECT r1.a, r3.a, r4.a FROM t3 r1 JOIN t3 r2 ON r1.a=r2.a JOIN t1 r4 ON r4.a=r1.a FULL JOIN t4 r3 ON r1.e=r3.a WHERE r3.a IS NOT NULL"},
	{"2.5", false, "SELECT r1.a, r3.a FROM t3 r1 JOIN t3 r2 ON r1.a=r2.a LEFT JOIN t4 r3 ON r1.e=r3.a"},

	// RIGHT JOIN first in a chain.
	{"2.6", false, "SELECT id FROM f1 RIGHT JOIN f2 USING (id) LEFT JOIN f3 USING (id) WHERE id=3"},
	{"2.6", false, "SELECT 1 FROM t4 r1 RIGHT JOIN t1 r2 ON true LEFT JOIN t0 r3 ON r1.a<r3.b WHERE r1.a<>1"},
	{"2.6", false, "SELECT * FROM f1 RIGHT JOIN f2 USING (id) JOIN f3 USING (id)"},
	{"2.6", false, "SELECT r1.*, r2.*, r3.* FROM t4 r1 RIGHT JOIN t1 r2 ON r1.a=r2.a JOIN t3 r3 ON r3.a=r1.b"},
	{"2.6", false, "RESET ALL; EXPLAIN (COSTS OFF) SELECT r1.a, r2.a, r3.a FROM t1 r1 RIGHT JOIN t2 r2 ON r1.a=r2.a JOIN t3 r3 ON r3.a=r2.a"},
	{"2.6", false, "SELECT r1.a FROM t1 r1 RIGHT JOIN t2 r2 ON r1.a=r2.a WHERE EXISTS (SELECT 1 FROM t3 r3 WHERE r3.a=r1.a) OR EXISTS (SELECT 1 FROM t4 r4 WHERE r4.a=r1.a)"},
	{"2.6", false, "SELECT r1.a FROM t2 r2 LEFT JOIN t1 r1 ON r1.a=r2.a WHERE EXISTS (SELECT 1 FROM t3 r3 WHERE r3.a=r1.a) OR EXISTS (SELECT 1 FROM t4 r4 WHERE r4.a=r1.a)"},
	// The merged column of a RIGHT JOIN is the right side's.
	{"2.6", false, "SELECT * FROM t1 r1 RIGHT JOIN t2 r2 ON r1.a=r2.a WHERE r1.a IS NULL"},
	{"2.6", false, "SELECT * FROM f1 RIGHT JOIN f2 USING (id) WHERE f1.id IS NULL"},
	{"2.6", false, "SELECT * FROM f1 RIGHT JOIN f2 USING (id) LEFT JOIN f3 USING (id) WHERE f1.id IS NULL"},
	{"2.6", false, "SELECT * FROM f1 FULL JOIN f2 USING (id) LEFT JOIN f3 USING (id) WHERE f2.id=3"},
	{"2.6", false, "SELECT r1.a, r2.a FROM t1 r1 RIGHT JOIN t2 r2 ON r1.a=r2.a"},
	{"2.6", false, "SELECT r1.a, r2.a FROM t1 r1 RIGHT JOIN t2 r2 ON r1.a=r2.a WHERE r1.b>0"},
	{"2.6", false, "SELECT r1.a, r2.a, r3.a FROM t1 r1 RIGHT JOIN t2 r2 ON r1.a=r2.a JOIN t3 r3 ON r3.a=r2.a"},
	{"2.6", false, "SELECT r1.a, r2.a, r3.a FROM t1 r1 RIGHT JOIN t2 r2 ON r1.a=r2.a RIGHT JOIN t3 r3 ON r3.a=r1.a"},
	{"2.6", false, "SELECT * FROM f1 RIGHT JOIN f2 USING (id) JOIN f3 USING (id)"},
	{"2.6", false, "SELECT id FROM f1 RIGHT JOIN f2 USING (id) WHERE id=3"},
	{"2.6", false, "SELECT * FROM f1 NATURAL RIGHT JOIN f2"},
	{"2.6", false, "SELECT * FROM f1 JOIN f2 USING (id) RIGHT JOIN f3 USING (id)"},
	{"2.6", false, "SELECT * FROM f1 LEFT JOIN f2 USING (id) RIGHT JOIN f3 USING (id) ORDER BY id"},
	{"2.6", false, "SELECT id, count(*) FROM f1 RIGHT JOIN f2 USING (id) GROUP BY id HAVING id > 1 ORDER BY id"},
	{"2.6", false, "SELECT id FROM f1 RIGHT JOIN f2 USING (id) FULL JOIN f3 USING (id)"},
	{"2.6", false, "SELECT * FROM f1 RIGHT JOIN f2 USING (id) RIGHT JOIN f3 USING (id) WHERE f1.id IS NULL"},
	{"2.6", false, "SELECT * FROM (SELECT * FROM f1 RIGHT JOIN f2 USING (id)) s WHERE id=3"},

	// A volatile clause is evaluated once for each pair, never as a key.
	{"2.7", false, "SELECT setval('sq', 1); SELECT count(*) FROM l1 x JOIN l1 y ON x.a = y.a + nextval('sq')*0; SELECT last_value FROM sq"},
	{"2.7", false, "SELECT setval('sq', 1); SELECT count(*) FROM l1 x LEFT JOIN l1 y ON x.a = y.a AND x.b = y.b + nextval('sq')*0; SELECT last_value FROM sq"},
	{"2.7", false, "SELECT setval('sq', 1); SELECT count(*) FROM l1 x FULL JOIN l1 y ON x.b = y.b + nextval('sq')*0 AND x.a = y.a; SELECT last_value FROM sq"},
	{"2.7", false, "SELECT setval('sq', 1); SELECT count(*) FROM l1 x WHERE x.a + nextval('sq')*0 IN (SELECT a FROM l1); SELECT last_value FROM sq"},
	{"2.7", false, "SELECT setval('sq', 1); SELECT count(*) FROM l1 x WHERE EXISTS (SELECT 1 FROM l1 y WHERE y.a = x.a + nextval('sq')*0); SELECT last_value FROM sq"},

	// ANY sublinks.
	{"2.8", false, "SELECT r1.a FROM t4 r1 WHERE 1 IN (SELECT coalesce(1, 1) FROM t2 r2 WHERE r2.d < r1.a)"},
	{"2.8", false, "SELECT r2.a FROM t2 r2 WHERE 1 IN (SELECT 1 FROM t2 r4 JOIN t1 r5 ON r4.b=r5.b WHERE r4.d <= r2.d)"},
	{"2.8", false, "SELECT count(*) FROM t2 r2 WHERE 1 IN (SELECT 1 FROM (SELECT r5.b AS q FROM t1 r5) r4 WHERE r2.b=coalesce(r4.q, 1))"},
	{"2.8", false, "SELECT r1.a FROM t1 r1 WHERE r1.a IN (SELECT r2.a FROM t2 r2 LEFT JOIN t3 r3 ON r2.a=r3.a WHERE r3.e=r1.b)"},
	{"2.8", false, "SELECT r1.a FROM t1 r1 WHERE r1.a NOT IN (SELECT r2.d FROM t2 r2 LEFT JOIN t3 r3 ON r2.a=r3.a WHERE r3.e=r1.b)"},

	// Panics while planning.
	{"2.9", false, "SELECT 1, k FROM (SELECT 3 AS p, 1 AS q, 1 AS k FROM (SELECT 1 AS p, r10.b AS k FROM t4 r9 JOIN t4 r10 ON r9.f<>r10.a) r8) r7 WHERE EXISTS (SELECT 1 FROM t1 r14 WHERE r14.a=r7.k)"},
	{"2.9", false, "SELECT 1, count(*) FROM t0 r1 LEFT JOIN (SELECT 1 AS p, r3.a AS k FROM t3 r3 WHERE 1 IN (SELECT 1 FROM t4 r4 JOIN t2 r5 ON r4.b=r5.a WHERE r4.a<r3.a)) r2 ON r1.b<r2.p GROUP BY 1"},
	{"2.9", false, "SELECT count(*) FROM t2 r1, LATERAL (SELECT 1 FROM (SELECT 1 AS p, 1 AS q, coalesce(r5.b, 5) AS k FROM t1 r5 WHERE 1 = ANY (SELECT 1 FROM t1 r6 JOIN t0 r7 ON r6.a=r7.a WHERE r6.a<r5.b)) r4) r2"},
	{"2.9", false, `select r1.d, r2.q from t2 r1, lateral (select distinct r3.b as p, r1.d as q, 1 as k from t0 r3 join (select r5.a as p, coalesce(r5.c, r5.a) as q, coalesce(r5.b, 5) as k from t1 r5 where r5.b = any (select r7.b from t1 r6 full join t0 r7 on r6.a = r7.a where r6.a < r5.b)) r4 on r3.b <> r4.q where coalesce(r3.a, r1.b) = 0) r2`},
	{"2.9", false, `select r2.q, r1.d, sum(r2.p), count(r6.b) from t2 r1 left join ((select r4.b as p, r3.d as q, coalesce(r3.d, 5) as k from t2 r3 left join t1 r4 on r3.a < r4.c and r3.d <= r4.b and coalesce(r4.c, r3.d) <> r3.b where 1 in (select coalesce(r5.a, r5.b) from t0 r5 where r5.a < r4.a)) r2 left join t2 r6 on r2.k = r6.a and (r2.q + 1) is distinct from coalesce(r2.q, r2.p)) on r1.d = r2.p where r6.a < (r1.d + 1) and (r1.a + 1) = r1.b group by 1,2`},
	{"2.9", false, `select r9.a, coalesce(r9.a, r9.b), r9.c, r3.p from t0 r1 join t1 r2 on r1.a <> r2.b full join ((select 3 as p, r4.b as q, 1 as k from t2 r4 full join t3 r5 on r4.d = r5.e where r4.a < r5.e and r5.a in (select r7.b from t2 r6 left join t0 r7 on r6.d = r7.b left join t4 r8 on r7.b < r8.f where r7.a < r5.a)) r3 left join t1 r9 on r3.p = r9.b) on r1.a = r3.q where ((r9.c = 1 or (coalesce(r1.b, r2.b) = r3.q or r3.p = coalesce(r2.a, r2.b))) or r1.b <> r3.k)`},
	{"2.9", false, `select r1.b, min(r2.p), max(r2.p) from t0 r1 left join (select (r3.a + 1) as p, r3.a as q, r3.a as k from t3 r3 where (r3.a in (select r6.d from t4 r4 full join t2 r5 on r4.b = r5.a left join t2 r6 on r4.f = r6.d where r4.a < r3.a) and r3.e = r3.a)) r2 on r1.b < r2.p where exists (select 1 from t4 r7 join t2 r8 on r7.f = r8.b left join t0 r9 on r8.a = r9.a and r9.a < r8.b where (r2.p < (select max(r10.b) from t2 r10 where r10.b < r1.a) and (r2.p + 1) <> r7.b) and r8.d < r1.a) group by 1`},
	{"2.9", false, `select distinct r2.k from t3 r1 cross join lateral (select r3.p as p, 1 as q, r3.p as k from (select coalesce(r4.p, r4.p) as p, r4.p as q, coalesce(r4.q, 5) as k from (select distinct r5.a as p, r5.a as q, 1 as k from t3 r5 where r5.a = r5.e) r4 where r4.p in (select r8.e from t4 r6 join (t2 r7 right join t3 r8 on r7.b = r8.e) on r6.f = r8.a and (coalesce(r7.a, r7.d) is null and (r8.e + 1) is not null) where r8.e < r4.q)) r3) r2 where r2.p is not null and r1.a = r2.k and exists (select 1 from t3 r9 where r9.e = r1.e)`},
	{"2.9", false, `select r2.a, r2.a, max(r3.q) from t5 r1 join t0 r2 on r1.c < r2.b cross join lateral (select distinct r4.p as p, r4.k as q, r4.q as k from (select r5.p as p, r5.k as q, 1 as k from (select r7.a as p, r6.b as q, 1 as k from t2 r6 left join t3 r7 on r6.b = r7.e where r6.d < r6.b and coalesce(r7.e, r7.a) = r7.a) r5 where r5.k = r5.p and (r5.k = r5.q or r5.p = 3)) r4 where (select count(distinct r8.a) from t2 r8 where r8.a = r4.q) = r1.c) r3 where r2.a <> all (select r9.a from t4 r9 left join t2 r10 on r9.f < r10.d and r10.a < r10.a) group by 1,2`},

	// The value map of a scalar sublink.
	{"2.10", false, "SELECT o.a, (SELECT o.b FROM l1 m WHERE m.a=o.a) FROM l1 o"},
	{"2.10", false, "SELECT o.a, (SELECT m.y FROM dd m WHERE m.x=o.a) FROM l1 o"},
	{"2.10", false, "SELECT o.a, (SELECT m.y FROM dd m WHERE m.x=o.a) FROM l1 o WHERE o.a>1"},
	{"2.10", false, "SELECT o.a, (SELECT 10/m.x FROM zz m WHERE m.x=o.a) FROM l1 o"},
	{"2.10", false, "SELECT o.a, (SELECT m.y+o.b FROM dd m WHERE m.x=o.a AND m.y>10) FROM l1 o"},

	{"2.10", false, "SELECT o.a, (SELECT m.y FROM dd m WHERE m.x=o.a+1) FROM l1 o"},
	{"2.10", false, "SELECT o.a, (SELECT m.b FROM l1 m WHERE m.a=o.a) FROM l1 o"},
	{"2.10", false, "SELECT o.a, (SELECT m.b FROM t1 m WHERE m.b=o.b) FROM t1 o WHERE o.b=2 OR o.b IS NULL"},
	// An output that nobody reads is not computed.
	{"2.10", false, "SELECT q1 FROM (WITH t_cte AS (SELECT * FROM dd t) SELECT x AS q1, (SELECT y FROM t_cte WHERE t_cte.x = i8.x) AS t_sub FROM dd i8) ss"},
	{"2.10", false, "SELECT q1 FROM (WITH t_cte AS (SELECT * FROM dd t) SELECT x AS q1, (SELECT y FROM t_cte WHERE t_cte.x = i8.x) AS t_sub FROM dd i8) ss WHERE t_sub IS NULL"},
	{"2.10", false, "SELECT ss FROM (SELECT x AS q1, (SELECT y FROM dd t WHERE t.x = i8.x) AS t_sub FROM dd i8 OFFSET 0) ss"},
	{"2.10", false, "SELECT ss.q1 FROM (SELECT x AS q1, (SELECT y FROM dd t WHERE t.x = i8.x) AS t_sub FROM dd i8 OFFSET 0) ss"},
	{"2.10", false, "SELECT q1 FROM (SELECT x AS q1, (SELECT y FROM dd t WHERE t.x = i8.x) AS t_sub FROM dd i8 OFFSET 0) ss ORDER BY t_sub"},
	{"2.10", false, "SELECT q1, (SELECT ss.t_sub) FROM (SELECT x AS q1, (SELECT y FROM dd t WHERE t.x = i8.x AND y > 10) AS t_sub FROM dd i8 OFFSET 0) ss"},
	{"2.10", false, "SELECT t.c1 FROM (SELECT x, (SELECT y FROM dd t WHERE t.x = i8.x) FROM dd i8 OFFSET 0) t(c1, c2)"},
	{"2.10", false, "SELECT t.c2 FROM (SELECT x, (SELECT y FROM dd t WHERE t.x = i8.x AND y > 10) FROM dd i8 OFFSET 0) t(c1, c2)"},
	{"2.10", false, "SELECT q1 FROM (SELECT x AS q1, (SELECT y FROM dd t WHERE t.x = i8.x) AS t_sub FROM dd i8) ss"},
	{"2.10", false, "SELECT count(*) FROM (SELECT x AS q1, (SELECT y FROM dd t WHERE t.x = i8.x) AS t_sub FROM dd i8 LIMIT 5) ss"},
	{"2.10", false, "SELECT count(ss) FROM (SELECT x AS q1, (SELECT y FROM dd t WHERE t.x = i8.x) AS t_sub FROM dd i8 LIMIT 5) ss"},
	{"2.10", false, "SELECT q1 FROM (SELECT x AS q1, (SELECT y FROM dd t WHERE t.x = i8.x) AS t_sub FROM dd i8 OFFSET 0) ss JOIN (SELECT 1 AS t_sub) z USING (t_sub)"},
	{"2.10", false, "SELECT q1 FROM (SELECT x AS q1, (SELECT y FROM dd t WHERE t.x = i8.x) AS t_sub FROM dd i8 OFFSET 0) ss NATURAL JOIN (SELECT 1 AS t_sub) z"},
	{"2.10", false, "WITH s AS (SELECT x AS q1, (SELECT y FROM dd t WHERE t.x = i8.x) AS t_sub FROM dd i8) SELECT q1 FROM s"},
	{"2.10", false, "WITH s AS (SELECT x AS q1, (SELECT y FROM dd t WHERE t.x = i8.x) AS t_sub FROM dd i8 OFFSET 0) SELECT q1 FROM s"},
	{"2.10", false, "WITH s AS (SELECT x AS q1, (SELECT y FROM dd t WHERE t.x = i8.x) AS t_sub FROM dd i8 OFFSET 0) SELECT s.q1 FROM s, s s2"},
	{"2.10", false, "WITH s AS MATERIALIZED (SELECT x AS q1, (SELECT y FROM dd t WHERE t.x = i8.x) AS t_sub FROM dd i8 OFFSET 0) SELECT s.q1 FROM s"},
	{"2.10", false, "SELECT q1 FROM usv"},
	{"2.10", false, "SELECT q1, t_sub FROM usv"},
	{"2.10", false, "SELECT q1 FROM (SELECT x AS q1, (SELECT nextval('sq') FROM dd t WHERE t.x = i8.x) AS t_sub FROM dd i8 OFFSET 0) ss"},
	{"2.10", false, "SELECT q1 FROM (SELECT x AS q1, (SELECT y FROM dd t WHERE t.x = i8.x) AS t_sub FROM dd i8 ORDER BY 2) ss"},
	{"2.10", false, "BEGIN; UPDATE zz SET x = zz.x FROM (SELECT x AS q1, (SELECT y FROM dd t WHERE t.x = i8.x) AS t_sub FROM dd i8 OFFSET 0) ss WHERE q1 = zz.x RETURNING q1; ROLLBACK"},
	{"2.10", false, "SELECT q1 FROM (SELECT x AS q1, (SELECT y FROM dd t) AS t_sub FROM dd i8 OFFSET 0) ss"},
	{"2.10", false, "SELECT q1 FROM (SELECT x AS q1, (SELECT y FROM dd t WHERE t.x = i8.x) AS t_sub FROM dd i8 OFFSET 0) ss, zz WHERE q1 = zz.x FOR UPDATE OF zz"},
	// A sublink in a join condition that reads the join's row.
	{"2.1", false, "select r1.a, r1.b, r2.a, r2.b from t2 r1 join t1 r2 on r1.a=r2.a where r1.b+r2.b in (select x+1 from zz where x=r2.b)"},
	{"2.1", false, "select r1.a, r1.b, r2.a, r2.b, r3.a from t2 r1 join t1 r2 on r1.a=r2.a join t3 r3 on r3.a=r1.b where r1.b+r2.b in (select x+1 from zz where x=r3.a)"},
	{"2.1", false, "select r1.a, r1.b, r2.a, r2.b, r3.a from t2 r1 join t1 r2 on r1.a=r2.a join t3 r3 on r3.a=r1.b where r1.b=r2.b or exists (select x+1 from zz where x=r3.a and x < r2.b)"},
	{"2.1", false, "select r1.a, r3.a, r2.b from t1 r1 left join (t2 r2 join t3 r3 on r3.a=r2.b) on r1.a=r2.a and r1.b >= (select x from zz where x=r3.a)"},
	{"2.1", false, "select r1.a, r2.a, r3.a from t1 r1 left join t2 r2 on r1.a=r2.a and exists (select 1 from zz where x=r2.b and x>=r1.b) left join t3 r3 on r3.a=r2.b and r3.a in (select x from zz where x=r1.a)"},
	{"2.1", false, "select r1.a, r2.a, r2.b from t2 r1 right join t1 r2 on r1.a=r2.a and r1.b in (select x from zz where x=r2.b)"},
	{"2.1", false, "select r1.a, r2.a, r2.b from t2 r1 full join t1 r2 on r1.a=r2.a and r1.b in (select x from zz where x=r2.b)"},
	{"2.1", false, "select q.a, r2.a, r2.b from (select a, b as z from t2 where b>0) q left join t1 r2 on q.a=r2.a and q.z in (select x from zz where x=r2.b)"},
	{"2.1", false, "select q.a, q.y, r2.a, r2.b from (select a, 42 as y from t2 where b>0) q left join t1 r2 on q.a=r2.a and r2.b in (select x from zz where q.y=42)"},
	{"2.1", false, "select r1.a, r2.a from t1 r1 left join t2 r2 on r1.a=r2.a and r1.b = any (select x from zz where x=r2.b) where exists (select 1 from t3 where t3.a=r1.a)"},
	{"2.1", false, "select r1.a, r2.a from t1 r1 left join t2 r2 on r1.a=r2.a and r1.b = (select max(x) from zz where x<=r2.b and x <= (select r1.b))"},
	{"2.1", false, "select r1.a, r2.a, r2.b, 1 from t1 r1 left join t2 r2 on r1.a=r2.a and r2.b = any (array(select x from zz where x<=r1.b order by 1))"},
	{"2.1", false, "select o.x, (select count(*) from t1 r1 left join t2 r2 on r1.a=r2.a and r1.b in (select x from zz where x=r2.b or x=o.x)) from zz o"},
	{"2.1", false, "select r3.e from (select r2.d as g, count(r2.a) as n, max(r2.a) as m from t2 r2 group by 1) r1 left join t3 r3 on r1.m = r3.e and r1.n in (select r4.a from t0 r4 where r4.b = r3.a and r4.a = r3.e)"},
	{"2.1", false, "select r1.g, r3.e from (select r2.d as g, count(r2.a) as n, max(r2.a) as m from t2 r2 group by 1) r1 left join t3 r3 on r1.m = r3.e and coalesce(r1.n, r1.m) in (select r4.a from t0 r4 where r4.b = r3.a and r4.a = r3.e)"},
	{"2.1", false, "select r1.n, r3.e from (select r2.d as g, count(r2.a) as n, max(r2.a) as m from t2 r2 group by 1) r1 left join t3 r3 on r1.m = r3.e and r1.n in (select r4.a from t0 r4 where r4.b = r3.a)"},
	{"2.1", false, "select r1.n, r3.a, r3.e from (select r2.d as g, count(r2.a) as n, max(r2.a) as m from t2 r2 group by 1) r1 left join t3 r3 on r1.n <= r3.e and r1.n in (select r4.a+1-r3.a from t0 r4 where r4.a = r3.a)"},
	{"2.1", false, "select r1.n, r3.a from (select r2.d as g, count(r2.a) as n, max(r2.a) as m from t2 r2 group by 1) r1 left join t3 r3 on r1.m = r3.a and (select r3.a*100+r3.e) > 0"},
	{"2.1", false, "select r1.n, r3.a from (select r2.d as g, count(r2.a) as n, max(r2.a) as m from t2 r2 group by 1) r1 left join t3 r3 on r1.m = r3.a and (select r3.a) = 1"},
	{"2.1", false, "select r1.n, r3.a from (select r2.d as g, count(r2.a) as n, max(r2.a) as m from t2 r2 group by 1) r1 left join t3 r3 on r1.m = r3.a and r1.n in (select r3.a from t0 r4 where r4.b = r3.a)"},
	{"2.1", false, "select r1.n, r1.m, r3.e from (select r2.d as g, count(r2.a) as n, max(r2.a) as m from t2 r2 group by 1) r1 left join t3 r3 on r1.m = r3.e and r1.n + 2 = (select r3.a from zz r4 limit 1)"},
	{"2.1", false, "select r1.n, r1.m, r3.e from (select r2.d as g, count(r2.a) as n, max(r2.a) as m from t2 r2 group by 1) r1 left join t3 r3 on r1.m = r3.e and r1.n + 2 in (select r3.a from zz r4)"},
	{"2.1", false, "select r1.n, r1.m, r3.e from (select r2.d as g, count(r2.a) as n, max(r2.a) as m from t2 r2 group by 1) r1 left join t3 r3 on r1.m = r3.e and r1.n in (select r4.x from zz r4 where r4.x = r3.a)"},
	{"2.1", false, "select r1.n, r1.m, r3.e from (select r2.d as g, count(r2.a) as n, max(r2.a) as m from t2 r2 group by 1) r1 left join t3 r3 on r1.m = r3.e and r1.n in (select r4.x from zz r4 where r4.x = r3.e)"},
	{"2.1", false, "select r1.n, r1.m, r3.e from (select r2.d as g, count(r2.a) as n, max(r2.a) as m from t2 r2 group by 1) r1 left join t3 r3 on r1.m = r3.e and r1.n > 0 and exists (select 1 from zz r4 where r4.x = r3.e and r4.x = r1.m)"},
	{"2.1", false, "select r1.g, r1.n, r1.m, r3.e from (select r2.d as g, count(r2.a) as n, max(r2.a) as m from t2 r2 group by 1) r1 left join t3 r3 on r1.m = r3.e and r1.n + 1 in (select r4.x from zz r4 where r4.x = r3.e)"},
	{"2.1", false, "select r1.a, r2.a, r2.b from t1 r1 left join t2 r2 on r1.a=r2.a and r2.b = any (array(select x from zz where x<=r1.b))"},
	{"2.1", false, "select r1.a, r2.a, r2.b, array(select x from zz where x<=r1.b order by 1) from t1 r1 left join t2 r2 on r1.a=r2.a"},
	{"2.1", false, "select r1.a, r2.a, r2.b from t1 r1 left join t2 r2 on r1.a=r2.a and array[r2.b] <@ (array(select x from zz where x<=r1.b))"},
	{"2.1", false, "select r1.a, r2.a, r2.b from t1 r1 left join t2 r2 on r1.a=r2.a and exists (select 1 from zz where x=r2.b and x>1)"},
	{"2.1", false, "select r1.a, r2.a, r2.b from t1 r1 left join t2 r2 on r1.a=r2.a and r2.a = (select max(x) from zz where x<=r2.b)"},
	{"2.1", false, "select r1.a, r2.a, r2.b from t1 r1 left join t2 r2 on r1.a=r2.a and r1.a = (select max(x) from zz where x<=r1.b)"},
	{"2.1", false, "select r1.a, r2.a, r2.b from t1 r1 left join t2 r2 on r1.a=r2.a and exists (select 1 from zz where x=r1.b)"},
	{"2.1", false, "select r1.a, r2.a, r3.a from t1 r1 left join t2 r2 left join t3 r3 on r3.a=r2.b and r3.e in (select x from zz where x>=r2.a) on r1.a=r2.a and r1.b in (select x from zz where x<=r3.e)"},
	{"2.1", false, "select r1.a, r2.a, r2.b from t1 r1 left join t2 r2 on r1.a=r2.a and (r2.b,r1.b) in (select x, x from zz where x=r2.b)"},
	{"2.1", false, "select r1.a, r2.a, r2.b from t1 r1 left join t2 r2 on r1.a=r2.a and (r2.b,r1.b) = (select max(x), min(x) from zz where x=r2.b)"},
	// A sublink that is not pulled up is evaluated at the join or scan that has its columns.
	{"2.1", false, "select r1.a from t2 r1 join t1 r2 on r1.a=r2.a join t3 r3 on r3.a=r1.b where r1.b=r2.b or exists (select 1 from t0 where t0.a=r3.a and t0.b < r2.b)"},
	{"2.1", false, "select r1.a from t2 r1 join t1 r2 on r1.a=r2.a join t3 r3 on r3.a=r1.b where r1.b+r2.b in (select a from t0 where t0.b=r3.a) or r1.b=2"},
	{"2.1", false, "select r1.a from t2 r1 join t1 r2 on r1.a=r2.a where r1.b=1 or exists (select 1 from t0 where t0.a<r1.a)"},
	{"2.1", false, "select r1.a from (select a+1 as a,b from t2 where d>0) r1 join t1 r2 on r1.a=r2.a where r1.b < (select max(b) from t0 where t0.a=r2.b and t0.b<r1.b)"},
	{"2.1", false, "select r1.a from t1 r1 left join (select a+1 as a,b from t2 where d>0) r2 on r1.a=r2.a and r1.b < (select max(b) from t0 where t0.a=r2.b)"},
	{"2.1", false, "select r1.a from t2 r1 join t1 r2 on r1.a=r2.a where r1.b = any (array(select b from t0 where t0.a=r2.b))"},
	{"2.1", false, "select r1.a from t2 r1 join t1 r2 on r1.a=r2.a where (r1.b,r2.b) not in (select a,b from t0 where t0.a=r2.b)"},
	{"2.1", false, "select r1.a from t2 r1 join t1 r2 on r1.a=r2.a where (r1.b,r2.b) = (select a,b from t0 where t0.a=r2.b)"},
	{"2.1", false, "select r1.a from t2 r1 join t1 r2 on r1.a=r2.a where r1.b not in (select a from t0 where t0.b=r2.b)"},
	{"2.1", false, "select r1.a from t2 r1 left join t1 r2 on r1.a=r2.a where r1.b not in (select a from t0 where t0.b=r1.d)"},
	{"2.1", false, "select o.a, (select count(*) from t2 r1 join t1 r2 on r1.a=r2.a where r1.b not in (select a from t0 where t0.b=r2.b+o.a)) from t3 o"},
	{"2.1", false, "select o.a, (select count(*) from t2 r1 left join t1 r2 on r1.a=r2.a and r1.b not in (select a from t0 where t0.b=r2.b+o.a)) from t3 o"},
	{"2.1", false, "select r1.a from t2 r1 join t1 r2 on r1.a=r2.a where r1.b not in (select a from t0 where t0.b=r2.b) and exists (select 1 from t3 where t3.a=r1.a)"},
	{"2.1", false, "select r1.a from t2 r1 left join t1 r2 on r1.a=r2.a and r1.b not in (select a from t0 where t0.b=r2.b) where exists (select 1 from t3 where t3.e=r1.a)"},
	{"2.1", false, "select r1.a, sum((select max(b) from t0 where t0.a=r2.b)) from t2 r1 join t1 r2 on r1.a=r2.a group by r1.a having r1.a > (select count(*) from t0 where t0.a=r1.a)"},
	{"2.1", false, "with q as materialized (select a, b+1 as b from t2) select r1.a from q r1 join t1 r2 on r1.a=r2.a where r1.b not in (select a from t0 where t0.b=r2.b)"},
	{"2.1", false, "select r1.a from t2 r1 left join (t1 r2 join t3 r3 on r3.a=r2.a and r3.e not in (select a from t0 where t0.b=r2.b)) on r1.a=r2.a"},
	{"2.1", false, "select r1.a from t2 r1 join t1 r2 on r1.a=r2.a where exists (select count(*) from t0 where t0.b=r2.b having count(*) = 0)"},
	{"2.1", false, "RESET ALL; SET enable_mergejoin=off; EXPLAIN (COSTS OFF) select r1.a from t2 r1 join t1 r2 on r1.a=r2.a join t3 r3 on r3.a=r1.b where r1.b+r2.b in (select a from t0 where t0.b=r3.a) or r1.b=2"},
	{"2.1", false, "RESET ALL; SET enable_mergejoin=off; EXPLAIN (COSTS OFF) select r1.a from t2 r1 join t1 r2 on r1.a=r2.a where r1.b=1 or exists (select 1 from t0 where t0.a<r1.a)"},
	{"2.1", false, "RESET ALL; SET enable_mergejoin=off; EXPLAIN (COSTS OFF) select r1.a from t2 r1 join t1 r2 on r1.a=r2.a where r1.b = any (array(select b from t0 where t0.a=r2.b))"},
	{"2.1", false, "RESET ALL; SET enable_mergejoin=off; EXPLAIN (COSTS OFF) select r1.a from t2 r1 join t1 r2 on r1.a=r2.a where (r1.b,r2.b) not in (select a,b from t0 where t0.a=r2.b)"},
	{"2.1", false, "RESET ALL; SET enable_mergejoin=off; EXPLAIN (COSTS OFF) select r1.a from t2 r1 join t1 r2 on r1.a=r2.a where r1.b not in (select a from t0 where t0.b=r2.b)"},
	{"2.1", false, "RESET ALL; SET enable_mergejoin=off; EXPLAIN (COSTS OFF) select o.a, (select count(*) from t2 r1 join t1 r2 on r1.a=r2.a where r1.b not in (select a from t0 where t0.b=r2.b+o.a)) from t3 o"},
	{"2.1", false, "RESET ALL; SET enable_mergejoin=off; EXPLAIN (COSTS OFF) select r1.a from t2 r1 join t1 r2 on r1.a=r2.a where r1.b not in (select a from t0 where t0.b=r2.b) and exists (select 1 from t3 where t3.a=r1.a)"},
	{"2.1", false, "RESET ALL; SET enable_mergejoin=off; EXPLAIN (COSTS OFF) with q as materialized (select a, b+1 as b from t2) select r1.a from q r1 join t1 r2 on r1.a=r2.a where r1.b not in (select a from t0 where t0.b=r2.b)"},
	{"2.1", false, "select r1.d, r2.a from t2 r1 left join t3 r2 on r1.b <> r2.a where exists (select 1 from t1 r3 where r3.a=r1.a and not exists (select 1 from t1 r4 left join t1 r5 on r4.a=r5.b where r4.b=r2.e))"},
	{"2.1", false, "select r1.a, r2.a from t3 r1 left join t3 r2 on r1.e < r2.a and 0 <> all (select r7.b from t1 r7 left join t1 r8 on r7.a <> r8.c where r1.e <= r7.a and r8.b < r2.a) left join t2 r3 on r1.e <> r3.a where exists (select 1 from t1 r4 where r4.c < r3.b and r4.a = r1.a)"},

	// Joins in parentheses on the right.
	{"3", false, "SELECT b.x FROM a LEFT JOIN (b JOIN c USING (x)) ON a.x=b.x"},
	{"3", false, "SELECT a.x, b.*, c.* FROM a LEFT JOIN (b JOIN c USING (x)) ON a.x=c.x"},
	{"3", false, "SELECT r2.b FROM t2 r1 JOIN (t2 r2 JOIN t3 r3 ON true) ON true WHERE r2.b<3"},
	{"3", false, "SELECT r1.a FROM t4 r1 WHERE EXISTS (SELECT 1 FROM t4 r2 RIGHT JOIN (t3 r3 JOIN t3 r4 ON r3.e=r4.e AND r3.a<r1.b) ON r2.a<r4.e)"},
	{"3", false, "SELECT x, u.x FROM b JOIN c USING (x) AS u"},

	// System columns of a missing row.
	{"4", false, "SELECT a.x, b.tableoid::regclass FROM a LEFT JOIN b ON false"},
	{"4", false, "SELECT a.x, b.tableoid::regclass, a.tableoid::regclass FROM a LEFT JOIN b ON a.x=b.x"},
	{"4", false, "SELECT a.tableoid::regclass, c.tableoid::regclass, c.w FROM (SELECT * FROM a WHERE x>2) q RIGHT JOIN c ON q.x=c.x LEFT JOIN a ON a.x=c.w+1"},
	{"4", false, "SELECT f1.tableoid::regclass, f2.tableoid::regclass FROM f1 FULL JOIN f2 ON f1.id=f2.id"},
	{"4", false, "SELECT a.x FROM a LEFT JOIN b ON a.x=b.x WHERE b.tableoid IS NULL"},
	{"4", false, "SELECT count(b.tableoid), count(*) FROM a LEFT JOIN b ON a.x=b.x"},
	{"4", false, "SELECT b.tableoid::regclass, count(*) FROM a LEFT JOIN b ON a.x=b.x GROUP BY b.tableoid"},
	{"4", false, "SELECT f1.id, f2.tableoid::regclass, f3.tableoid::regclass FROM f1 LEFT JOIN (f2 JOIN f3 ON f2.id=f3.id) ON f1.id=f2.id"},
	{"4", false, "SELECT f1.id, (SELECT f2.tableoid::regclass) FROM f1 LEFT JOIN f2 ON f1.id=f2.id"},
	{"4", false, "SELECT f1.id, q.t::regclass FROM f1 LEFT JOIN (SELECT id, tableoid AS t FROM f2) q ON f1.id=q.id"},
	{"4", false, "SELECT f1.id, f2.tableoid::regclass, f2.ctid FROM f1 LEFT JOIN f2 ON f1.id=f2.id"},
	{"4", false, "SELECT f1.id, f2.tableoid::regclass FROM f1 LEFT JOIN f2 ON f1.id=f2.id WHERE f2.id IS NULL"},
	{"4", false, "SELECT f1.tableoid::regclass, f2.tableoid::regclass FROM f1 RIGHT JOIN f2 USING (id)"},
	{"4", false, "SELECT f1.id, f2.tableoid::regclass, f3.tableoid::regclass FROM f1 LEFT JOIN (f2 LEFT JOIN f3 ON f2.id=f3.id) ON f1.id=f2.id"},
	{"4", false, "SELECT f1.id, x.tableoid::regclass FROM f1 LEFT JOIN f2 x ON f1.id=x.id AND x.tableoid='f2'::regclass"},
	{"4", false, "SELECT f1.id FROM f1 WHERE EXISTS (SELECT 1 FROM f2 LEFT JOIN f3 ON f2.id=f3.id WHERE f2.id=f1.id AND f3.tableoid IS NULL)"},
	{"4", false, "SELECT f2.tableoid::regclass, count(f1.tableoid) FROM f1 FULL JOIN f2 ON f1.id=f2.id GROUP BY f2.tableoid ORDER BY 2"},
	{"4", false, "SELECT * FROM (SELECT f1.id, f2.tableoid AS t FROM f1 LEFT JOIN f2 ON f1.id=f2.id) q, f3 WHERE q.t IS NULL"},
	{"4", false, "SELECT q.tableoid FROM (SELECT 1 AS a) q"},
	{"4", false, "SELECT tableoid::regclass FROM f1, (SELECT 1 AS a) q"},
	{"4", false, "SELECT c.relname, a.tableoid::regclass FROM pg_class c LEFT JOIN pg_attrdef a ON a.adrelid=c.oid WHERE c.relname='pg_proc'"},
	{"4", false, "SELECT f1.id, f2.tableoid::regclass FROM f1 LEFT JOIN f2 ON f1.id=f2.id FOR UPDATE OF f1"},
	{"4", false, "SELECT f1.id, pt.tableoid::regclass FROM f1 LEFT JOIN pt ON f1.id=pt.id"},
	{"4", false, "SELECT f1.id, pt2.tableoid::regclass FROM f1 LEFT JOIN pt2 ON f1.id=pt2.id"},
	{"4", false, "BEGIN; UPDATE f1 SET v=f1.v FROM f2 LEFT JOIN f3 ON f2.id=f3.id WHERE f1.id=f2.id RETURNING f1.id, f2.tableoid::regclass, f3.tableoid::regclass; ROLLBACK"},
	// The tableoid of a partitioned table's rows is a column between those of
	// the tables in FROM.
	{"4", false, "BEGIN; UPDATE f1 SET v=f1.v FROM pt2, f3 WHERE f1.id=pt2.id RETURNING f1.id, pt2.id, f3.id, f3.k, pt2.tableoid::regclass; ROLLBACK"},
	{"4", false, "BEGIN; DELETE FROM f1 USING pt2, f3 WHERE f1.id=pt2.id RETURNING f1.id, pt2.id, f3.id, f3.k, pt2.tableoid::regclass; ROLLBACK"},

	// The level of an aggregate.
	// Column aliases of a CTE reference.
	{"3", false, "WITH s AS MATERIALIZED (SELECT x,y FROM a) SELECT p,q FROM s u(p,q)"},
	{"3", false, "WITH s AS (SELECT x,y FROM a) SELECT u.p, u.y, v.r FROM s u(p) JOIN s v(r,t) ON u.p=v.r"},
	{"3", false, "WITH s AS MATERIALIZED (SELECT x,y FROM a) SELECT x FROM s u(p)"},
	{"3", false, "WITH s AS MATERIALIZED (SELECT x,y FROM a) SELECT * FROM s u(p,q,r)"},
	{"3", false, "WITH s AS MATERIALIZED (SELECT x,y FROM a) SELECT p, (SELECT max(q.k) FROM s q(k) WHERE q.k<=u.p) FROM s u(p)"},
	{"3", false, "WITH s AS MATERIALIZED (SELECT x,y FROM a) SELECT p FROM s u(p) JOIN a USING (y)"},
	{"3", false, "WITH RECURSIVE s(n) AS (SELECT 1 UNION ALL SELECT k+1 FROM s r(k) WHERE k<3) SELECT m FROM s t(m)"},

	// A row or LIKE before ANY and ALL (SELECT ...).
	{"4", false, "SELECT q.v FROM (VALUES ('abc'),('bcd'),(NULL)) q(v) WHERE q.v LIKE ANY (SELECT p FROM (VALUES ('a%'),(NULL)) s(p))"},
	{"4", false, "SELECT q.v, q.v NOT LIKE SOME (SELECT p FROM (VALUES ('a%'),('b%')) s(p)), q.v ILIKE ALL (SELECT p FROM (VALUES ('A%'),('%c')) s(p)), q.v NOT ILIKE ALL (SELECT p FROM (VALUES ('B%')) s(p)) FROM (VALUES ('abc'),('bcd'),(NULL)) q(v)"},
	{"4", false, "SELECT (1,2) LIKE ANY (SELECT 1,2)"},
	{"4", false, "SELECT ('a','b') LIKE ANY (SELECT 'a','b')"},
	{"4", false, "SELECT ('a','b') LIKE ANY (SELECT 'a')"},
	{"4", false, "SELECT 'a' LIKE ANY (SELECT 'a','b')"},
	{"4", false, "SELECT 1 IN (SELECT 1,2)"},
	{"4", false, "SELECT ROW(1,2) IN (SELECT 1,2), ROW(1,2) = ANY (SELECT 1,3), ROW(1) IN (SELECT 1)"},
	{"4", false, "SELECT (max(x),1) IN (SELECT 3,1), (max(x),1) IN (VALUES (3,1)), (max(x),2) FROM a"},
	{"4", false, "SELECT x FROM a GROUP BY x HAVING (x,count(*)) IN (SELECT 2,1)"},

	// Volatile functions other than random() and nextval().
	{"4", false, "SELECT set_config('x.c','0',false); SELECT q.k, (SELECT set_config('x.c',(current_setting('x.c')::int+1)::text,false) WHERE q.k=q.k) FROM (VALUES (1),(1),(2)) q(k)"},
	{"4", false, "SELECT set_config('x.c','0',false); SELECT x FROM dd GROUP BY x HAVING set_config('x.c',(current_setting('x.c')::int+1)::text,false)<>'' AND x>0; SELECT current_setting('x.c')"},
	{"4", false, "RESET ALL; EXPLAIN (COSTS OFF) SELECT string_agg(k,',' ORDER BY set_config('x.c',k,false)) FROM (VALUES ('a'),('b')) q(k)"},

	// The system views have no system columns, the catalogs have.
	{"4", false, "SELECT tableoid FROM pg_stat_activity"},
	{"4", false, "SELECT s.ctid FROM pg_stats s"},
	{"4", false, "SELECT pg_roles.xmin FROM pg_roles"},
	{"4", false, "SELECT DISTINCT tableoid::regclass FROM pg_class"},
	{"4", false, "SELECT DISTINCT c.tableoid::regclass FROM pg_type c"},

	// The merged column of USING and NATURAL.
	{"3", false, "SELECT a, t1.a, t2.a, t1.b, d FROM t1 FULL JOIN t2 USING (a)"},
	{"3", false, "SELECT * FROM t1 FULL JOIN t2 USING (a)"},
	{"3", false, "SELECT t1.*, t2.* FROM t1 FULL JOIN t2 USING (a)"},
	{"3", false, "SELECT t1 FROM t1 FULL JOIN t2 USING (a)"},
	{"3", false, "SELECT count(t1.a), count(a) FROM t1 FULL JOIN t2 USING (a)"},
	{"3", false, "SELECT a, t1.a, t2.a, t3.a FROM t1 FULL JOIN t2 USING (a) FULL JOIN t3 USING (a)"},
	{"3", false, "SELECT a, t1.a, t2.a, t3.a FROM t1 FULL JOIN t2 USING (a) LEFT JOIN t3 USING (a)"},
	{"3", false, "SELECT a, t1.a, t2.a, t3.a FROM t1 FULL JOIN t2 USING (a) RIGHT JOIN t3 USING (a)"},
	{"3", false, "SELECT a, t1.a, t2.a, t3.a FROM t1 FULL JOIN t2 USING (a) JOIN t3 USING (a)"},
	{"3", false, "SELECT a, t1.a, t2.a, t3.a FROM t3 LEFT JOIN t1 USING (a) FULL JOIN t2 USING (a)"},
	{"3", false, "SELECT a, b, t1.b, t2.b, c, d FROM t1 NATURAL FULL JOIN t2"},
	{"3", false, "SELECT a, count(*), count(t1.a) FROM t1 FULL JOIN t2 USING (a) GROUP BY a"},
	{"3", false, "SELECT t1.a FROM t1 FULL JOIN t2 USING (a) GROUP BY a"},
	{"3", false, "SELECT a FROM t1 FULL JOIN t2 USING (a) GROUP BY t1.a"},
	{"3", false, "SELECT a FROM t1 FULL JOIN t2 USING (a) GROUP BY t1.a, t2.a"},
	{"3", false, "SELECT a, (SELECT e FROM t3 WHERE t3.a=t1.a), (SELECT e FROM t3 WHERE t3.a=t2.a) FROM t1 FULL JOIN t2 USING (a)"},
	{"3", false, "SELECT a, t1.a FROM t1 FULL JOIN t2 USING (a) WHERE a>2"},
	{"3", false, "SELECT a FROM t1 FULL JOIN t2 USING (a) WHERE t1.a IS NULL"},
	{"3", false, "SELECT a, d FROM t1 NATURAL JOIN t2 ORDER BY a"},
	{"3", false, "SELECT a, t1.a FROM t1 NATURAL LEFT JOIN t3"},
	{"3", false, "SELECT a, t1.a FROM t1 NATURAL RIGHT JOIN t3"},

	// A nested loop over a hash join over a filter that reads ahead lost rows.
	{"2.9", false, "select count(*) from t3 r2 right join (t3 r4 join (select q from (select coalesce(b,7) as q from t2 offset 0) v where q <> 1) r5 on r4.e = r5.q) on true"},
	// Columns that a view, or an alias list on a UNION ALL, gives other names.
	{"2.9", false, "select 1 from t0 r1 where r1.a in (select w from vd)"},
	{"2.9", false, "select x from zz where x in (select n from vr)"},
	{"2.9", false, "select x from zz where exists (select 1 from vr where n > x)"},
	{"2.9", false, "select r8.a from t4 r8 full join (select a,b from t1 union all select a, e from t3) r9(y,c) on r8.f = r9.c, zz where r8.a = zz.x"},
	{"2.9", false, "select x from zz where exists (select 1 from t4 r8 left join (select a,b from t1 union all select a, e from t3) r9(b,a) on r8.f = r9.a where r8.a = x)"},
	// Conditions of a pulled-up subquery above its joins, and the row of a subquery
	// in a sublink.
	{"2.9", false, "select 0, 1, count(*) from (select 1 as p, r2.d as q from t2 r2 where exists (select 1 from t3 r3(c) full join t0 r4 on r3.c = r4.a where r2.b is distinct from r3.c and r3.e = r2.b)) r1 group by 1,2"},
	{"2.9", false, "select count(*) from (select 1 from vb r2 where exists (select 1 from t3 r3(c) full join t0 r4 on r3.c = r4.b where r2.w is distinct from r3.c and r3.e = r2.w)) r1"},
	{"2.9", false, "select 1 from t4 r1 join t4 r2 on true join t0 r3 on true where not exists (select 1 from (select 1 as p, 1 as k from (select 1 as p from t4 r11(c,x)) r10) r9 where r9.k = any (select length(r12::text) from (select 1 as p, coalesce(r13.c, 5) as k from t1 r13) r12) and r9.k < r2.a)"},
	{"2.9", false, "select r1.a from t0 r1 where exists (select 1 from vs r3 join t4 r4(p,z,c) on r3.c = r4.z)"},
	// The whole row of a relation two derived tables down.
	{"2.9", false, "select r5.k from t1 r1, (select r6.q as k from (select length(r7::text) as q from t1 r7 where r7.a=1) r6) r5"},
	{"2.9", false, "select r1.a from t1 r1 where exists (select 1 from (select r6.q as k from (select 0 as p, length(r7::text) as q from t1 r7 where r7.b = 1 and false) r6) r5 join t3 r8 on r5.k < r8.a)"},
	{"2.9", false, "select r1.a, k from t1 r1 left join lateral (select r6.q as k from (select r7::text as q from t4 r7 where r7.a=r1.a) r6) r5 on true"},
	{"5", false, "SELECT (SELECT sum(a.x) FROM b) FROM a"},
	{"5", false, "SELECT (SELECT sum(a.x) FROM b WHERE false) FROM a"},
	{"5", false, "SELECT (SELECT (SELECT count(a.x))) FROM a"},
	{"5", false, "SELECT (SELECT (SELECT count(b.x) FROM c) FROM b LIMIT 1) FROM a"},
	{"5", false, "SELECT x, (SELECT max(a.y) FROM b WHERE b.x=a.x) FROM a GROUP BY x"},
	{"5", false, "SELECT x, (SELECT x) FROM a GROUP BY x"},
	{"5", false, "SELECT x, (SELECT a.y) FROM a GROUP BY x"},
	{"5", false, "SELECT x+y, (SELECT a.x+a.y) FROM a GROUP BY x+y"},
	{"5", false, "SELECT x, (SELECT a) FROM a GROUP BY x"},
	{"5", false, "SELECT x, max(y), EXISTS (SELECT 1 FROM b WHERE b.x=a.x AND b.z=2) FROM a GROUP BY x"},
	{"5", false, "SELECT r.a, (SELECT r.b+r.a) FROM t1 r GROUP BY r.a"},
	{"5", false, "SELECT r.b, (SELECT count(*) FROM t2 s WHERE s.b=r.b) FROM t1 r GROUP BY r.b"},
	{"5", false, "SELECT r.b, (SELECT count(*) FROM t2 s WHERE s.a=max(r.a)) FROM t1 r GROUP BY r.b"},
	{"5", false, "SELECT r.b, (SELECT sum(r.a)+sum(s.d) FROM t2 s) FROM t1 r GROUP BY r.b"},
	{"5", false, "SELECT r.b, (SELECT count(*) FROM t2 GROUP BY max(r.a) LIMIT 1) FROM t1 r GROUP BY r.b"},
	{"5", false, "SELECT r.b, (SELECT s.d FROM t2 s ORDER BY s.d OFFSET min(r.a) LIMIT 1) FROM t1 r GROUP BY r.b"},
	{"5", false, "SELECT r.b, (WITH c AS (SELECT max(r.a) m) SELECT m FROM c) FROM t1 r GROUP BY r.b"},
	{"5", false, "SELECT r.b, (SELECT max(r.a) UNION SELECT min(r.a) ORDER BY 1 LIMIT 1) FROM t1 r GROUP BY r.b"},
	{"5", false, "SELECT r.b, (SELECT sum(max(r.a)) OVER ()) FROM t1 r GROUP BY r.b"},
	{"5", false, "SELECT r.b, sum((SELECT max(r.a))) OVER (ORDER BY r.b) FROM t1 r GROUP BY r.b"},
	{"5", false, "SELECT r.b FROM t1 r GROUP BY r.b HAVING EXISTS (SELECT 1 FROM t2 s WHERE s.a=max(r.a))"},
	{"5", false, "SELECT r.b FROM t1 r GROUP BY r.b HAVING max(r.a) > ALL (SELECT count(r.c) FROM t2)"},
	{"5", false, "SELECT r.b, max(r.a) IN (SELECT a FROM t2 WHERE a IS NOT NULL) FROM t1 r GROUP BY r.b"},
	{"5", false, "SELECT a FROM t1 ORDER BY (SELECT max(t1.a) FROM t2)"},
	{"5", false, "SELECT (SELECT max(r.a) FROM t2 s WHERE s.d=(SELECT min(r.a))) FROM t1 r"},
	{"5", false, "SELECT (SELECT max(r.a) FROM t2 WHERE t2.d=0) FROM t1 r"},
	{"5", false, "SELECT DISTINCT (SELECT max(r.a) FROM t2 LIMIT 1) FROM t1 r"},
	{"5", false, "SELECT (VALUES (sum(x))) FROM a"},
	{"5", false, "SELECT (VALUES (x)) FROM a"},
	{"5", false, "SELECT (SELECT s.m FROM (SELECT max(a.x) m) s) FROM a"},
	{"5", false, "SELECT (SELECT s.m FROM b LEFT JOIN LATERAL (SELECT max(a.x) m FROM c) s ON true LIMIT 1) FROM a"},
	{"5", false, "SELECT s.m FROM a, LATERAL (SELECT max(a.x) m) s"},
	{"5", false, "SELECT (SELECT (SELECT sum(a.x)+sum(b.x) FROM c LIMIT 1) FROM b) FROM a"},
	{"5", false, "SELECT (SELECT count(a) FROM b LIMIT 1), (SELECT count(a.*) FROM b LIMIT 1) FROM a"},
	{"5", false, "SELECT (SELECT sum(a.x) FILTER (WHERE a.x>1) FROM b LIMIT 1) FROM a"},
	{"5", false, "SELECT (SELECT sum(a.x) FILTER (WHERE b.x>1) FROM b) FROM a"},
	{"5", false, "SELECT sum(x) FILTER (WHERE x IN (SELECT x FROM b)) FROM a"},
	{"5", false, "SELECT sum(a.x) FILTER (WHERE (SELECT count(a.y) FROM b)>0) FROM a"},
	{"5", false, "SELECT x, y, grouping(x), (SELECT grouping(a.x, a.y)), count(*) FROM a GROUP BY ROLLUP (x,y)"},
	{"5", false, "SELECT x, (SELECT grouping(b.x) FROM b GROUP BY b.x LIMIT 1) FROM a GROUP BY x"},
	{"5", false, "SELECT x FROM a WHERE (SELECT grouping(a.x))=0 GROUP BY x"},
	{"5", false, "SELECT (SELECT grouping(a.y)) FROM a GROUP BY x"},
	{"5", false, "SELECT (SELECT percentile_disc(a.x/3.0) WITHIN GROUP (ORDER BY b.x) FROM b) FROM a"},
	{"5", false, "SELECT (SELECT percentile_disc(b.x/3.0) WITHIN GROUP (ORDER BY a.x) FROM b) FROM a"},
	{"5", false, "SELECT (WITH q AS (SELECT 1 AS k) SELECT sum(a.x+(SELECT k FROM q))) FROM a"},
	{"5", false, "SELECT sum(sum(x)) FROM a"},
	{"5", false, "SELECT sum((SELECT sum(a.x))) FROM a"},
	{"5", false, "SELECT sum((SELECT sum(b.x+a.x) FROM b)) FROM a"},
	{"5", false, "SELECT x FROM a WHERE x=(SELECT max(a.x))"},
	{"5", false, "SELECT count(*) FROM a JOIN b ON a.x=(SELECT max(b.x))"},
	{"5", false, "SELECT x FROM a GROUP BY x, (SELECT max(a.y))"},
	{"5", false, "SELECT 1 FROM a LIMIT (SELECT count(a.x))"},
	{"5", false, "SELECT * FROM a, generate_series(1,(SELECT max(a.x))) g"},
	{"5", false, "UPDATE a SET y=(SELECT max(a.x) FROM b)"},
	{"5", false, "UPDATE a SET y=1 WHERE x=(SELECT max(a.x))"},
	{"5", false, "DELETE FROM a WHERE x=1 RETURNING (SELECT max(a.x) FROM b)"},
	{"5", false, "INSERT INTO t3 VALUES (1,1) ON CONFLICT (a) DO UPDATE SET e=(SELECT max(excluded.e))"},
	{"5", false, "MERGE INTO a USING b ON a.x=b.x WHEN MATCHED THEN UPDATE SET y=(SELECT max(b.x))"},
	{"5", false, "MERGE INTO a USING b ON a.x=b.x WHEN MATCHED AND max(b.x)>1 THEN DELETE"},
}

// joinSemanticsSettings: where a wrong level or key shows depends on the join
// that the costs choose.
var joinSemanticsSettings = []string{
	"",
	"set enable_hashjoin=off;",
	"set enable_mergejoin=off;",
	"set enable_nestloop=off;",
	"set enable_hashjoin=off; set enable_mergejoin=off;",
	"set enable_hashjoin=off; set enable_mergejoin=off; set enable_bitmapscan=off;",
	"set enable_hashjoin=off; set enable_mergejoin=off; set enable_indexscan=off; set enable_memoize=off;",
}

var joinSemanticsState = regexp.MustCompile(`(?m)ERROR:\s+(\w{5}):`)

// joinSemanticsAnswer is the sorted rows, or the SQLSTATE.
func joinSemanticsAnswer(n *tapnode.Node, sql string) string {
	return joinSemanticsAnswerIn(n, "postgres", sql)
}

func joinSemanticsAnswerIn(n *tapnode.Node, db, sql string) string {
	out, stderr, rc := n.PSQLExit(db, "\\set VERBOSITY verbose\n\\pset null ~\n"+sql)
	if rc != 0 {
		if m := joinSemanticsState.FindStringSubmatch(stderr); m != nil {
			return "ERROR " + m[1]
		}
		return "ERROR " + stderr
	}
	rows := strings.Split(out, "\n")
	slices.Sort(rows)
	return strings.Join(rows, "\n")
}

// TestPort_JoinSemantics: joins, sublinks and aggregate levels give the rows (or
// the SQLSTATE) of PostgreSQL 18.3 whatever join method is chosen. An entry
// marked known must still differ, so that the mark goes with the defect.
func TestPort_JoinSemantics(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	pg, g := tapnode.NewPG(t, repo, "pg"), tapnode.NewGoopg(t, repo, "goopg")
	for _, n := range []*tapnode.Node{pg, g} {
		n.Start()
		n.SafePSQL("postgres", joinSemanticsSetup)
	}
	for _, q := range joinSemanticsQueries {
		want := joinSemanticsAnswer(pg, q.sql)
		differs := false
		for _, set := range joinSemanticsSettings {
			got := joinSemanticsAnswer(g, set+q.sql)
			if got == want {
				continue
			}
			differs = true
			if !q.known {
				t.Errorf("§%s %s%s\ngoopg:\n%s\nPG 18.3:\n%s", q.section, set, q.sql, got, want)
				break
			}
		}
		if q.known && !differs {
			t.Errorf("§%s %s\nis equal to PostgreSQL now: remove its known mark", q.section, q.sql)
		}
	}
	// The name of a relation in another database.
	for _, n := range []*tapnode.Node{pg, g} {
		n.SafePSQL("postgres", "create database db2")
		n.SafePSQL("db2", "create table zz2 (a int); insert into zz2 values (1)")
		if got := n.SafePSQL("db2", "select 'zz2'::regclass::oid::regclass, tableoid::regclass, (select oid::regclass from pg_class where relname='zz2') from zz2"); got != "zz2|zz2|zz2" {
			t.Errorf("regclass in a second database: %s", got)
		}
	}
}
