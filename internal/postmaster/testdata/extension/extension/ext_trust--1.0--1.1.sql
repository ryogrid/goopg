CREATE FUNCTION ext_trust_g() RETURNS name LANGUAGE sql AS $$ SELECT current_user $$;
