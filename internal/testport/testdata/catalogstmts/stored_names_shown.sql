-- How the names in stored expressions are shown, and what DROP does to their users.
create schema a; create function a.f(int) returns int language sql immutable as 'select $1+1'; create sequence a.sq;
create function a.g(x int default a.f(1), y text default 'z') returns int language sql as 'select $1';
create procedure a.p(x int default a.f(2)) language sql as 'select 1';
create table a.t (i int default a.f(3), s int default nextval('a.sq'), g int generated always as (a.f(i)) stored, check (a.f(i) > 0));
create index ti on a.t (a.f(i)) where a.f(s) > 0;
create policy po on a.t using (a.f(i) > 0) with check (a.f(s) > 1);
create view a.v as select a.f(i) as x from a.t; create materialized view a.mv as select * from a.v;
create domain a.dd as int default a.f(9) check (a.f(value) > 0);
create function a.tf() returns trigger language plpgsql as 'begin return new; end';
create trigger tr before insert on a.t for each row when (a.f(new.i) > 0) execute function a.tf();
create statistics a.st on (a.f(i)), s from a.t; create table a.pt (i int) partition by range (a.f(i));
create table a.ex (i int, exclude using btree (i with =) where (a.f(i) > 0));
select parameter_default from information_schema.parameters where specific_schema='a' and parameter_default > '' order by 1;
select indexdef from pg_indexes where schemaname='a' order by 1;
select pg_get_function_arguments(oid) from pg_proc where proname in ('g','p') order by proname;
select pg_get_constraintdef(oid) from pg_constraint where conname like 'ex%' or conname like 't\_%' order by 1;
select pg_get_expr(adbin, adrelid) from pg_attrdef where adrelid='a.t'::regclass order by 1;  select pg_get_expr(polqual,polrelid) from pg_policy;
select pg_get_expr(indexprs, indrelid), pg_get_expr(indpred, indrelid) from pg_index where indrelid::regclass::text like 'a.%' order by 1,2;
\df a.*
drop function a.f(int);
alter function a.f(int) rename to ff; select a.g(); call a.p(); select pg_get_function_arguments('a.g'::regproc);
 alter function a.ff(int) rename to f; insert into a.ex values (4);
begin; drop function a.f(int) cascade; rollback; select a.g(); insert into a.t default values; select i, g from a.t;
create function a.at(int) returns int language sql begin atomic select a.f($1); end; drop function a.f(int);
drop function a.f(int) cascade; insert into a.ex values (4), (4); \d a.ex
\restart
\d a.ex
