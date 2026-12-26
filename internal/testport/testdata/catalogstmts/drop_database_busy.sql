create database busy;
\setenv PGDATABASE busy
\setenv PGHOST :HOST
\setenv PGPORT :PORT
\setenv PGUSER :USER
\! (psql -X -q -c 'select pg_sleep(2)' > /dev/null) & sleep 1
drop database busy;
create database busy;
\! (psql -X -q -c 'select pg_sleep(20)' > /dev/null 2>&1) & sleep 1
drop database busy;
create database busy2 template busy;
drop database busy with (force);
select count(*) from pg_database where datname like 'busy%';
