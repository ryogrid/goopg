-- P18-141: IS NULL of a domain over a composite type looks at the fields
create type mood as enum ('zz', 'mm', 'aa');
create type pt as (x int, m mood, t text);
create domain dpt as pt;
create table b(id int, p pt, d dpt);
insert into b values (1, null, null), (2, '(1,mm,a)', '(1,mm,a)'), (3, '(,,)', '(,,)'), (4, '(1,,)', '(1,,)');
select 'B1', ('(,,)'::dpt) is null, '(,,)'::dpt is not null, '(,,)'::pt is null, '(1,,)'::dpt is null, '(1,,)'::dpt is not null, null::dpt is null, '(1,mm,a)'::dpt is not null;
select 'B2', id from b where '(,,)'::dpt is null order by 2;
select 'B3', row(null, null, null)::dpt is null, row(null, null, null)::pt is null, (row(null, null, null)::pt)::dpt is null, coalesce(null, '(,,)'::dpt) is null;
select 'B4', id, x is null, x is not null from (values (1, '(,,)'::dpt), (2, '(1,,)'), (3, null)) v(id, x);
select 'B5', '(,,)'::dpt = p from b order by id;
select 'B6', p = '(,,)' from b order by id;
select 'B7', '(,,)'::dpt = '(,,)';
select id, d is null, d is not null, p is null, p is not null from b order by id;
select id from b where d is null order by id;
select id from b where d is not null order by id;
select id from b where not (d is null) order by id;
-- the same in a compiled condition
select id from b where (p::dpt) is null order by id;
select id from b where (p::dpt) is not null order by id;
select id from b where (case when id = id then '(,,)'::dpt else '(1,mm,a)'::dpt end) is null order by id;
select x.id, y.id from b x left join b y on x.id = y.id and (y.p::dpt) is null order by 1;
select count(*) filter (where (p::dpt) is null), count(*) filter (where d is null) from b;
