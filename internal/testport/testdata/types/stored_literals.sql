-- The literals of a stored expression are read when the object is made.
create table a (id int);
create table u (a int default 'zz');
create table u1 (a int default '5', d date default '2020-1-2', n numeric(3,1) default '1.25', v varchar(2) default 'abc');
\d u1
do $$ begin execute $q$create table u2 (a int check (a > 'zz'))$q$; exception when others then raise notice '%', sqlerrm; end $$;
create table u3 (a int, constraint c check (a > '3'));
\d u3
alter table a alter id set default 'zz';
alter table a alter id set default '7';
alter table a add column d date default 'zz';
alter table a add column e date default '2020-01-01';
alter table a add check (id > 'zz');
alter table a add constraint q check (e > '2020-01-01');
\d a
insert into a default values;
select * from a;
do $$ begin execute $q$create table g (a int, b int generated always as (a + 'zz') stored)$q$; exception when others then raise notice '%', sqlerrm; end $$;
create table g (a int, b int generated always as (a + '1') stored);
\d g
create domain dd as int default 'zz';
create domain dd as int check (value > 'zz');
create domain dd as int default '3' check (value > '1');
\dD dd
create table p (a int, b int) partition by range (a);
create table p1 partition of p (b default 'zz') for values from (1) to (2);
create table p1 partition of p for values from ('zz') to (2);
create table u4 (a int[] default '{a}');
create table u5 (a int default 1.7, b text default 5, c int default 'a'::text);
create table u6 (a boolean default 'zz');
create table u7 (a jsonb default '{x');
create type en as enum ('a', 'b');
create table u8 (a en default 'c');
do $$ begin execute $q$create table u9 (a en default 'b' check (a <> 'c'))$q$; exception when others then raise notice '%', sqlerrm; end $$;
create table u9 (a en default 'b' check (a <> 'a'));
insert into u9 default values returning *;
create foreign data wrapper w; create server sv foreign data wrapper w;
create foreign table ft (a int default 'zz') server sv;
create index on a (id) where id > 'zz';
create policy pp on a using (id = 'zz');
create rule rr as on insert to a where new.id > 'zz' do nothing;
create function f(a int default 'zz') returns int language sql as 'select 1';
create trigger tt before insert on a for each row when (new.id > 'zz') execute function suppress_redundant_updates_trigger();
-- the fields of an interval decide how it is read
create domain dv1 as interval day to hour default '3 4';
create table ivd(a interval day to hour default '3 4');
create table ive(a interval day to hour default '3 x');
create table ive(a interval hour default 'zz');
create domain dve as interval(2) default 'zz';
create table iv2(a interval(1) default '1.26', b interval year default '3', c interval minute default null); insert into iv2 default values; select * from iv2;
alter table iv2 alter c set default '1:x', alter b set default '4'; alter table iv2 alter b set default '4'; insert into iv2 default values; table iv2; \d iv2
insert into ivd default values; table ivd;
drop table ivd, iv2; drop domain dv1;
