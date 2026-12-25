-- the constants of a new CHECK are evaluated even if no table has the domain
create domain di as int;
alter domain di add check (1/0 > value);
alter domain di add constraint c check (value < 10);
create table t (d di);
insert into t values (5);
alter domain di add check (value/0 > 1);
alter domain di add check (value > 7);
alter domain di add check (value > 1/1);
\dD di
