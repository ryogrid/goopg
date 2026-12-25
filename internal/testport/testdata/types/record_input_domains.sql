-- The input of a row checks the domains of its fields, also of the row type of a table.
create domain dnn as int not null check (value > 0);
create table t1 (a int, e dnn);
create type c1 as (a int, e dnn);
select '(1,)'::t1;
select '(1,)'::c1;
select '(1,-5)'::t1;
select '(1,-5)'::c1;
select '(1,5)'::t1;
create domain da as int[] check (value[1] > 0);
create schema x; create domain x.dnn as int check (value < 0);
create table t2 (a varchar(3), d dnn[], b da, c x.dnn, dd int);
select '(abc,"{1,2}","{3}",-4,5)'::t2;
select '(abc,"{1,-2}","{3}",-4,5)'::t2;
select '(abc,"{1,2}","{-3}",-4,5)'::t2;
select '(abc,"{1,2}","{3}",4,5)'::t2;
select '(,,,,)'::t2;
alter table t2 drop column d;
select '(abc,"{3}",-4,5)'::t2;
