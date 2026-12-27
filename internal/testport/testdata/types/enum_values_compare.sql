-- P18-118: an enum value that is a field, an element or a result compares in the order of its type, not as text
create type mood as enum ('zz', 'mm', 'aa');
create type pt as (x int, m mood, t text);
create table a (id int, m mood, p pt, ms mood[]);
insert into a values (1, 'zz', '(1,mm,a)', '{aa,zz}'), (2, 'mm', '(1,zz,b)', '{mm}'), (3, 'aa', '(1,mm,)', null), (4, 'mm', '(,mm,)', '{NULL}'), (5, 'zz', '(1,aa,)', '{zz,aa}'), (6, null, null, '{aa}');
analyze a;
select id from a where (p).m < m order by id;
select id from a where m > (p).m order by id;
select id from a where (p).m < 'aa' order by id;
select id from a where (p).m between 'zz' and 'mm' order by id;
select id from a where ms[1] < m order by id;
select id from a where nullif((p).m, m) < m order by id;
select id, (p).m < m as lt, (p).m >= 'mm'::mood as ge, (p).m = m as eq, (p).m is distinct from m as ne, least((p).m, m), greatest(m, (p).m), case (p).m when m then 'same' end from a order by id;
select id, max(m) < 'aa' as mx, min((p).m) < 'aa' as mn from a group by id order by id;
select id, (array[m])[1] < 'aa' as el, (select ms[1]) < m as sub, coalesce(ms[1], 'zz') < m as co from a order by id;
select min((p).m), max((p).m), min(ms[1]), max(ms[1]) from a;
select (p).m, count(*) from a group by (p).m having (p).m > 'zz' order by (p).m;
select id, (p).m, rank() over (order by (p).m), lag((p).m) over (order by id) < m as l from a order by id;

-- joins of each kind
select a.id, b.id from a join a b on (a.p).m < b.m order by 1, 2;
set enable_hashjoin = off;
set enable_nestloop = off;
select a.id, b.id from a join a b on (a.p).m = b.m order by 1, 2;
select a.id, b.id, (a.p).m from a full join a b on (a.p).m = b.ms[1] order by 1, 2;
select a.id, b.id from (select id, (p).m as m from a offset 0) a join a b on a.m = b.m and b.m > 'zz' order by 1, 2;
reset enable_hashjoin;
set enable_mergejoin = off;
select a.id, b.id from a join a b on (a.p).m = b.m order by 1, 2;
reset enable_mergejoin;
reset enable_nestloop;

-- indexes
create table i as select g as id, (array['zz', 'mm', 'aa'])[g % 3 + 1]::mood as m, row(g, (array['mm', 'aa', 'zz'])[g % 3 + 1]::mood, null)::pt as p from generate_series(1, 300) g;
create index i_m on i (m);
create index i_p on i (((p).m));
analyze i;
set enable_seqscan = off;
set enable_bitmapscan = off;
select count(*), min(m), max(m) from i where m > 'zz';
select count(*), min(id) from i where (p).m > 'zz';
select count(*), min(id) from i where (p).m < 'mm';
select min((p).m), max((p).m) from i;
select count(*) from a join i on i.m < (a.p).m;
select count(*) from a join i on i.m = (a.p).m where (a.p).m > 'zz';
select count(*) from a join i on (i.p).m > a.ms[1];
select distinct (p).m from i order by 1 desc;
reset enable_seqscan;
reset enable_bitmapscan;

-- sorts that do not fit in memory
set work_mem = '64kB';
create table s as select g as id, row(g, (array['mm', 'aa', 'zz'])[g % 3 + 1]::mood, repeat('x', 40))::pt as p from generate_series(1, 6000) g;
select m, min(n), max(n), count(*) from (select (p).m as m, row_number() over (order by (p).m, id) as n from s) q group by m order by m;
select (p).m, count(*), count(distinct (p).x) from s group by (p).m order by (p).m;
select count(*) from (select (p).m as m, id from s order by 1, 2 offset 2000) q where m > 'zz';
reset work_mem;

-- partition bounds
create table r (id int, m mood) partition by range (m);
create table r1 partition of r for values from (minvalue) to ('mm');
create table r2 partition of r for values from ('mm') to ('aa');
create table r3 partition of r for values from ('aa') to (maxvalue);
insert into r select id, (p).m from a where p is not null and (p).m is not null;
insert into r select id + 10, ms[1] from a where ms[1] is not null;
select tableoid::regclass, id, m from r order by id;
select count(*) from r where m < 'aa';
select r.id, a.id from r join a on r.m > (a.p).m order by 1, 2;
select r.id from r where m = (select (p).m from a where id = 5) order by 1;
create table l (id int, m mood) partition by list (((array[m])[1]));
create table l1 partition of l for values in ('zz', 'aa');
create table l2 partition of l default;
insert into l select id, (p).m from a;
select tableoid::regclass, id, m from l order by id;
alter table a add check ((p).m >= 'zz'), add check (ms[1] <= 'aa');
insert into a values (7, 'zz', '(1,zz,)', '{aa}');
