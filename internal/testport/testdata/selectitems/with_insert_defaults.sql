-- The rows of an INSERT in WITH get the defaults of the columns that they lack.
create table fb (id int primary key default 7, x int default 5, y text default 'q', g int generated always as (x * 2) stored);
with t as (insert into fb values (1, 2) returning *) select * from t;
with t as (insert into fb values (2, default), (3, 4) returning *) select * from t;
with t as (insert into fb default values returning *) select * from t;
with t as (insert into fb (id) values (8) returning *) select * from t;
with t as (update fb set x = default, y = 'z' where id = 1 returning *) select * from t;
with t as (insert into fb values (1) on conflict (id) do update set y = default returning *) select * from t;
with t as (insert into fb values (1, 2, 'x', 4, 5)) select 1;
with t as (insert into fb (id, x) values (1, 2, 3)) select 1;
with a as (insert into fb values (20, 1) returning id), b as (insert into fb values (21) returning x) select * from a, b;
prepare p(int) as with t as (insert into fb values ($1, default) returning *) select * from t;
execute p(30); execute p(31);
alter table fb alter x set default 99;
execute p(32);
create view v as select id, x from fb;
with t as (insert into v values (40) returning *) select * from t;
with t as (insert into fb select 50 returning *) select * from t;
