-- The names above the Append of a partitionwise join.
create table prt1 (a int, b int, c varchar) partition by range (a);
create table prt1_p1 partition of prt1 for values from (0) to (250);
create table prt1_p2 partition of prt1 for values from (250) to (500);
insert into prt1 select i, i % 25, to_char(i, 'FM0000') from generate_series(0, 499) i where i % 2 = 0;
create table prt2 (a int, b int, c varchar) partition by range (b);
create table prt2_p1 partition of prt2 for values from (0) to (250);
create table prt2_p2 partition of prt2 for values from (250) to (500);
insert into prt2 select i % 25, i, to_char(i, 'FM0000') from generate_series(0, 499) i where i % 3 = 0;
create table prt1_e (a int, b int, c int) partition by range (((a + b)/2));
create table prt1_e_p1 partition of prt1_e for values from (0) to (250);
create table prt1_e_p2 partition of prt1_e for values from (250) to (500);
insert into prt1_e select i, i, i % 25 from generate_series(0, 499, 2) i;
create index on prt1 (a); create index on prt2 (b); create index on prt1_e (((a+b)/2));
analyze prt1; analyze prt2; analyze prt1_e;
set enable_partitionwise_join to true;
explain (verbose, costs off) select t1.a, t1.c, t2.b, t2.c, t3.a + t3.b, t3.c from (prt1 t1 left join prt2 t2 on t1.a = t2.b) right join prt1_e t3 on (t1.a = (t3.a + t3.b)/2) where t3.c = 0 order by t1.a, t2.b, t3.a + t3.b;
select t1.a, t1.c, t2.b, t2.c, t3.a + t3.b, t3.c from (prt1 t1 left join prt2 t2 on t1.a = t2.b) right join prt1_e t3 on (t1.a = (t3.a + t3.b)/2) where t3.c = 0 order by t1.a, t2.b, t3.a + t3.b;
