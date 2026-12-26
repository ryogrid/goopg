-- domains over domains and over arrays of domains
create domain pos as int check (value > 0); create domain pos2 as pos check (value < 10); create domain pos3 as pos2; alter domain pos3 add check (value <> 5); alter domain pos2 add constraint z check (value + 1 <> 3);
create table tp(x pos[], y pos); insert into tp values (array[1,2],3); select x[1] < 9, x[1]+1, x[1] = y, y < 3.5 from tp;
select 5::pos3; select 2::pos3; select 1::pos3; create domain pa as pos[] check (value[1] < 9); select '{10}'::pa; select '{8}'::pa; create domain pa2 as pa check (cardinality(value) = 1); select '{1,2}'::pa2;
