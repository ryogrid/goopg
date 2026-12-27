create type e as enum('a','b'); create table t(v e); 
begin; alter type e add value 'c'; alter type e rename value 'c' to 'd'; insert into t values('d'); rollback;
begin; alter type e add value 'c'; alter type e rename to e2; insert into t values('c'); rollback;
begin; alter type e add value 'c'; select 'c'::e; rollback;
begin; create type f as enum('x'); savepoint s; alter type f add value 'y'; select 'y'::f; rollback to s; select 'x'::f; rollback;
begin; savepoint s; create type f as enum('x'); release s; alter type f add value 'y'; select 'y'::f; rollback;
begin; create type f as enum('x'); alter type f rename to g; alter type g add value 'y'; select 'y'::g; rollback;
begin; create type f as enum('x'); alter type f add value 'y'; alter type f rename value 'y' to 'z'; select 'z'::f; rollback;
begin; alter type e add value 'c'; select enum_range(null::e); rollback;
begin; alter type e add value 'c'; select enum_last(null::e); rollback;
begin; alter type e add value 'c'; select enum_first(null::e), enum_range('b'::e, null); rollback;
begin; alter type e add value 'c' before 'a'; select enum_first(null::e); rollback;
begin; alter type e add value 'c'; alter type e add value 'k' after 'c'; select 'k'::e; rollback;
begin; savepoint s; alter type e add value 'c'; rollback to s; alter type e add value 'c'; select 'c'::e; rollback;
begin; alter type e add value 'c'; insert into t values ('c'); rollback;
begin; alter type e add value 'c'; insert into t select 'c'; rollback;
begin; alter type e add value 'c'; copy t from stdin; 
c
\.
rollback;
create type co as (v e); begin; alter type e add value 'c'; select '(c)'::co; rollback;
begin; alter type e add value 'c'; do $$ declare x e; begin x := 'c'; end $$; rollback;
begin; alter type e add value 'c'; prepare p(e) as select $1; execute p('c'); rollback;
begin; alter type public.e add value 'c'; select 'c'::public.e; rollback;
begin; alter type e add value 'c'; commit; begin; select 'c'::e; rollback; select * from t;
begin; do $$ begin alter type e add value 'q'; end $$; select 'q'::e; rollback;
begin; do $$ begin create type h as enum('q'); end $$; alter type h add value 'r'; select 'r'::h; rollback;
begin; create type h as enum('q'); savepoint a; release a; alter type h add value 'r'; select 'r'::h; commit; select 'r'::h; drop type h;
create type h as enum('q'); begin; alter type h add value 'r'; end; begin; alter type h add value 's'; select 'r'::h; select 's'::h; \gset v
end;
begin; alter type e add value 'zz' \bind \g
select 'zz'::e \bind \g
end;
begin; alter type e add value 'zz' \; select 'zz'::e; end;
alter type e add value 'zz' \; select 'zz'::e;
create type i as enum('a') \; alter type i add value 'zz' \; select 'zz'::i;
