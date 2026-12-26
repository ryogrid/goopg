-- names that need quotes, options, hidden names and owners
create schema tsz; create text search dictionary tsz."My D" (template = simple, accept = 1);
create text search dictionary tsz.d2 (template = simple, accept = '1');
create text search dictionary tsz.d2 (template = simple, "Accept" = false);
select dictinitoption from pg_ts_dict where dictnamespace = 'tsz'::regnamespace;
select get_current_ts_config(), pg_typeof(get_current_ts_config());
create text search configuration tsz.c2 (copy = english); alter text search configuration tsz.c2 alter mapping for asciiword with tsz."My D";
set default_text_search_config = 'tsz.c2'; show default_text_search_config; select to_tsvector('The Dogs'), get_current_ts_config();
create role tsr; create text search dictionary d (template = simple); alter text search dictionary d owner to tsr;
select dictowner::regrole from pg_ts_dict where dictname='d'; select classid::regclass, deptype from pg_shdepend where refobjid = 'tsr'::regrole;
drop role tsr;
alter text search dictionary d owner to postgres; drop role tsr;
create role tsr; create text search configuration c (parser = default); alter text search configuration c owner to tsr;
drop role tsr; select cfgowner::regrole from pg_ts_config where cfgname = 'c'; alter text search configuration c owner to tsr; drop owned by tsr; select count(*) from pg_ts_config where cfgname = 'c'; drop role tsr;
