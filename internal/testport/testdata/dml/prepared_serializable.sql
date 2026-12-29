-- A prepared SERIALIZABLE transaction does not belong to the session any more
create table pser (a text);
insert into pser values ('a');
begin isolation level serializable;
insert into pser values ('b');
prepare transaction 'pser1';
select * from pser order by a;
select gid from pg_prepared_xacts where gid like 'pser%' order by gid;
begin isolation level serializable;
update pser set a = 'c';
prepare transaction 'pser2';
select * from pser order by a;
select gid from pg_prepared_xacts where gid like 'pser%' order by gid;
begin isolation level serializable;
prepare transaction 'pser1';
-- also after the end of the session
\set QUIET on
\c -
\set QUIET off
select * from pser order by a;
begin;
select * from pser order by a;
insert into pser values ('d');
rollback;
commit prepared 'pser1';
select * from pser order by a;
rollback prepared 'pser2';
select * from pser order by a;
commit prepared 'pser1';
begin isolation level serializable;
delete from pser;
prepare transaction 'pser3';
select count(*) from pser;
commit prepared 'pser3';
select count(*) from pser;
drop table pser;
