package postmaster

import (
	"os"
	"testing"
)

// fdwJoinDiffers lists the steps whose output is not PostgreSQL's. The rows are
// the same but where the reason says so.
var fdwJoinDiffers = differs(map[string][]string{
	"goopg does not inline SQL functions": {
		`\plan SELECT x.b, y.c FROM t1 x JOIN t2 y ON x.id = y.id WHERE odd(x.a)`, `SELECT x.b, y.c FROM t1 x JOIN t2 y ON x.id = y.id WHERE odd(x.a)`,
		`\plan SELECT x.id, y.c FROM t1 x LEFT JOIN t2 y ON odd(x.id) AND x.id = y.id`, `SELECT x.id, y.c FROM t1 x LEFT JOIN t2 y ON odd(x.id) AND x.id = y.id`,
	},
	"a hashed subquery is planned before the columns of the outer query are known, and its scan starts later": {
		`SELECT x.id FROM t1 x WHERE x.id NOT IN (SELECT y.id FROM t2 y)`,
	},
	"another order of the conditions, the columns or the relations' numbers; subqueries under an outer join keep their parentheses": {
		`SELECT x.id, y.c FROM t1 x FULL JOIN t2 y ON x.id = y.a AND x.b = 'no'`,
		`SELECT x.id, s.c, s.d FROM t1 x LEFT JOIN (SELECT y.a, y.c, z.d FROM t2 y JOIN t3 z ON z.id = y.id) s ON x.id = s.a`,
		`SELECT x.id, s.c FROM t1 x LEFT JOIN (SELECT y.a, y.c FROM t2 y LEFT JOIN t3 z ON z.id = y.id) s ON x.id = s.a`,
		`SELECT id, x.a, y.c FROM t1 x FULL JOIN t2 y USING (id)`,
		`SELECT x.id FROM t1 x JOIN t2 y ON x.id = y.id WHERE EXISTS (SELECT 1 FROM t2 r LEFT JOIN t3 s ON r.a = s.id WHERE r.id = x.id AND s.a = 1)`,
	},
	"all columns of a subquery are fetched": {
		`\plan SELECT x.id, y.c FROM (SELECT * FROM t1 WHERE a > 1) x FULL JOIN (SELECT * FROM t2 WHERE a < 3) y ON x.id = y.id`,
		`SELECT x.id, y.c FROM (SELECT * FROM t1 WHERE a > 1) x FULL JOIN (SELECT * FROM t2 WHERE a < 3) y ON x.id = y.id`,
		`SELECT x.id, w3.c, w3.d FROM t1 x LEFT JOIN w3 ON x.id = w3.a`,
	},
	"goopg does not reduce this FULL join": {
		`SELECT x.id, z.id FROM t1 y FULL JOIN t2 x ON y.id = x.id, t3 z WHERE z.d IS NOT NULL AND x.a = z.a`,
	},
	"another plan": {
		`SELECT x.id, l.a FROM t1 x FULL JOIN loc l ON x.id = l.a`,
		`SELECT id, x.a FROM t1 x FULL JOIN t2 y USING (id) FULL JOIN t3 z USING (id) WHERE id > 5`,
		`SELECT x.id, s FROM t1 x LEFT JOIN (SELECT y.a, z.d FROM t2 y JOIN t3 z ON z.id = y.id) s ON x.id = s.a WHERE x.id < 4`,
		`SELECT r.id, s.id FROM (SELECT y.id FROM t2 y JOIN t3 z ON z.id = y.id WHERE y.a > 0) r FULL JOIN (SELECT y.id FROM t2 y LEFT JOIN t3 z ON z.id = y.a WHERE z.d IS NOT NULL) s ON r.id = s.id`,
		`SELECT x.id, y.v FROM t1 x LEFT JOIN t2 z ON x.id = z.id LEFT JOIN (SELECT a, min(v) AS v FROM t1 GROUP BY a) y ON y.a = z.a WHERE x.b <> 'b2'`,
		`SELECT x.id, w4.id FROM t1 x FULL JOIN w4 ON x.id = w4.a`,
	},
	"the columns of a row are fetched, not the row": {
		`SELECT x, y.id FROM t1 x FULL JOIN t2 y ON x.id = y.a WHERE x.id < 3 OR x.id IS NULL`,
		`SELECT x, y FROM t1 x LEFT JOIN t2 y ON x.id = y.id WHERE x.id < 3`,
		`SELECT y IS NULL, y.* IS NULL, x.id FROM t1 x LEFT JOIN t2 y ON x.id = y.id WHERE x.id < 3`,
		`SELECT x.id FROM t1 x LEFT JOIN t2 y ON x.id = y.id WHERE x.id < 5 FOR UPDATE OF x`,
	},
	"and the row locks are checked again here, without effect": {
		`\plan SELECT x.id FROM t1 x JOIN t2 y ON x.id = y.id WHERE x.id < 5 FOR UPDATE`, `SELECT x.id FROM t1 x JOIN t2 y ON x.id = y.id WHERE x.id < 5 FOR UPDATE`,
		`\plan SELECT x.id FROM t1 x JOIN t2 y ON x.id = y.id WHERE x.id < 5 FOR SHARE OF y`, `SELECT x.id FROM t1 x JOIN t2 y ON x.id = y.id WHERE x.id < 5 FOR SHARE OF y`,
	},
	"goopg's tableoid is not NULL for the missing row of an outer join, of local tables too: a wrong result": {
		`SELECT x.id, y.ctid IS NULL, x.tableoid::regclass, y.tableoid::regclass FROM t1 x LEFT JOIN t2 y ON x.id = y.id WHERE x.id < 3`,
	},
	"the scans end in another order": {
		`SELECT x.id FROM t1 x WHERE NOT EXISTS (SELECT 1 FROM t2 y WHERE y.id = x.id)`,
		`SELECT x.id, n FROM t1 x LEFT JOIN nulls n ON x.id = coalesce(n.x, 2) WHERE x.id < 4`,
		`SELECT n IS NULL, n::text IS NULL, x.id FROM t1 x LEFT JOIN nulls n ON x.id = coalesce(n.x, 2) WHERE x.id < 4`,
	},
	"a constant is not carried over to the other side of an equality": {
		`SELECT l.a, (SELECT y.c FROM t1 x JOIN t2 y ON x.id = y.id WHERE x.id = l.a) FROM loc l`,
		`\ext SELECT x.id, y.c FROM t1 x JOIN t2 y ON x.id = y.id WHERE x.id = $1::int | 4`, `EXECUTE j(2)`, `EXECUTE j(4)`,
	},
	"goopg checks the condition on the outer row above the subquery": {
		`SELECT l.a FROM loc l WHERE l.a = 9 OR NOT EXISTS (SELECT 1 FROM t1 x LEFT JOIN t2 y ON x.id <> y.a AND y.w > (SELECT min(a) FROM loc) WHERE l.a + x.id < 0)`,
		`SELECT l.a, s.n FROM loc l CROSS JOIN LATERAL (SELECT x.id AS n FROM t1 x JOIN t2 y ON x.id = y.id WHERE x.a = l.a OFFSET 0) s`,
	},
	"the columns are in another order": {
		`\plan SELECT w1.c, z.d FROM w1 JOIN t3 z ON w1.id = z.id`, `SELECT w1.c, z.d FROM w1 JOIN t3 z ON w1.id = z.id`,
	},
})

// TestPostgresFdwJoin runs joins of foreign tables like TestPostgresFdwScan. To
// record PostgreSQL's replies:
//
//	GOOPG_PGFDW_ORACLE=$(scripts/pgfdw-oracle.sh bindir) go test ./internal/postmaster -run TestPostgresFdwJoin
func TestPostgresFdwJoin(t *testing.T) {
	runFdwScriptTest(t, "testdata/postgres_fdw_join", fdwJoinDiffers, nil)
}

// runFdwScriptTest runs base.sql with the tables of base_remote.sql on the
// remote server, and compares with base.txt. tidy, if not nil, changes a reply
// before that, and before it is recorded.
func runFdwScriptTest(t *testing.T, base string, differs map[string]string, tidy func(string) string) {
	t.Helper()
	oracle := os.Getenv("GOOPG_PGFDW_ORACLE")
	remote := startRemote(t, localInstallBin(t))
	setup, err := os.ReadFile(base + "_remote.sql")
	if err != nil {
		t.Fatal(err)
	}
	remote.Exec(t, string(setup))
	addr := ""
	if oracle != "" {
		addr = startFdwOracle(t, oracle)
	} else {
		addr = startFdwCluster(t)
	}
	l := connectLocal(t, addr)
	createServer(l, remote.Port(), "s1", "", false)
	createServer(l, remote.Port(), "s2", "", false)
	steps := runFdwScript(t, l, remote, base+".sql")
	for i := range steps {
		if tidy != nil {
			steps[i].reply = tidy(steps[i].reply)
		}
	}
	if oracle != "" {
		if err := os.WriteFile(base+".txt", []byte(formatFdwSteps(steps)), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	compareFdwSteps(t, steps, base+".txt", differs)
}
