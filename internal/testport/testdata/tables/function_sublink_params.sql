-- The values that a sublink of a function's statement takes from its row are not those of
-- the caller's sublink.
create table t(a int, b int); insert into t select g, g % 5 from generate_series(1, 50) g;
create function s1(v int) returns int volatile language sql as 'select (select sum((select max(x.a) from t x where x.b = y.b)) from t y where y.b = $1)::int';
create function p1(v int) returns int volatile language plpgsql as 'begin return (select sum((select max(x.a) from t x where x.b = y.b)) from t y where y.b = v); end';
select o.a, (select count(*) from t i where s1(3) is not null and i.b = o.b) as n from t o where o.a < 5 order by 1;
select o.a, (select count(*) from t i where p1(3) is not null and i.b = o.b and i.a > o.a) as n from t o where o.a < 8 order by 1;
select o.a, exists (select from t i where s1(i.b) > 0 and i.a = o.a and i.b = o.b) as e from t o where o.a < 5 order by 1;
create table l(n int); create function tr() returns trigger language plpgsql as 'begin insert into l select sum((select max(x.a) from t x where x.b = y.b)) from t y where y.b = 3; return new; end';
create table u(a int, b int); create trigger tg before insert on u for each row execute function tr();
insert into u select o.a, (select count(*) from t i where i.b = o.b and i.a >= o.a) from t o where o.a < 8 returning *;
do 'declare r record; begin for r in select o.a, (select count(*) from t i where i.b = o.b and i.a > o.a) as n from t o where o.a < 5 order by 1 loop raise notice ''% % %'', r.a, r.n, (select sum((select max(x.a) from t x where x.b = y.b)) from t y where y.b = r.a); end loop; end';
