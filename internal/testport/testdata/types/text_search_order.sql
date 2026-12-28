-- P18-159: tsvector and tsquery sort, group and join by their own order, || of two columns
set client_min_messages = warning;
create table g(i int, b tsquery, c tsvector); insert into g values (1,'cat & !dog','''cat'':3 ''fat'':2'), (2,'fat','''dog'':1'), (3,'fat','''dog'':1'), (4,'cat <-> fat:A*','''cat'':3A,4B ''fat'':2'), (5,'a|b','''cat'' ''fat'':2'), (6,null,null), (7,'fat <2> cat','''cat'':4 ''fat'':2'), (8,'','');
select i, b from g order by b, i; select i, c from g order by c desc, i;
select b, count(*) from g group by b order by 1; select distinct c from g order by 1; select max(i), c from g group by c order by c desc;
select x.i, y.i from g x join g y on x.b = y.b order by 1, 2; select x.i, y.i from g x join g y on x.c < y.c order by 1, 2; select x.i, y.i from g x join g y on tsquery_gt(x.b, y.b) order by 1, 2;
select i, rank() over (order by c), rank() over (order by b) from g order by 1;
select i, b || b, c || c, b && b, b || 'x', 'x 1' || c from g order by i;
select tsquery_or(b, b), tsquery_and(b, 'x'), tsvector_ge(c, '''dog'':1'), tsquery_lt('cat & !dog'::tsquery, 'fat'::tsquery), tsq_mcontains(b, 'fat') from g order by i;
