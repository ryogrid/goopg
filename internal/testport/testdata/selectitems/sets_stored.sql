-- places without a set in stored statements and in keys
create table a (id int primary key, v int);
create function f1() returns bigint language sql as 'select count(*) from a where generate_series(1, 2) = 1';
create function f2() returns bigint language sql as 'select sum(generate_series(1, 2))';
create function f3() returns setof int language sql as 'select id from a limit generate_series(1, 2)';
create function f4() returns setof int language sql begin atomic select id from a where generate_series(1, 2) = 1; end;
create function f5() returns setof int language sql as 'select generate_series(1, 2)';
create procedure p1() language sql as 'update a set v = generate_series(1, 2)';
create rule r1 as on update to a where generate_series(1, new.id) = 1 do also select 1;
create rule r2 as on update to a where generate_series(1, new.id) do also select 1;
create rule r3 as on update to a do also select id from a where generate_series(1, 2) = 1;
create rule r4 as on update to a where new.id do also select 1;
create table c1 (id int) partition by range ((generate_series(1, id)));
create table c2 (id int) partition by range ((generate_series(1, 2)));
create table c3 (id int) partition by range ((1 + 2));
create statistics s1 on (generate_series(1, id)), v from a;
create statistics s2 on (id + 1), v from a;
