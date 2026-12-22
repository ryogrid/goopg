CREATE FUNCTION ext_c_f() RETURNS text LANGUAGE sql AS $$ SELECT @extschema:ext_b@.ext_b_f() || @extschema:ext_a@.ext_a_f() $$;
CREATE FUNCTION ext_c_path() RETURNS text LANGUAGE sql AS $$ SELECT 'path' $$;
