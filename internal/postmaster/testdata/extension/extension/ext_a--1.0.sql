\echo Use "CREATE EXTENSION ext_a" to load this file. \quit
CREATE FUNCTION ext_a_f() RETURNS text LANGUAGE sql AS $$ SELECT 'a; b' $$;
