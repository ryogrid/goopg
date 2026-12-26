-- A condition of an inner join that reads none of its relations, below an outer join
-- that fills the inner join up with NULLs.
create table a (id int, x int);
create table b (id int, x int);
create table c (id int, x int);
create table e (id int, x int);
insert into a select i, i % 3 from generate_series(1, 6) i;
insert into b select i, i % 2 from generate_series(3, 8) i;
insert into c select i, i from generate_series(1, 9, 2) i;
insert into e values (1, 7);
analyze a;
analyze b;
analyze c;
analyze e;
select c.id, a.id, b.id from (a join b on a.id = b.id and exists (select 1 from e where x = 7)) right join c on c.id = a.id order by 1;
select c.id, a.id, b.id from (a join b on a.id = b.id and exists (select 1 from e where x = 8)) right join c on c.id = a.id order by 1;
select c.id, a.id, b.id from c left join (a join b on a.id = b.id and (select x from e) = 8) on c.id = b.id order by 1;
select c.id, a.id, b.id from c full join (a join b on a.id = b.id and (select x from e) = 8) on c.id = b.id order by 1, 2;
select c.id, a.id, b.id from c full join (a join b on a.id = b.id and (select x from e) = 7) on c.id = b.id order by 1, 2;
select c.id, a.id, b.id, d.id from c left join (a left join b on a.id = b.id join a d on d.id = a.id and (select x from e) = 7) on c.id = a.id order by 1;
select c.id, a.id, b.id, d.id from c left join (a left join b on a.id = b.id join a d on d.id = a.id and (select x from e) = 8) on c.id = a.id order by 1;
select c.id, a.id, b.id, d.id from c left join (a left join (b join e on (select x from e) = 7) on a.id = b.id join a d on d.id = a.id and (select x from e) = 7) on c.id = a.id and c.x < 4 order by 1;
select c.id, a.id, b.id, d.id from c left join (a left join (b join e on (select x from e) = 8) on a.id = b.id join a d on d.id = a.id and (select x from e) = 7) on c.id = a.id order by 1;
