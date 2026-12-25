-- CHECK constraints are evaluated over the row, with the types of its columns.
create table c1(a int check (a > 0), b numeric(5,2) check (b < 100), c text, d date check (d > '2020-01-01'), e bool check (e), check (a < b or c is not null), check (tableoid = 'c1'::regclass));
insert into c1 values (1, 2, 'x', '2021-01-01', true);
insert into c1 values (0, 2, 'x', '2021-01-01', true); insert into c1 values (null,null,null,null,null); insert into c1 values (1, 99.999, 'x'); insert into c1 values (3, 2, null); insert into c1(e) values (false);
create type en as enum ('b','a'); create table c2(x en check (x > 'b'), y en[] check ('a' = any(y))); insert into c2 values('a','{a}'); insert into c2 values('b','{a}'); insert into c2 values('a','{b}');update c2 set x='b';
create table c3(a int, b int, check (a/b > 0)); insert into c3 values (1,0); insert into c3 values (4,2); update c3 set b = 0; alter table c3 drop column a cascade; alter table c3 add column z int check (z > b); insert into c3 values (1,2); insert into c3 values (2,1);
create table c4() ; alter table c4 add check (true); insert into c4 default values;
create table p(a int, b text check (length(b) > 1)) partition by list(a); create table p1(b text, a int, check (a = 1)); alter table p1 add check (length(b) > 1); alter table p attach partition p1 for values in (1); insert into p values (1,'x'); insert into p values(1,'xx');
create function im(int) returns bool language sql immutable as 'select $1 > 5'; create table c5(a int check (im(a))); insert into c5 values (3); insert into c5 values (6); create or replace function im(int) returns bool language sql immutable as 'select $1 > 7'; insert into c5 values (6);
create table g(a int, b int generated always as (a*2) stored check (b > 4)); insert into g values (1); insert into g values (3); create view vg as select * from g where a > 1 with check option; insert into vg values (1); 
merge into c3 using (values (5)) v(q) on false when not matched then insert values (9, 1);
select * from c1; 
