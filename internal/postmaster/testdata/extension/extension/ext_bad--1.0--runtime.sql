
CREATE FUNCTION ext_bad_g() RETURNS int LANGUAGE sql AS $$ SELECT 1 $$;
-- why
SELECT 1/0;
