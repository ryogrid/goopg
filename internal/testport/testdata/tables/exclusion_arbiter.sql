\set VERBOSITY verbose
-- An exclusion constraint as the arbiter of ON CONFLICT.
create table t(f1 int unique, f2 box, exclude using gist(f2 with &&));
insert into t values (1, '((0,0),(1,1))') on conflict on constraint t_f2_excl do nothing;
insert into t values (2, '((0,0),(1,1))') on conflict on constraint t_f2_excl do nothing;
insert into t values (3, '((5,5),(6,6))') on conflict on constraint t_f2_excl do nothing returning *;
insert into t values (4, '((5,5),(6,6))'), (5, '((8,8),(9,9))'), (6, '((8,8),(9,9))') on conflict do nothing returning *;
insert into t values (1, '((20,20),(21,21))') on conflict on constraint t_f2_excl do nothing;
insert into t values (7, '((0,0),(1,1))') on conflict on constraint t_f1_key do nothing;
insert into t values (7, '((0,0),(1,1))') on conflict on constraint t_f2_excl do update set f1 = 9;
explain insert into t values (7, '((0,0),(1,1))') on conflict on constraint t_f2_excl do update set f1 = 9;
insert into t values (7, null) on conflict on constraint t_f2_excl do nothing;
insert into t values (8, null) on conflict on constraint t_f2_excl do nothing;
select * from t order by f1;
create table e(a int, b text, exclude using btree (a with =) where (a > 0));
insert into e values (1, 'x') on conflict on constraint e_a_excl do nothing;
insert into e values (1, 'y') on conflict on constraint e_a_excl do nothing returning *;
insert into e values (-1, 'y'), (-1, 'z'), (2, 'z'), (2, 'w') on conflict on constraint e_a_excl do nothing returning *;
insert into e values (1, 'y') on conflict on constraint e_a_excl do update set b = 'u';
insert into e values (1, 'y') on conflict (a) do nothing;
insert into e values (1, 'y') on conflict (a) where a > 0 do update set b = 'u';
insert into e values (1, 'y') on conflict do nothing;
insert into e values (1, 'y') on conflict on constraint nope do nothing;
create table d(a int, exclude using btree (a with =) deferrable initially deferred);
insert into d values (1) on conflict on constraint d_a_excl do nothing;
insert into d values (1), (1) on conflict do nothing;
select * from e order by a, b; select * from d;
-- a conflict with the arbiter skips a row that violates another constraint too
create table two(f1 int unique, f2 box, constraint two_excl exclude using gist(f2 with &&));
insert into two values (1, '(0,0),(1,1)');
insert into two values (1, '(0,0),(1,1)') on conflict on constraint two_excl do nothing;
insert into two values (1, '(0,0),(1,1)') on conflict (f1) do update set f2 = '(1,1),(2,2)' returning *;
-- boxes that touch overlap
insert into two values (2, '(2,2),(3,3)') on conflict do nothing;
insert into two values (2, '(2.1,2.1),(3,3)') on conflict do nothing;
insert into two values (3, '(9,9),(8,8)');
update two set f2 = '(0,0),(9,9)' where f1 = 3;
update two set f2 = '(8,8),(12,12)' where f1 = 3 returning *;
-- a deferrable constraint of the same table as arbiter, and none if there are no rows
create table df(a int unique deferrable, b int unique);
insert into df values (1, 1) on conflict (b) do nothing;
insert into df values (1, 1) on conflict (a) do nothing;
insert into df values (1, 1) on conflict (a) do update set b = 2;
insert into df values (1, 1) on conflict do nothing;
insert into df select 1, 1 where false on conflict do nothing;
-- the constraint is the table's own, another table's name does not count
insert into two values (1, null) on conflict on constraint t_f1_key do nothing;
create index two_plain on two(f1);
create unique index two_unique on two(f1);
insert into two values (1, null) on conflict on constraint two_unique do nothing;
alter table two add constraint two_check check (f1 > 0), add constraint two_fk foreign key (f1) references df(b) not valid;
insert into two values (1, null) on conflict on constraint two_check do nothing;
insert into two values (1, null) on conflict on constraint two_fk do nothing;
