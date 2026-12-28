-- P18-178: time and timetz of a foreign table
create extension postgres_fdw; do $$ begin execute format('create server s foreign data wrapper postgres_fdw options (host %L, port %L, dbname %L)', '127.0.0.1', current_setting('port'), current_database()); execute format('create user mapping for current_user server s options (user %L)', current_user); end $$;
set timezone = 'America/New_York';
create table a(t time, z timetz); insert into a values ('05:00', '10:00+00'), ('05:00', '05:00-05'), ('10:00', '10:00+00'), (null, null);
create foreign table fa(t time, z timetz) server s options (table_name 'a');
explain (verbose, costs off) select * from fa where t = z; select * from fa where t = z;
explain (verbose, costs off) select * from fa where z = '05:00'::time; select * from fa where z = '05:00'::time;
explain (verbose, costs off) select t::timetz from fa where t::timetz = z; select t::timetz, z::time from fa where t::timetz = z;
explain (verbose, costs off) select * from fa where z::time = '05:00'; explain (verbose, costs off) update fa set z = t where t = '10:00'; update fa set z = t where t = '10:00'; select * from a;
insert into fa(z) values ('07:00'::time); select * from fa order by z; explain (verbose, costs off) select max(t::timetz) from fa; select max(t::timetz) from fa; select x.t, y.z from fa x join fa y on x.t = y.z;
