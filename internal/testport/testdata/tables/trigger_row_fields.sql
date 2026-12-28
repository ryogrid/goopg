-- A field of NEW or OLD that a trigger function sets, in the whole row
CREATE TABLE t (id int, v text, w int);
CREATE FUNCTION f() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 RAISE NOTICE '%: old % new %', TG_OP, old, new;
 new.v = new.v || '!'; RAISE NOTICE '%', new;
 SELECT 7 INTO new.w; RAISE NOTICE '%', new::text;
 SELECT 8, new.v || '?' INTO new.w, new.v; RAISE NOTICE '% %', new.*::text, (SELECT x.w FROM (SELECT new.*) x);
 IF TG_OP <> 'INSERT' THEN old.v = 'changed'; RAISE NOTICE '%', old; END IF;
 RETURN new;
END $$;
CREATE TRIGGER t1 BEFORE INSERT OR UPDATE OR DELETE ON t FOR EACH ROW EXECUTE FUNCTION f();
INSERT INTO t VALUES (1, 'a'), (2, NULL);
UPDATE t SET id = id + 10;
-- NEW is a row when a field of it was set, so the row is deleted
DELETE FROM t WHERE id = 11;
SELECT * FROM t;
CREATE OR REPLACE FUNCTION f() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN new; END $$;
DELETE FROM t;
SELECT * FROM t;
-- The key of a partitioned table
CREATE TABLE p (a int, c text) PARTITION BY LIST (a);
CREATE TABLE p1 PARTITION OF p FOR VALUES IN (1);
INSERT INTO p VALUES (1, 'x');
CREATE FUNCTION move() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN new.a = new.a + 1; RETURN new; END $$;
CREATE TRIGGER p1 BEFORE UPDATE OR DELETE ON p FOR EACH ROW EXECUTE FUNCTION move();
UPDATE p SET c = 'y';
CREATE TABLE p2 PARTITION OF p FOR VALUES IN (2);
UPDATE p SET c = 'y';
SELECT tableoid::regclass, * FROM p;
