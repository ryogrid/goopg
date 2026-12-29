# Values out of line while rows change: none is left when its row is gone, and none is
# removed that a snapshot can still read.

setup
{
CREATE TABLE tv (id int PRIMARY KEY, n int, a text);
ALTER TABLE tv ALTER a SET STORAGE EXTERNAL;
INSERT INTO tv VALUES (1, 0, repeat('a', 5000)), (2, 0, repeat('b', 5000));
CREATE FUNCTION tv_values() RETURNS TABLE (vals bigint, chunks bigint, deleted bigint) LANGUAGE plpgsql AS $$
BEGIN
  RETURN QUERY EXECUTE 'SELECT count(DISTINCT chunk_id), count(*), count(*) FILTER (WHERE xmax <> 0) FROM ' ||
    (SELECT reltoastrelid::regclass FROM pg_class WHERE oid = 'tv'::regclass);
END $$;
}
teardown { DROP TABLE tv; DROP FUNCTION tv_values; }

session a
step ab { BEGIN; }
step an { UPDATE tv SET n = n + 1 WHERE id = 1; }
step aa { UPDATE tv SET a = repeat('c', 7000) WHERE id = 1; }
step ad { DELETE FROM tv WHERE id = 1; }
step ai { INSERT INTO tv VALUES (3, 0, repeat('d', 5000)); }
step ac { COMMIT; }
step ar { ROLLBACK; }

session b
step ba { UPDATE tv SET a = repeat('e', 9000) WHERE id = 1; }
step bk { UPDATE tv SET id = 5, a = repeat('e', 9000) WHERE id = 1; }
step bi { INSERT INTO tv VALUES (3, 9, repeat('f', 9000)) ON CONFLICT (id) DO UPDATE SET a = excluded.a; }
step bn { INSERT INTO tv VALUES (3, 9, repeat('f', 9000)) ON CONFLICT DO NOTHING; }

session o
step ob { BEGIN ISOLATION LEVEL REPEATABLE READ; }
step or { SELECT id, n, length(a), left(a, 1) AS a FROM tv ORDER BY id; }
step oc { COMMIT; }

session v
step vac { VACUUM tv; }
step r { SELECT id, n, length(a), left(a, 1) AS a FROM tv ORDER BY id; }
step t { SELECT * FROM tv_values(); }

permutation ab an ba ac t vac t r
permutation ab an ba ar t vac t r
permutation ab aa ba ac t vac t r
permutation ab aa ba ar t vac t r
permutation ab ad ba ac t vac t r
permutation ab an bk ac t vac t r
permutation ab ai bi ac t vac t r
permutation ab ai bi ar t vac t r
permutation ab ai bn ac t vac t r
permutation ob or aa vac or t oc or vac t
permutation ob or ad vac or t oc or vac t
