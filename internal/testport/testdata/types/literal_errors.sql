-- An error about a literal shows its text as it is, with quotes and backslashes.
select 'x"\1'::int; select 'x"\1'::numeric; select 'x"\1é	b'::float8; select 'a"b'::uuid; select '{"'::int[]; select 'a"'::date; select '("'::point;
create table er (i int, n numeric, b bool, u uuid, l pg_lsn);
insert into er values ('x"\', 1, true, null, null);
insert into er values (1, '\"', true, null, null); insert into er values (1, 1, '\"', null, null); insert into er values (1, 1, null, '"', null); insert into er values (1, 1, null, null, '"');
create type erc as (a int, b text); select '(1'::erc; select '("x"",1)'::erc; select ('("a\"b",1)')::erc;
create type erd as enum ('a'); select 'a"\b'::erd;
