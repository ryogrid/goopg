CREATE FUNCTION ext_b_f() RETURNS text LANGUAGE sql AS $$ SELECT @extschema:ext_a@.ext_a_f() || ' b' $$;
