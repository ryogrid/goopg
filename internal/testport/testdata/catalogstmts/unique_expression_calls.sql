-- How often a unique index calls the function in its key.
create function noted(i int) returns int language plpgsql immutable as 'begin raise notice ''noted %'', i; return nullif(i, 0); end';
create table uc (a int, b int);
create unique index uc_i on uc (noted(a));
insert into uc values (1, 1);
insert into uc values (2, 2), (3, 3);
insert into uc values (0, 5);
insert into uc values (null, 6);
update uc set b = b + 1 where a = 1;
update uc set a = 4 where a = 3;
insert into uc values (5, 1) on conflict (noted(a)) do nothing;
insert into uc values (7, 1) on conflict do nothing;
select * from uc order by b, a;
drop table uc;
drop function noted(int);
