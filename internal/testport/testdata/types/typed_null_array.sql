-- P18-142: a NULL that folding leaves keeps its type, so || appends an array and not an element
create type mood as enum ('zz', 'mm', 'aa');
create domain small as int check (value < 100);
create table b(id int, m mood, a int[], ms mood[], s text);
insert into b values (1, 'mm', null, null, 'mm'), (2, null, '{1,2}', '{zz}', 'x'), (3, 'zz', '{}', '{}', 'zz'), (4, null, null, null, null);
select 'D1', id, (m || ms) is null, m || ms, ms || m, a || a, a || 1, 1 || a from b order by id;
select 'D2', id, m || null::mood[], (m || null::mood[]) is null, (null::mood[] || m) is null, null::int[] || id, (null::int[] || null::int) is null, (null::int[] || null::int[]) is null from b order by id;
select 'D3', id from b where (m || null::mood[]) is null order by 2;
select 'D4', id from b where (m || case null::small when 1::small then ms end) is null order by 2;
select 'D5', id from b where (id || null::int[]) is not null order by 2;
select 'D6', id from b where (null::text[] || s) is null order by 2;
select 'D7', id, a || case null::small when 1::small then 1 end, case null::small when 1::small then 1 end || a, ms || case null::small when 1::small then m end, a || case null::small when 1::small then a end from b order by id;
select 'D8', id, s || case null::small when 1::small then ms end from b order by id;
