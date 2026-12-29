-- Array constants with a length or precision are evaluated and sent.
create extension postgres_fdw;
do $$ begin execute format('create server lo foreign data wrapper postgres_fdw options (host ''127.0.0.1'', port %L, dbname %L)', current_setting('port'), current_database()); execute format('create user mapping for current_user server lo options (user %L)', current_user); end $$;
create table tt (a name, b varchar(3), c char(3), d text, k int, n numeric, ts timestamp, bi bit(3)); insert into tt values ('a','a','a','a',1, 1.23, '2020-01-01 00:00:01', '101'), ('b','b','b','b',2, 2.5, '2020-01-02', '111'), ('c','c','c','c',3, 3, null, null);
create foreign table ft (a name, b varchar(3), c char(3), d text, k int, n numeric, ts timestamp, bi bit(3)) server lo options (table_name 'tt');
\set q 'explain (verbose, costs off) select k from ft where :w; select k from ft where :w order by k;'
\set w 'c = any (''{a,b}''::char(3)[])'
:q
\set w 'c <> all (''{a,NULL}''::char(3)[])'
:q
\set w 'c = any (''{abcd,b}''::char(1)[])'
:q
\set w 'b = any (''{abcd,b}''::varchar(1)[])'
:q
\set w 'b = any (''{abcd,b}''::varchar[])'
:q
\set w 'n = any (''{1.234,2.5}''::numeric(5,2)[])'
:q
\set w 'n = any (''{1.23,2.5}''::numeric[])'
:q
\set w 'ts = any (''{2020-01-01 00:00:01.4}''::timestamp(0)[])'
:q
\set w 'bi = any (''{101,111}''::bit(3)[])'
:q
\set w 'c = any (array[''a'',''b'']::char(3)[])'
:q
\set w 'c = any (null::char(3)[])'
:q
\set w 'c = any (''{}''::char(3)[])'
:q
select k from ft where n = any ('{12345678.9}'::numeric(5,2)[]);
