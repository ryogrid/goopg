-- Keys of GROUP BY that are constants once a subquery is pulled up.
create table gco_a (id int); create table gco_c (id int, s text); insert into gco_a values (1); insert into gco_c values (1, 'x'), (2, 'y');
select t1.id, p from gco_a t1, lateral (select t3.id as k, t4.s = t4.s as p from gco_c t3, (select t5.id as k, 'a' as s from gco_c t5) t4 group by t3.id, t4.s = t4.s) t2 order by k;
select t3.id, t4.s || 'b' from gco_c t3, (select id, 'a' as s from gco_c) t4 group by t3.id, t4.s || 'b' order by 1;
select t3.id, t4.s || 'b', t4.s from gco_c t3, (select id, 'a' as s from gco_c) t4 group by t3.id, t4.s || 'b';
select t3.id, upper(t4.s || 'b') || t3.id from gco_c t3, (select id, 'a' as s from gco_c) t4 group by t3.id, t4.s || 'b' having t4.s || 'b' > 'a' order by t4.s || 'b', 1;
select t4.s || t3.s from gco_c t3, (select id, 'a' as s from gco_c) t4 where t3.s = 'x' group by t4.s || t3.s;
select t3.s || 'k', count(*) from gco_c t3 where t3.s = 'x' group by t3.s || 'k';
select t3.id, t4.s || 'b', count(*) from gco_c t3 left join (select id, 'a' as s from gco_c where id > 1) t4 on t3.id = t4.id group by t3.id, t4.s || 'b' order by 1;
select t4.s || 'b', count(*) from (select id, 'a' as s from gco_c) t4 group by t4.s || 'b';
select t4.s || 'b', count(*) from (select id, 'a' as s from gco_c where id > 5) t4 group by t4.s || 'b';
select t3.id, t4.s || 'b', count(*) from gco_c t3, (select id, 'a' as s from gco_c) t4 group by grouping sets ((t3.id), (t4.s || 'b'), ()) order by 1, 2;
select t3.id, t4.n + 1, sum(t4.n + 1) from gco_c t3, (select id, 5 as n from gco_c) t4 group by t3.id, t4.n + 1 order by t3.id;
select t4.s from gco_c t3, (select id, 'a' as s from gco_c) t4 group by t3.id;
