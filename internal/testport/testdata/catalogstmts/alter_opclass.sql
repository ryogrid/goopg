-- ALTER OPERATOR CLASS and FAMILY change the name, the owner and the schema
create role oown; create schema s2;
create operator family fam using btree; create operator class cls for type int4 using btree family fam as operator 1 <, function 1 btint4cmp(int4, int4);
alter operator family fam using btree owner to oown; alter operator class cls using btree owner to oown;
begin; alter operator family fam using btree rename to gone; alter operator class cls using btree owner to postgres; rollback;
select opfname, opfnamespace::regnamespace, opfowner::regrole from pg_opfamily where oid >= 16384 order by 1;
select opcname, opcnamespace::regnamespace, opcowner::regrole from pg_opclass where oid >= 16384 order by 1;
alter operator family fam using btree rename to fam2; alter operator class cls using btree rename to cls2;
alter operator family fam2 using btree set schema s2; alter operator class cls2 using btree set schema s2;
alter operator family fam using btree rename to x;
alter operator class cls using btree rename to x;
create operator family s2.other using btree;
alter operator family s2.other using btree rename to fam2;
create operator family fam2 using btree;
alter operator family fam2 using btree set schema s2;
alter operator family fam2 using btree set schema nosuch;
alter operator family fam2 using btree owner to nosuch;
alter operator class s2.cls2 using btree owner to current_user;
comment on operator family s2.fam2 using btree is 'moved'; comment on text search parser "default" is 'p'; comment on text search template simple is 't';
comment on text search template nosuch is 't';
select obj_description(oid, 'pg_opfamily') from pg_opfamily where opfname = 'fam2' order by 1; select obj_description(3722, 'pg_ts_parser'), obj_description(3727, 'pg_ts_template');
\restart
select opfname, opfnamespace::regnamespace, opfowner::regrole from pg_opfamily where oid >= 16384 order by 1, 2;
select opcname, opcnamespace::regnamespace, opcowner::regrole from pg_opclass where oid >= 16384 order by 1;
drop operator class s2.cls2 using btree; drop operator family s2.fam2 using btree; drop operator family fam2 using btree;
select count(*) from pg_opfamily where oid >= 16384;
