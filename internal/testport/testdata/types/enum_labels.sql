\set VERBOSITY verbose
create type e as enum('a','b'); alter type e add value 'c' before 'x'; alter type e add value 'c' after 'x'; alter type e add value 'a'; alter type e add value if not exists 'a';
alter type e add value '0123456789012345678901234567890123456789012345678901234567890123456789'; alter type e rename value 'x' to 'y'; alter type e rename value 'a' to 'b'; alter type e rename value 'a' to 'a'; alter type e rename value 'a' to '0123456789012345678901234567890123456789012345678901234567890123456789';
alter type e add value 'c' after 'a'; alter type e add value 'd'; alter type e add value 'e' before 'a'; alter type nope add value 'a'; alter type nope rename value 'a' to 'b'; create type e as enum('a'); \set VERBOSITY terse
create type d as enum('a','a');
\set VERBOSITY verbose
 create type z as enum(); alter type z add value 'q'; 
select enumlabel, enumsortorder, oid::int8 % 2 as odd from pg_enum where enumtypid='e'::regtype order by oid; select enum_range(null::e), enum_range(null::z);
create domain dd as int; alter type dd add value 'x'; alter type int4 add value 'x';
alter type e add value ''; alter type e rename value '' to ' '; select enum_range(null::e); create schema s; alter type e set schema s; alter type s.e rename to f; select 'a'::s.f;  alter type s.f owner to nobodyatall;
begin; alter type s.f rename value 'a' to 'aa'; rollback; select 'a'::s.f; begin; alter type s.f add value 'k'; savepoint x; alter type s.f add value 'l'; rollback to x; commit; select enum_range(null::s.f);
