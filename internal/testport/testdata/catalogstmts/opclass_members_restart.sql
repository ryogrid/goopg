-- The members of a dropped operator class or family are gone, also after the server
-- started again.
create operator family fam using btree;
create operator class cls for type int4 using btree family fam as operator 1 <, function 1 btint4cmp(int4, int4);
create operator class c2 for type int4 using btree as operator 1 <, function 1 btint4cmp(int4, int4);
create operator family fam3 using btree;
alter operator family fam3 using btree add operator 1 < (int4,int4), function 1 btint4cmp(int4,int4);
alter operator family fam3 using btree add operator 5 > (int4,int4);
alter operator family fam3 using btree drop operator 5 (int4,int4);
create schema so;
create operator class so.c for type int4 using btree as operator 1 <, function 1 btint4cmp(int4, int4);
select amopstrategy from pg_amop where oid>=16384 order by amopfamily, 2;
drop operator class cls using btree;
drop operator class c2 using btree;
select count(*) from pg_amop where oid>=16384;
select count(*) from pg_amproc where oid>=16384;
drop operator family fam using btree;
drop operator family fam3 using btree;
drop schema so cascade;
select count(*) from pg_amop where oid>=16384;
select count(*) from pg_amproc where oid>=16384;
select count(*) from pg_opfamily where oid>=16384;
\restart
select amopfamily, amopstrategy from pg_amop where oid >= 16384;
select amprocfamily, amprocnum from pg_amproc where oid >= 16384;
select count(*) from pg_depend where classid in (2602, 2603) and objid >= 16384;
