-- Text search dictionaries and configurations: the statements of tsearchcmds.c and the
-- rows that initdb makes.
\dF
\dFd
\dFp
\dFt
\dF+ english
\dFp+
\dFd+ simple
\dFt+ simple
select count(*), sum(hashtext(x::text)::int8) from pg_ts_config x;
select count(*), sum(hashtext(x::text)::int8) from pg_ts_dict x;
select count(*), sum(hashtext(x::text)::int8) from pg_ts_config_map x;
select count(*), sum(hashtext(x::text)::int8) from pg_ts_template x;
select count(*), sum(hashtext(x::text)::int8) from pg_ts_parser x;
create schema tsa; create schema tsb; set search_path = tsa, public;
create text search dictionary d1 (template = simple);
do $$ begin create text search dictionary d1 (template = simple); exception when unique_violation then raise notice '%', sqlerrm; end $$;
create text search dictionary "D1" (template = pg_catalog.simple, accept = false);
create text search dictionary d2 (template = nosuch);
create text search dictionary d2 (template = tsa.simple);
create text search dictionary d2 (accept = false);
create text search dictionary d2 (template = simple, foo = 1);
create text search dictionary nosuch.d2 (template = simple);
alter text search dictionary d1 rename to "D1";
alter text search dictionary d1 rename to d3;
create text search dictionary tsb.d3 (template = simple);
alter text search dictionary d3 set schema tsb;
alter text search dictionary d3 set schema nosuch;
alter text search dictionary d3 set schema tsa;
alter text search dictionary d3 (accept = false);
alter text search dictionary d3 (accept);
alter text search dictionary d3 (foo = 3);
alter text search dictionary nosuch (accept);
alter text search dictionary nosuch.x rename to y;
drop text search dictionary simple;
drop text search configuration simple;
drop text search configuration nosuch.x;
drop text search configuration if exists nosuch.x;
create text search configuration c1 (copy = english);
do $$ begin create text search configuration c1 (copy = english); exception when unique_violation then raise notice '%', sqlerrm; end $$;
create text search configuration c2 (parser = nosuch);
create text search configuration c2 (parser = default, copy = simple);
create text search configuration c2 (parser = default, foo = simple);
create text search configuration c2;
create text search configuration c2 ();
create text search configuration c2 (copy = nosuch);
create text search configuration c2 (copy = pg_catalog.simple);
create text search configuration "C2" (parser = pg_catalog."default");
alter text search configuration c1 rename to c2;
alter text search configuration c1 rename to c3;
create text search configuration tsb.c3 (parser = "default");
alter text search configuration c3 set schema tsb;
alter text search configuration c3 alter mapping for asciiword, word with d3, simple;
do $$ begin alter text search configuration c3 add mapping for asciiword with d3; exception when unique_violation then raise notice '%', sqlerrm; end $$;
alter text search configuration c3 add mapping for asciiword with nosuch;
alter text search configuration c3 add mapping for nosuch with nosuch;
alter text search configuration c3 drop mapping for asciiword, asciiword;
alter text search configuration c3 drop mapping for asciiword;
alter text search configuration c3 drop mapping if exists for asciiword;
alter text search configuration c3 alter mapping for word replace simple with english_stem;
alter text search configuration c3 alter mapping replace simple with tsa."D1";
alter text search configuration nosuch add mapping for word with d3;
select c.cfgname, n.nspname, t.alias, m.mapseqno, m.mapdict::regdictionary from pg_ts_config c join pg_namespace n on n.oid = cfgnamespace join pg_ts_config_map m on m.mapcfg = c.oid join ts_token_type('default') t on t.tokid = m.maptokentype where c.oid >= 16384 order by 1,2,m.maptokentype,4;
select dictname, nspname, dicttemplate, dictinitoption from pg_ts_dict join pg_namespace n on n.oid = dictnamespace where pg_ts_dict.oid >= 16384 order by 1,2;
drop text search dictionary d3;
drop text search dictionary d3 cascade;
drop text search configuration c3, "C2";
create role tsr;
alter text search configuration c2 owner to tsr;
alter text search dictionary "D1" owner to tsr;
alter text search dictionary "D1" owner to nosuch;
select cfgname, cfgowner::regrole from pg_ts_config where oid >= 16384 order by 1;
select dictname, dictowner::regrole from pg_ts_dict where oid >= 16384 order by 1;
select count(*), sum(hashtext(x::text)) from pg_ts_config x where oid < 16384;
select count(*), sum(hashtext(x::text)) from pg_ts_dict x where oid < 16384;
select count(*), sum(hashtext(x::text)) from pg_ts_config_map x where mapcfg < 16384;
select * from pg_ts_template; select * from pg_ts_parser;
select pg_ts_dict_is_visible(3765), pg_ts_config_is_visible(3748), pg_ts_parser_is_visible(3722), pg_ts_template_is_visible(3727), pg_ts_dict_is_visible(1);
create text search configuration tsa.simple (parser = "default");
select pg_ts_config_is_visible(oid), oid::regconfig, oid::regconfig::text from pg_ts_config where cfgname = 'simple' order by oid;
set search_path = tsa, pg_catalog;
select pg_ts_config_is_visible(oid), oid::regconfig, oid::regconfig::text from pg_ts_config where cfgname = 'simple' order by oid;
reset search_path;
show default_text_search_config;
set default_text_search_config = german; show default_text_search_config;
set default_text_search_config = 'tsa.c2'; show default_text_search_config;
set default_text_search_config = nosuch;
reset default_text_search_config;
select get_current_ts_config();
drop schema tsa cascade; drop schema tsb cascade; drop role tsr;
create text search dictionary d ("template" = 'simple', "StopWords" = english);
create text search dictionary d (template = simple, accept);
create text search configuration c (parser = default, copy = );
create text search configuration c (parser);
alter text search configuration simple add mapping for word;
select * from ts_token_type('nosuch');
select alias from ts_token_type(3722) order by tokid limit 2;
\dF
\dFd
\dFp
\dFt
\dF+ english
create text search dictionary d (template = simple, accept = maybe);
create text search dictionary d (template = simple, accept = 1, accept = off);
create text search dictionary d (template = simple, accept = 2);
create text search dictionary d (template = simple, "Accept" = 'ON', nosuch = 1);
create text search dictionary d (template = simple, accept = 'ON');
create text search dictionary d (template = simple, accept = 0);
alter text search dictionary d (accept = maybe);
alter text search dictionary d (language = english);
alter text search dictionary d (accept = off);
create text search dictionary d2 (template = snowball);
create text search dictionary d2 (template = snowball, language = nosuch);
create text search dictionary d2 (template = snowball, language = 'Finnish');
create text search dictionary d3 (template = synonym);
create text search dictionary d3 (template = ispell);
create text search dictionary d3 (template = thesaurus, dictionary = simple);
create text search dictionary d3 (template = synonym, casesensitive = 'x');
drop text search configuration if exists nosuch.x, nosuch;
drop text search dictionary if exists nosuch.x, nosuch, d, d2;
select dictname, dictinitoption from pg_ts_dict where oid >= 16384;
