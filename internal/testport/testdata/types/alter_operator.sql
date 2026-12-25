-- ALTER OPERATOR ... SET SCHEMA and OWNER TO.
\set VERBOSITY terse
create schema x;
create operator public.<+> (leftarg=int, rightarg=int, function=int4pl);
create operator x.<+> (leftarg=int, rightarg=int, function=int4mi);
create view vo as select 5 <+> 3 as v;
alter operator <+> (int, int) set schema x;
alter operator <+> (int, bigint) set schema x;
drop operator x.<+> (int, int);
alter operator <+> (int, int) set schema x;
select 5 operator(x.<+>) 3;
select 5 <+> 3;
select * from vo;
select pg_get_viewdef('vo');
alter operator x.<+> (int, int) owner to nobody;
alter operator x.<+> (int, int) rename to foo;
drop schema x;
