-- Rules and languages as rows of pg_rewrite and pg_language. The actions are
-- not compared: goopg keeps them as they were written.
create table t (a int primary key, b text); create table log (a int, w text); create view v as select a, b from t;
create rule r1 as on insert to t do also insert into log values (new.a, 'ins');
create rule r2 as on update to t where old.a <> new.a do also (insert into log values (old.a, 'upd'); notify foo);
create rule r3 as on delete to t do instead nothing;
create rule v_ins as on insert to v do instead insert into t values (new.a, new.b) returning a, b;
create or replace rule r1 as on insert to t do also insert into log values (new.a, 'ins2');
create rule r1 as on insert to t do nothing;
create rule bad as on insert to nope do nothing;
create rule "_RETURN" as on insert to t do instead nothing;
create schema s; create table s."T x" ("A b" int); create rule "R x" as on insert to s."T x" where new."A b" > 5 do instead insert into log values (new."A b", 'big');
create rule gone as on insert to log do also nothing; drop rule gone on log;
create rule dis as on insert to log do instead nothing; alter table log disable rule dis;
create rule ren as on update to log do instead nothing; alter rule ren on log rename to renamed; alter table log enable replica rule renamed;
comment on rule "R x" on s."T x" is 'c1'; comment on rule r1 on t is 'c2';
drop rule "_RETURN" on v;
alter rule "_RETURN" on v rename to x;
alter rule r1 on t rename to r3;
alter rule nope on t rename to x;
drop rule nope on t;
drop rule if exists nope on t;
begin; drop rule dis on log; create rule n as on insert to log do nothing; alter table log enable always rule renamed; rollback;
create language plfoo handler plpgsql_call_handler; create trusted language plbar handler plpgsql_call_handler inline plpgsql_inline_handler validator plpgsql_validator; create language plgone handler plpgsql_call_handler; drop language plgone;
create language plfoo handler plpgsql_call_handler;
\restart
select ev_class::regclass, rulename, ev_type, ev_enabled, is_instead, obj_description(oid, 'pg_rewrite') from pg_rewrite where ev_class >= 16384 and rulename <> '_RETURN' order by 1, 2;
select relname, relhasrules from pg_class where relname in ('t', 'log', 'v', 'T x') order by 1;
select pg_get_ruledef(oid) from pg_rewrite where rulename in ('r3', 'dis', 'renamed') order by rulename;
create table cp (a int); create rule a as on insert to cp do instead nothing; copy (insert into cp values (1)) to stdout;
select lanname, lanispl, lanpltrusted, lanplcallfoid::regproc, laninline::regproc, lanvalidator::regproc from pg_language order by 1;
drop language plbar; drop rule r3 on t;
drop language plbar;
select lanname from pg_language order by 1;
drop table t cascade;
select count(*) from pg_rewrite where rulename in ('r1', 'r2', 'v_ins');
