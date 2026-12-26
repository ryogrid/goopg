-- The functions that list the files of one directory of the cluster.
select * from pg_ls_tmpdir();
select count(*) from pg_ls_tmpdir((select oid from pg_tablespace where spcname = 'pg_default'));
select count(*) from pg_ls_tmpdir(1);
explain (costs off) select name from pg_ls_tmpdir() where size > 0;
select count(*) > 0 as files, min(size) > 0 as sizes, count(modification) = count(*) as times,
       count(*) filter (where name = 'archive_status') as directories
from pg_ls_waldir();
select count(*) from pg_ls_archive_statusdir();
