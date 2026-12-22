package postmaster

import "testing"

// fdwUpperDiffers lists the steps whose output is not PostgreSQL's. The rows are
// the same but where the reason says so.
var fdwUpperDiffers = differs(map[string][]string{
	"goopg keeps a condition on an InitPlan alone in HAVING, and carries no constant to the other side of an equality": {
		`SELECT a, count(*) FROM t1 GROUP BY a HAVING NOT exists(SELECT 1 FROM loc WHERE a > 100) AND count(*) > 1 ORDER BY a`,
		`SELECT l.a, y.id, z.id FROM loc l LEFT JOIN t2 y ON l.a = y.id + 100 LEFT JOIN t3 z ON coalesce(y.id, 3) = z.id WHERE l.a = 1`,
	},
	"goopg does not inline SQL functions": {
		`\plan SELECT a, count(*) FROM t1 GROUP BY a HAVING odd(count(*)::int) ORDER BY a`,
		`SELECT a, count(*) FROM t1 GROUP BY a HAVING odd(count(*)::int) ORDER BY a`,
		`\plan SELECT a FROM t1 GROUP BY a HAVING odd(sum(id)::int) AND count(*) > 1 ORDER BY a`,
		`SELECT a FROM t1 GROUP BY a HAVING odd(sum(id)::int) AND count(*) > 1 ORDER BY a`,
		`\plan SELECT odd(count(*)::int) FROM t1`,
		`SELECT odd(count(*)::int) FROM t1`,
		`\plan SELECT count(*) FROM t1 WHERE odd(id)`,
		`SELECT count(*) FROM t1 WHERE odd(id)`,
		`\plan SELECT odd(a), count(*) FROM t1 GROUP BY odd(a) ORDER BY 1`,
		`SELECT odd(a), count(*) FROM t1 GROUP BY odd(a) ORDER BY 1`,
		`\plan SELECT id FROM t1 WHERE odd(id) ORDER BY id LIMIT 3`,
		`SELECT id FROM t1 WHERE odd(id) ORDER BY id LIMIT 3`,
		`\plan SELECT id FROM t1 ORDER BY odd(id), id LIMIT 3`,
		`SELECT id FROM t1 ORDER BY odd(id), id LIMIT 3`,
		`\plan SELECT a, count(*) FROM t1 GROUP BY a HAVING odd(count(*)::int) ORDER BY a LIMIT 2`,
		`SELECT a, count(*) FROM t1 GROUP BY a HAVING odd(count(*)::int) ORDER BY a LIMIT 2`,
		`\plan SELECT sum(odd(id)::int) FROM t1`,
		`SELECT sum(odd(id)::int) FROM t1`,
	},
	"a repeated grouping key is fetched once": {
		`\plan SELECT a, a, count(*) FROM t1 GROUP BY 1, 2 ORDER BY 1`,
		`SELECT a, a, count(*) FROM t1 GROUP BY 1, 2 ORDER BY 1`,
	},
	"EXPLAIN writes the keys, the join or the place of a subplan differently for local tables too": {
		`\plan SELECT b COLLATE "C", count(*) FROM t1 WHERE id < 4 GROUP BY 1 ORDER BY 1`,
		`\plan SELECT a, sum(count(*)) OVER (ORDER BY a) FROM t1 GROUP BY a ORDER BY a`,
		`\plan SELECT count(*) FROM t1 x WHERE EXISTS (SELECT 1 FROM t2 y WHERE y.a = x.id)`,
		`\plan SELECT l.a, (SELECT count(*) + l.a FROM t1 WHERE t1.a = l.a) FROM loc l ORDER BY l.a`,
		`\plan SELECT l.a, (SELECT max(x.id) FROM t1 x WHERE x.a < l.a HAVING count(*) > l.a) FROM loc l ORDER BY l.a`,
	},
	"the columns are in another order": {
		`\plan SELECT DISTINCT count(*) FROM t1 GROUP BY a ORDER BY 1`,
		`SELECT DISTINCT count(*) FROM t1 GROUP BY a ORDER BY 1`,
	},
	"another plan of about the same cost": {
		`\plan SELECT a, generate_series(1, 2) FROM t1 GROUP BY a ORDER BY a, 2 LIMIT 3`,
		`SELECT a, generate_series(1, 2) FROM t1 GROUP BY a ORDER BY a, 2 LIMIT 3`,
		`\plan SELECT count(x.id), count(y.id) FROM t1 x FULL JOIN t2 y ON x.id = y.a`,
		`SELECT count(x.id), count(y.id) FROM t1 x FULL JOIN t2 y ON x.id = y.a`,
		`\plan SELECT a, count(*) FROM t1 GROUP BY a ORDER BY a LIMIT 2`,
		`SELECT a, count(*) FROM t1 GROUP BY a ORDER BY a LIMIT 2`,
		`\plan SELECT DISTINCT a FROM t1 ORDER BY a LIMIT 2`,
		`SELECT max(n) FROM bad`,
		`EXECUTE p(1, 2)`,
		`EXECUTE p(3, 1)`,
	},
	"the columns that only ORDER BY or a locked row needs are fetched differently": {
		`SELECT x.id, exists(SELECT 1 FROM loc WHERE a = 100) FROM t1 x JOIN t2 y ON x.id = y.id ORDER BY 1 LIMIT 2`,
		`\plan SELECT count(*) FROM (SELECT a FROM t1 ORDER BY id LIMIT 3) s`,
		`SELECT count(*) FROM (SELECT a FROM t1 ORDER BY id LIMIT 3) s`,
		`\plan SELECT id FROM t1 ORDER BY id LIMIT (SELECT min(a) + 1 FROM loc)`,
		`SELECT id FROM t1 ORDER BY id LIMIT (SELECT min(a) + 1 FROM loc)`,
		`\plan SELECT x.id FROM t1 x JOIN t2 y ON x.id = y.id ORDER BY x.id LIMIT 2 FOR UPDATE OF x`,
		`SELECT x.id FROM t1 x JOIN t2 y ON x.id = y.id ORDER BY x.id LIMIT 2 FOR UPDATE OF x`,
	},
	"the scans start or end in another order": {
		`SELECT x.a, count(*), sum(y.w) FROM t1 x JOIN t2 y ON x.id = y.id GROUP BY x.a ORDER BY x.a`,
		`SELECT x.a, count(y.id) FROM t1 x LEFT JOIN t2 y ON x.id = y.id AND y.a > 1 GROUP BY x.a ORDER BY 2, 1`,
		`SELECT count(*) FROM t1 x WHERE EXISTS (SELECT 1 FROM t2 y WHERE y.a = x.id)`,
		`SELECT count(x), count(y.*) FROM t1 x LEFT JOIN t2 y ON x.id = y.a`,
		`SELECT l.a, s.id FROM loc l, LATERAL (SELECT id FROM t1 WHERE t1.a = l.a ORDER BY id LIMIT 1) s ORDER BY l.a`,
		`SELECT count(*) FROM t1 x JOIN o1 y ON x.id = y.id`,
	},
})

// TestPostgresFdwUpper runs groupings, ORDER BY and LIMIT over foreign tables
// like TestPostgresFdwJoin, which says how to record PostgreSQL's replies.
func TestPostgresFdwUpper(t *testing.T) {
	runFdwScriptTest(t, "testdata/postgres_fdw_upper", fdwUpperDiffers, nil)
}
