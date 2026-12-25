create table t(id int, x bytea, i interval, n int generated always as (length(x)) stored, h interval(0), y interval year to month);
insert into t(id,x,i,h,y) values (1,'\x01','1 mon -1 day 2:00','1.6 sec','13 months'), (2,'a\\b','P1D','-1 sec','2-1') returning *, length(x), t::text as row;
insert into t(id,x,i) select 3, '\x0203', '@ 1 hour ago' returning *;
update t set x = 'ab', i = '1 day 25:00' returning *;
set intervalstyle = 'iso_8601'; insert into t(id,i) values (5,'-1:00') returning *;
insert into t(id,x) values (6,'\x0'); insert into t(id,x) values (6,'a\b');
insert into t(id,i) values (6,'nope');
select * from t order by id;
