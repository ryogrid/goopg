-- A LATERAL item of a parenthesized join sees what is beside that join as one level with its own.
create table c (id int, k int); insert into c select i,i from generate_series(1,3) i;
select count(*) from c t3 join (c t4 join generate_series(1, least(id, 4)) t5(k) on t4.id = t5.k) on t3.id = t4.id;
select count(*) from c t3, (c t4 join generate_series(1, least(id, 4)) t5(k) on t4.id = t5.k);
select count(*) from c t3, c t4 join generate_series(1, least(id, 4)) t5(k) on t4.id = t5.k;
select count(*) from c t3 join c t4 on true join generate_series(1, least(id, 4)) t5(k) on t4.id = t5.k;
select count(*) from c t3, c t4, generate_series(1, least(id, 4)) t5(k);
select count(*) from c t3, lateral (select 1 from c t4, generate_series(1, id)) x;
select count(*) from c t3, (c t4 join lateral (select id) t5 on true);
select count(*) from c t3, (c t4 join lateral (select t3.id) t5 on true);
select count(*) from c t3 full join (c t4 join lateral (select t3.id) t5 on true) on true;
select count(*) from c t3 full join (c t4 join lateral (select id) t5 on true) on true;
