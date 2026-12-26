-- Interval literals and casts with fields or a precision reach the remote server.
create extension postgres_fdw;
do $$ begin execute format('create server fdwi_lb foreign data wrapper postgres_fdw options (dbname %L, host %L, port %L)', current_database(), '127.0.0.1', current_setting('port')); end $$;
create user mapping for current_user server fdwi_lb options (user 'postgres', password_required 'false');
create table fdwi_l (id int, g interval, m interval day to minute, p interval(3), y interval year to month);
create foreign table fdwi_f (id int, g interval, m interval day to minute, p interval(3), y interval year to month) server fdwi_lb options (table_name 'fdwi_l');
insert into fdwi_f values (1, '3 04:00', '1 2:03', '1.23456', '1-2'), (2, '00:01:02.26', '1 h', '1.5', '7 years');
select * from fdwi_l order by id;
explain (verbose, costs off) select id from fdwi_f where g = '3 4'::interval day to hour;
select id from fdwi_f where g = '3 4'::interval day to hour;
explain (verbose, costs off) select id from fdwi_f where g > interval '1:2' minute to second and g < interval '1:2.27' minute to second(1);
select id from fdwi_f where g > interval '1:2' minute to second and g < interval '1:2.27' minute to second(1);
explain (verbose, costs off) select id from fdwi_f where g < interval(1) '62.26' and p > interval '1.239' second(2) and y >= interval '5' year;
select id from fdwi_f where g < interval(1) '62.26' and p > interval '1.239' second(2) and y >= interval '5' year;
-- Casts that cannot change the value are sent all the same.
explain (verbose, costs off) select id from fdwi_f where m::interval day to second > '1 day' and p::interval(4) = '1.235' and m::interval(1) > '1 h';
explain (verbose, costs off) select id from fdwi_f where g::interval hour > '1 day' and p::interval(2) = '1.24' and y::interval year = '1 year';
select id from fdwi_f where g::interval hour > '1 day' and p::interval(2) = '1.24' and y::interval year = '1 year';
explain (verbose, costs off) update fdwi_f set m = '1 2:03', p = '1.23456', g = '90'::interval minute;
