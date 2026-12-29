-- LOCK TABLE takes every form of a relation
create table lk (a int); create table "o n" (a int);
begin; lock lk *, only "o n", only (lk), public.lk * in share mode; rollback;
begin; lock table only lk *; rollback;
begin; lock only; rollback;
drop table lk, "o n";
