-- A member of an Append without an index compares its column with the outer row as the
-- operator of both types does: 0.2::real is not 0.2::float8, a timestamptz has a zone.
create table a (k int, d float8, z timestamptz);
create table b (k int primary key, f real, day date);
create table c (k int, f real, day date);
set timezone = 'Asia/Tokyo';
insert into a select g, 0.2, date '2020-01-01' + g from generate_series(1, 3) g;
insert into b select g, 0.2, date '2020-01-01' + g from generate_series(1, 5000) g;
insert into c select g, 0.2, date '2020-01-01' + g from generate_series(1, 5) g;
analyze a; analyze b; analyze c;
select a.k, a.d, y.f from a, (select * from b union all select * from c) y where y.k = a.k and y.f = a.d;
select a.k, y.day from a, (select * from b union all select * from c) y where y.k = a.k and y.day = a.z order by 1;
