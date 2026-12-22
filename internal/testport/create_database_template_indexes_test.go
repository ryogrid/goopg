package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_CreateDatabaseTemplateWithIndexes: CREATE DATABASE ... TEMPLATE
// copies a template whose tables carry a primary key, a unique index and
// NOT NULL / CHECK constraints. PG copies every relation file and catalog row
// of the template (CreateDatabaseUsingWalLog / FileCopy, dbcommands.c), so
// the copy answers index scans, enforces the keys and constraints, and keeps
// doing so after a restart. goopg refused any template holding an index
// (0A000), and its table copy dropped the constraints. M0149-0029a
// (recovery/t/032_relfilenode_reuse.pl copies such a template). The PG 18.3
// arm is the oracle.
func TestPort_CreateDatabaseTemplateWithIndexes(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	tmpl := `CREATE TABLE large (id int PRIMARY KEY, dataa text, datab text);
INSERT INTO large SELECT g, g::text, 1 FROM generate_series(1, 4000) g;
CREATE UNIQUE INDEX large_dataa ON large (dataa);
CREATE TABLE small (a int NOT NULL CHECK (a > 0));
INSERT INTO small VALUES (1)`
	probes := []string{
		`SELECT datab, count(*) FROM large GROUP BY 1 ORDER BY 1`,
		`SET enable_seqscan = off; SELECT dataa FROM large WHERE id = 7; SELECT id FROM large WHERE dataa = '123'`,
		`SELECT c.relname, i.indisprimary, i.indisunique FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid JOIN pg_class t ON t.oid = i.indrelid WHERE t.relname = 'large' ORDER BY 1`,
		`SELECT conname, contype FROM pg_constraint c JOIN pg_class t ON t.oid = c.conrelid WHERE t.relname IN ('large', 'small') ORDER BY 1`,
	}
	failing := []string{
		`INSERT INTO large VALUES (5, 'x', 'y')`,
		`INSERT INTO large VALUES (5000, '123', 'y')`,
		`INSERT INTO small VALUES (0)`,
		`INSERT INTO small VALUES (NULL)`,
	}
	results := map[string][]string{}
	for _, kind := range pgAndGoopg {
		t.Run(kind.name, func(t *testing.T) {
			n := kind.new(t, repo, "n")
			n.Start()
			n.SafePSQL("postgres", "CREATE DATABASE tmpl")
			n.SafePSQL("tmpl", tmpl)
			n.SafePSQL("postgres", "CREATE DATABASE cdb TEMPLATE tmpl")
			var got []string
			observe := func(label string) {
				for _, q := range probes {
					got = append(got, label+": "+n.SafePSQL("cdb", q))
				}
				for _, q := range failing {
					_, stderr, exit := n.PSQLExit("cdb", q)
					if exit == 0 {
						t.Errorf("%s: %s succeeded, want an error", label, q)
					}
					got = append(got, label+": "+stderr)
				}
			}
			observe("copy")
			n.SafePSQL("cdb", "INSERT INTO large VALUES (5001, 'n', 'y'); UPDATE large SET datab = 2 WHERE id <= 10")
			n.Restart()
			observe("after restart")
			got = append(got, n.SafePSQL("cdb", "SET enable_seqscan = off; SELECT dataa FROM large WHERE id = 5001; SELECT datab, count(*) FROM large GROUP BY 1 ORDER BY 1"))
			got = append(got, n.SafePSQL("tmpl", "SELECT count(*) FROM large"))
			results[kind.name] = got
		})
	}
	pg, g := results["pg18"], results["goopg"]
	if pg == nil || g == nil {
		return
	}
	if len(pg) != len(g) {
		t.Fatalf("result count: goopg %d, PG %d", len(g), len(pg))
	}
	for i := range pg {
		if g[i] != pg[i] {
			t.Errorf("step %d:\ngoopg:\n%s\nPG 18.3:\n%s", i, g[i], pg[i])
		}
	}
}
