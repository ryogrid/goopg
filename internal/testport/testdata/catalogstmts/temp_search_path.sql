set search_path = 'pg_temp';
begin; select current_schema() ~ 'pg_temp' as is_temp_schema; prepare transaction 'x1';
begin; select current_schema() ~ 'pg_temp' as is_temp_schema; commit;
select current_schemas(false)::text ~ 'pg_temp', current_schemas(true)::text ~ 'pg_temp';
\restart
select current_schemas(true)::text, current_schema();
set search_path = pg_temp, public; select current_schema() ~ 'pg_temp_\d'; select current_schemas(true)::text ~ '{pg_catalog,pg_temp_\d+,public}';
set search_path = public, pg_temp; select current_schema(); select current_schemas(true)::text ~ '{pg_catalog,public,pg_temp_\d+}';
select regexp_replace(current_schemas(false)::text, '\d+', 'N');
\restart
select current_schemas(true), current_schemas(false); create temp table tt(a int);
select regexp_replace(current_schemas(true)::text, '\d+', 'N'), current_schemas(false);
