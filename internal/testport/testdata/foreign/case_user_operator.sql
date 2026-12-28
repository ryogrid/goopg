-- CASE, NULLIF and IS DISTINCT FROM with an operator = of a user stay here
set client_min_messages=warning;
create extension postgres_fdw;
DO $$ BEGIN
  EXECUTE format('CREATE SERVER lb FOREIGN DATA WRAPPER postgres_fdw OPTIONS (host ''127.0.0.1'', port %L, dbname %L)', current_setting('port'), current_database());
  EXECUTE format('CREATE USER MAPPING FOR CURRENT_USER SERVER lb OPTIONS (user %L, password_required ''false'')', current_user);
END $$;
create schema rn; set search_path=rn; create domain fd as text; create function fe(fd,fd) returns boolean as 'select lower($1::text) = lower($2::text)' language sql immutable; create operator = (procedure = fe, leftarg = fd, rightarg = fd);
create table l (id int, f fd); insert into l values (1,'a'),(2,'B'),(3,null); create foreign table ft (id int, f fd) server lb options (schema_name 'rn', table_name 'l');
select id, case f when 'A'::fd then 1 when 'b'::fd then 2 else 0 end, nullif(f, 'A'::fd), f is distinct from 'A'::fd from ft where case f when 'A'::fd then true when 'b'::fd then true end and nullif(f, 'c'::fd) is not null and f is distinct from 'x'::fd order by 1;
explain (verbose, costs off) select id from ft where case f when 'A'::fd then true end;
explain (verbose, costs off) select id from ft where nullif(f, 'A'::fd) is null;
explain (verbose, costs off) select id from ft where f is distinct from 'A'::fd;
