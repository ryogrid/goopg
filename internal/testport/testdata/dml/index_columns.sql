-- An UPDATE changes indexed columns that SET does not name: a trigger does, or the
-- column is a generated one.
create table ht(a int primary key, b int); insert into ht values(1,1);
create function chg() returns trigger language plpgsql as $$ begin new.a=new.a+100; return new; end $$;
create trigger t before update on ht for each row execute function chg();
update ht set b=2; set enable_seqscan=off; select * from ht where a=101; select * from ht where a=1;insert into ht values (101,0); table ht;
drop table ht;
create table hg(a int, g int generated always as (a*2) stored); create unique index on hg(g); insert into hg values(1); update hg set a=5; select * from hg where g=10; insert into hg values(5); drop table hg;
create table hi(a int, b int); create table hc(primary key(a)) inherits(hi); insert into hc values(1,1); update hi set a=2; select * from hc where a=2; insert into hc values(2,0); 
