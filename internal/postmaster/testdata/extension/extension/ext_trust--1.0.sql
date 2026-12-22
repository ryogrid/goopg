CREATE FOREIGN DATA WRAPPER ext_trust_w;
CREATE FUNCTION ext_trust_f() RETURNS name LANGUAGE sql AS $$ SELECT current_user $$;
