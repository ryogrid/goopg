create schema vd; create table vd.t(a int); create view vd.v as select a from vd.t; create view "Pub V" as select 1 as x;
select pg_get_viewdef('v'); select pg_get_viewdef('vd.v'); select pg_get_viewdef('"Pub V"'); select pg_get_viewdef('vd.t'); select pg_get_viewdef('vd.zz'); set search_path = vd;
select pg_get_viewdef('v'), pg_get_viewdef('v', true); select pg_get_viewdef(1); drop schema vd cascade; drop view public."Pub V";
