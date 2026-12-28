package testport

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/cluster"
	"github.com/goopg/goopg/internal/testutil/pgcluster"
)

// TestPort_CatalogIndexesUnderParallelDDL: sessions that create and drop objects at the
// same time split the same pages of the system catalogs' indexes. No statement fails,
// and PostgreSQL finds every index in order and with the rows of its table. P17-270.
func TestPort_CatalogIndexesUnderParallelDDL(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping concurrency test in short mode")
	}
	repo := repoRoot(t)
	binDir := filepath.Join(repo, "postgres", "local_install", "bin")
	dir := filepath.Join(t.TempDir(), "data")
	n, err := cluster.New("catalog-index-writers", cluster.Options{RepoRoot: repo, DataDir: dir, StartupWait: 60 * time.Second, ShutdownWait: 30 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if err := n.Init(); err != nil {
		t.Fatal(err)
	}
	if err := n.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = n.Stop(cluster.ShutdownImmediate) }()
	const sessions, objects = 12, 60
	var wg sync.WaitGroup
	for s := range sessions {
		wg.Go(func() {
			var sql strings.Builder
			for i := range objects {
				name := fmt.Sprintf("cr_%d_%d", s, i)
				fmt.Fprintf(&sql, "CREATE TABLE %s (aaaaaaaa int PRIMARY KEY, bbbbbbbb text DEFAULT 'x', cccccccc numeric, dddddddd int, eeeeeeee int);\n", name)
				switch i % 6 {
				case 0:
					fmt.Fprintf(&sql, "DROP TABLE %s;\n", name)
				case 1:
					fmt.Fprintf(&sql, "CREATE VIEW %s_v AS SELECT * FROM %[1]s;\n", name)
				case 2:
					fmt.Fprintf(&sql, "CREATE FUNCTION %s_f(int) RETURNS int LANGUAGE sql AS 'SELECT $1';\n", name)
				case 3:
					fmt.Fprintf(&sql, "ALTER TABLE %s ADD COLUMN ffffffff int, DROP COLUMN cccccccc;\n", name)
				}
			}
			file := filepath.Join(t.TempDir(), "ddl.sql")
			if err := os.WriteFile(file, []byte(sql.String()), 0o600); err != nil {
				t.Error(err)
				return
			}
			res, err := n.PSQLTimeout(3*time.Minute, "-X", "-q", "-v", "ON_ERROR_STOP=1", "-d", "postgres", "-f", file)
			if err != nil || res.ExitCode != 0 {
				t.Errorf("session %d: %v %s", s, err, res.Stderr)
			}
		})
	}
	wg.Wait()
	if err := n.Stop(cluster.ShutdownFast); err != nil {
		t.Fatal(err)
	}

	pgcluster.Available(t, binDir)
	pg, err := pgcluster.OpenExisting("catalog-index-writers-pg", pgcluster.Options{RepoRoot: repo, DataDir: dir, User: "postgres", StartupWait: 60 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pg.Stop() }()
	if err := pg.Start(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := pg.WaitReady(ctx, 60*time.Second); err != nil {
		t.Fatal(err)
	}
	// Every row that a sequential scan finds must be found by its key in each index.
	for _, tc := range []struct{ table, keys string }{
		{"pg_attribute", "attrelid, attname"}, {"pg_attribute", "attrelid, attnum"},
		{"pg_class", "oid"}, {"pg_class", "relname, relnamespace"},
		{"pg_type", "oid"}, {"pg_type", "typname, typnamespace"},
		{"pg_index", "indexrelid"}, {"pg_index", "indrelid"},
		{"pg_attrdef", "oid"}, {"pg_attrdef", "adrelid, adnum"},
		{"pg_proc", "oid"}, {"pg_proc", "proname, proargtypes, pronamespace"},
		{"pg_rewrite", "oid"}, {"pg_rewrite", "ev_class, rulename"},
	} {
		got := pgQueryColumn(t, pg, fmt.Sprintf(`BEGIN ISOLATION LEVEL REPEATABLE READ; -- the temporary table of the session before goes meanwhile
			SET enable_indexscan = off; SET enable_indexonlyscan = off; SET enable_bitmapscan = off;
			CREATE TEMP TABLE rows AS SELECT ctid AS tid, %[2]s FROM %[1]s;
			RESET ALL; SET enable_seqscan = off; SET enable_hashjoin = off; SET enable_mergejoin = off; SET enable_material = off;
			SELECT count(*) || ' of ' || (SELECT count(*) FROM rows) FROM rows CROSS JOIN LATERAL
				(SELECT ctid FROM %[1]s c WHERE (%[3]s) = (rows.%[4]s) AND c.ctid = rows.tid OFFSET 0) found`, tc.table, tc.keys, "c."+strings.ReplaceAll(tc.keys, ", ", ", c."), strings.ReplaceAll(tc.keys, ", ", ", rows.")))
		found, all, _ := strings.Cut(got[len(got)-1], " of ")
		if found != all || all == "0" {
			t.Errorf("%s (%s): the index finds %s rows of %s", tc.table, tc.keys, found, all)
		}
	}
}
