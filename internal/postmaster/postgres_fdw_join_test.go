package postmaster

import (
	"os"
	"regexp"
	"testing"
)

// fdwJoinDiffers lists the steps whose output is not PostgreSQL's. The rows are
// the same but where the reason says so.
var fdwJoinDiffers = differs(map[string][]string{
	"PostgreSQL compares the two values of one class itself": {
		`SELECT x.a, y.c FROM t1 x JOIN t2 y ON x.id = y.id WHERE x.id = (SELECT 7) AND y.id = (SELECT 8)`,
	},
	"a hashed subquery is planned before the columns of the outer query are known, and its scan starts later": {
		`SELECT x.id FROM t1 x WHERE x.id NOT IN (SELECT y.id FROM t2 y)`,
	},
	"another order of the conditions, the columns or the relations' numbers; subqueries under an outer join keep their parentheses": {
		`SELECT x.id, s.c FROM t1 x LEFT JOIN (SELECT y.a, y.c FROM t2 y LEFT JOIN t3 z ON z.id = y.id) s ON x.id = s.a`,
		`SELECT x.id FROM t1 x JOIN t2 y ON x.id = y.id WHERE EXISTS (SELECT 1 FROM t2 r LEFT JOIN t3 s ON r.a = s.id WHERE r.id = x.id AND s.a = 1)`,
	},
	"all columns of a subquery are fetched": {
		`\plan SELECT x.id, y.c FROM (SELECT * FROM t1 WHERE a > 1) x FULL JOIN (SELECT * FROM t2 WHERE a < 3) y ON x.id = y.id`,
		`SELECT x.id, y.c FROM (SELECT * FROM t1 WHERE a > 1) x FULL JOIN (SELECT * FROM t2 WHERE a < 3) y ON x.id = y.id`,
	},
	"another order of a subquery's columns, or other numbers of the relations": {
		`\plan SELECT x.id, s.c FROM t1 x LEFT JOIN (SELECT id, a, c, w FROM t2 y WHERE EXISTS (SELECT 1 FROM t3 z WHERE z.id = y.id)) s ON x.id = s.id`,
		`SELECT x.id, s.c FROM t1 x LEFT JOIN (SELECT id, a, c, w FROM t2 y WHERE EXISTS (SELECT 1 FROM t3 z WHERE z.id = y.id)) s ON x.id = s.id`,
		`SELECT s.w, x.id FROM t1 x LEFT JOIN (SELECT id, a, c, w FROM t2) s ON x.id = s.id AND s.a > 0 WHERE s.c IS NULL OR s.c < 'c1'`,
	},
	"a column of a subquery that only a condition above the outer join reads is fetched": {
		`SELECT x.id FROM t1 x LEFT JOIN (SELECT id, w FROM t2) s ON x.id = s.id WHERE odd(s.w) OR s.w IS NULL`,
	},
	"only one side of an equality above the join is fetched": {
		`SELECT x.id FROM t1 x JOIN t2 y ON x.id = y.id WHERE x.id IN (SELECT r.id FROM t2 r JOIN t3 s ON r.id = s.id) ORDER BY x.id LIMIT 5`,
	},
	"another plan": {
		`SELECT x.id, y.id FROM t1 x FULL JOIN t2 y ON x.id = y.a WHERE x.tableoid IS NULL OR y.tableoid IS NULL ORDER BY 1, 2`,
		`SELECT x.id, l.a FROM t1 x FULL JOIN loc l ON x.id = l.a`,
		`SELECT id, x.a FROM t1 x FULL JOIN t2 y USING (id) FULL JOIN t3 z USING (id) WHERE id > 5`,
		`SELECT x.id, s FROM t1 x LEFT JOIN (SELECT y.a, z.d FROM t2 y JOIN t3 z ON z.id = y.id) s ON x.id = s.a WHERE x.id < 4`,
		`SELECT r.id, s.id FROM (SELECT y.id FROM t2 y JOIN t3 z ON z.id = y.id WHERE y.a > 0) r FULL JOIN (SELECT y.id FROM t2 y LEFT JOIN t3 z ON z.id = y.a WHERE z.d IS NOT NULL) s ON r.id = s.id`,
		`SELECT x.id, y.v FROM t1 x LEFT JOIN t2 z ON x.id = z.id LEFT JOIN (SELECT a, min(v) AS v FROM t1 GROUP BY a) y ON y.a = z.a WHERE x.b <> 'b2'`,
		`SELECT x.id, w4.id FROM t1 x FULL JOIN w4 ON x.id = w4.a`,
	},
	"the columns of a row are fetched, not the row": {
		`SELECT y IS NULL, y.* IS NULL, x.id FROM t1 x LEFT JOIN t2 y ON x.id = y.id WHERE x.id < 3`,
	},
	"a LockRows node and the local join are missing: one scan answers the query": {
		`SELECT x.id FROM t1 x WHERE x.id < 5 AND EXISTS (SELECT 1 FROM t2 y WHERE y.id = x.id) FOR UPDATE`,
	},
	"the tableoid of a table that no outer join misses is a constant here, not a column of the remote query": {
		`SELECT x.id, y.ctid IS NULL, x.tableoid::regclass, y.tableoid::regclass FROM t1 x LEFT JOIN t2 y ON x.id = y.id WHERE x.id < 3`,
	},
	"the scans start or end in another order": {
		`SELECT x.id, s.c FROM t1 x, LATERAL (SELECT c FROM t2 y WHERE y.id = x.id OFFSET 0) s WHERE x.a = 1`,
		`SELECT x.id, s.n, z.d FROM t1 x LEFT JOIN LATERAL (SELECT count(*) AS n FROM t2 y WHERE y.a = x.id) s ON s.n > 0 JOIN t3 z ON z.id = x.id WHERE x.id < 9`,
		`SELECT x.id, s.c FROM t1 x JOIN t3 z ON z.id = x.id, LATERAL (SELECT y.c FROM t2 y WHERE y.a = z.a ORDER BY y.id DESC LIMIT 1) s WHERE x.id < 9`,
		`SELECT x.id, g.k, y.c FROM t1 x, LATERAL generate_series(1, x.a) g(k), t2 y WHERE y.id = g.k AND x.id < 9`,
		`SELECT x.id, y.id FROM t1 x FULL JOIN (t2 y CROSS JOIN LATERAL (SELECT y.a + 1 AS k OFFSET 0) s) ON x.id = s.k WHERE x.id < 5 OR y.id < 5`,
		`SELECT x.id, s FROM t1 x LEFT JOIN (SELECT id, w FROM t2) s ON x.id = s.id WHERE x.id < 5`,
		`SELECT x.id FROM t1 x WHERE NOT EXISTS (SELECT 1 FROM t2 y WHERE y.id = x.id)`,
		`SELECT x.id, n FROM t1 x LEFT JOIN nulls n ON x.id = coalesce(n.x, 2) WHERE x.id < 4`,
		`SELECT n IS NULL, n::text IS NULL, x.id FROM t1 x LEFT JOIN nulls n ON x.id = coalesce(n.x, 2) WHERE x.id < 4`,
	},
	"goopg checks the condition on the outer row above the subquery": {
		`SELECT l.a FROM loc l WHERE l.a = 9 OR NOT EXISTS (SELECT 1 FROM t1 x LEFT JOIN t2 y ON x.id <> y.a AND y.w > (SELECT min(a) FROM loc) WHERE l.a + x.id < 0)`,
	},
	"an output that nobody reads is planned like the others": {
		`SELECT x.id, (SELECT y.a FROM (SELECT y.c AS a) q) FROM t1 x JOIN t2 y ON x.id = y.id`,
	},
	"an aggregate of this level that a subquery holds is computed here": {
		`SELECT count(*), (SELECT max(x.a) FROM loc LIMIT 1) FROM t1 x JOIN t2 y ON x.id = y.id`,
		`SELECT x.id FROM t1 x JOIN t2 y ON x.id = y.id GROUP BY x.id HAVING (SELECT max(y.w) FROM loc LIMIT 1) > 2 ORDER BY 1`,
	},
	"the join is ordered by the other side of the equality": {
		`SELECT y.id AS a, x.id FROM t1 x JOIN t2 y ON x.id = y.id ORDER BY a`,
	},
	"the sort key is shown as another member of its class": {
		`\plan SELECT 1 FROM t1 x, (t2 y JOIN t3 z ON y.id = z.id) JOIN t2 w ON w.id = y.id WHERE x.id = w.id`,
	},
	"an equality of two columns of one table is sent as it is written, not in the order of its class": {
		`\plan SELECT 1 FROM t1 x, (SELECT y.id FROM t2 y JOIN t3 z ON y.id = z.id WHERE y.id = z.a) s WHERE x.id = s.id AND x.a = s.id`,
		`SELECT x.b FROM t1 x, (SELECT y.id FROM t2 y JOIN t3 z ON y.id = z.id WHERE y.id = z.a) s WHERE x.id = s.id AND x.a = s.id`,
		`\plan SELECT x.a, y.c FROM t1 x JOIN t2 y ON x.id = y.id WHERE x.a = x.id`,
		`SELECT x.a, y.c FROM t1 x JOIN t2 y ON x.id = y.id WHERE x.a = x.id`,
	},
	"a LATERAL subquery that reads two tables of a join is not joined on the server": {
		`SELECT x.id, z.d FROM t1 x JOIN t3 z ON x.id = z.id JOIN LATERAL (SELECT c, a FROM t2 WHERE t2.id = x.a) y ON y.a = z.a ORDER BY z.a`,
	},
})

// TestPostgresFdwJoin runs joins of foreign tables like TestPostgresFdwScan. To
// record PostgreSQL's replies:
//
//	GOOPG_PGFDW_ORACLE=$(scripts/pgfdw-oracle.sh bindir) go test ./internal/postmaster -run TestPostgresFdwJoin
func TestPostgresFdwJoin(t *testing.T) {
	// The tableoid in a remote query.
	oid := regexp.MustCompile(`THEN [0-9]{5} END`)
	runFdwScriptTest(t, "testdata/postgres_fdw_join", fdwJoinDiffers, func(reply string) string {
		return oid.ReplaceAllString(reply, "THEN <oid> END")
	})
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
