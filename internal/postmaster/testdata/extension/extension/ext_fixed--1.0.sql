-- the comment is for the function; the quotes are part of the names
CREATE FUNCTION @extschema@.ext_fixed_f() RETURNS text
  LANGUAGE sql AS $$ SELECT 'in @extschema@' $$;
ALTER FUNCTION ext_fixed_f() OWNER TO @extowner@;
