-- ROLLBACK takes back what this transaction changed, not what an earlier one did.
create schema sy; set search_path=sy;
create table par(a int primary key); create table ch(a int references par, check (a < 100)); begin; alter table ch drop constraint ch_a_fkey; alter table ch drop constraint ch_a_check; commit; begin; rollback; insert into ch values (500); \d ch
create table c2(a int not null, b int); insert into c2 values (1, 1); begin; alter table c2 alter a drop not null; alter table c2 add primary key (b); commit; alter table c2 drop constraint c2_pkey; alter table c2 alter b drop not null; begin; rollback; insert into c2 values (null, null); \d c2
begin; savepoint s; alter table ch add check (a > 5); alter table ch add foreign key (a) references par not valid; rollback to s; insert into ch values (1); commit; \d ch
create table c3(a int check (a > 0), b int references par); begin; savepoint s; alter table c3 drop constraint c3_a_check; alter table c3 drop constraint c3_b_fkey; rollback to s; commit; insert into c3 values (-1, 1); insert into c3 values (1, 7); \d c3
begin; savepoint s; drop table par cascade; rollback to s; insert into c3 values (1, 7); commit; insert into c3 values (1, 7);
create table c4(a int); create unique index c4i on c4(a); begin; savepoint s; alter table c4 add constraint c4k primary key using index c4i; rollback to s; commit; \d c4
begin; alter table c4 add constraint c4k primary key using index c4i; commit; begin; rollback; \d c4
create table c5(id serial, x int); insert into c5(x) values (1),(2); begin; savepoint s; truncate c5 restart identity; insert into c5(x) values (3); rollback to s; insert into c5(x) values (4); commit; select * from c5;
begin; truncate c5 restart identity; commit; insert into c5(x) values (5); begin; rollback; insert into c5(x) values (6); select * from c5;
begin; truncate c5 restart identity; insert into c5(x) values (7); rollback; insert into c5(x) values (8); select * from c5;
create table pi(a int, constraint k check (a > 0)); create table ci() inherits (pi); begin; savepoint s; alter table pi drop constraint k; rollback to s; insert into ci values (-1); commit; begin; alter table pi drop constraint k; commit; begin; rollback; insert into ci values (-1); insert into pi values (-1); select * from pi;
begin; savepoint s; update pg_class set reltuples = 77 where relname = 'c5'; rollback to s; commit; select reltuples from pg_class where relname='c5'; begin; update pg_class set reltuples = 78 where relname = 'c5'; commit; begin; rollback; select reltuples from pg_class where relname='c5';
drop schema sy cascade;
