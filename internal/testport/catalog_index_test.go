package testport

import (
	"fmt"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// catalogIndexMisses returns, for each btree index of a system catalog, how many
// rows a search for their keys does not find. Run it on PostgreSQL: goopg reads its
// catalogs without their indexes.
func catalogIndexMisses(n *tapnode.Node, db string) string {
	return n.SafePSQL(db, `DO $$ DECLARE r record; cols text; keys text; same text; missing bigint; BEGIN
CREATE TEMP TABLE misses (idx text, n bigint);
SET LOCAL enable_hashjoin = off; SET LOCAL enable_mergejoin = off; SET LOCAL enable_material = off; SET LOCAL enable_bitmapscan = off;
FOR r IN SELECT i.indexrelid::regclass::text idx, i.indrelid, i.indrelid::regclass::text tab, i.indkey::int2[] k
  FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid WHERE c.relam = 403 AND i.indrelid < 16384 LOOP
  SELECT string_agg(format('%I c%s', attname, o), ','), string_agg(o::text, ','), string_agg(format('d.%I = t.c%s', attname, o), ' AND ')
    INTO cols, keys, same FROM unnest(r.k) WITH ORDINALITY u(a, o) JOIN pg_attribute ON attrelid = r.indrelid AND attnum = a;
  SET LOCAL enable_seqscan = on; SET LOCAL enable_indexscan = off; SET LOCAL enable_indexonlyscan = off;
  EXECUTE format('CREATE TEMP TABLE rows ON COMMIT DROP AS SELECT %s, count(*) n FROM %s GROUP BY %s', cols, r.tab, keys);
  SET LOCAL enable_seqscan = off; SET LOCAL enable_indexscan = on;
  EXECUTE format('SELECT sum(n - m) FROM (SELECT n, (SELECT count(*) FROM %s d WHERE %s) m FROM rows t) x', r.tab, same) INTO missing;
  DROP TABLE rows;
  IF missing > 0 THEN INSERT INTO misses VALUES (r.idx, missing); END IF;
END LOOP; END $$;
SELECT string_agg(idx || ' ' || n, ',' ORDER BY idx) FROM misses`)
}

// TestPort_CatalogIndexesForPostgres: PostgreSQL finds each catalog row through
// each index, also where rows with the same key fill more than a page.
func TestPort_CatalogIndexesForPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "catidx")
	n.Start()
	var ddl strings.Builder
	for i := range 150 {
		fmt.Fprintf(&ddl, "CREATE TABLE t%[1]d (a int PRIMARY KEY, b text DEFAULT 'x' UNIQUE, c int CHECK (c > 0));", i)
		if i%3 == 0 {
			fmt.Fprintf(&ddl, "ALTER TABLE t%d ADD COLUMN d int; DROP TABLE t%d;", i, i/2)
		}
	}
	n.SafePSQL("postgres", ddl.String())
	n.Stop("fast")
	back := tapnode.ColdStartPG(t, n, "back")
	for _, db := range []string{"postgres", "template1"} {
		if got := catalogIndexMisses(back, db); got != "" {
			t.Errorf("%s: rows not found through their index: %s", db, got)
		}
	}
}
