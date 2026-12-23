package postmaster

import (
	"regexp"
	"strings"
	"testing"
)

// fdwDMLJoinDiffers is like fdwScanDiffers. A step of \changes, which shows what
// a statement did to the remote tables, must never be here.
var fdwDMLJoinDiffers = differs(map[string][]string{
	"a subquery or a view in FROM takes no number of its own": {
		`\plan UPDATE t1 SET b = s.d FROM (SELECT x.id, y.d FROM t2 x JOIN t3 y ON x.w = y.id) s WHERE t1.id = s.id RETURNING t1.id, s.d`,
		`UPDATE t1 SET b = s.d FROM (SELECT x.id, y.d FROM t2 x JOIN t3 y ON x.w = y.id) s WHERE t1.id = s.id RETURNING t1.id, s.d`,
		`\plan UPDATE t1 SET b = s.d FROM (SELECT x.id, y.d FROM t2 x LEFT JOIN t3 y ON x.w = y.id) s WHERE t1.id = s.id RETURNING t1.id, s.d, s`,
		`UPDATE t1 SET b = s.d FROM (SELECT x.id, y.d FROM t2 x LEFT JOIN t3 y ON x.w = y.id) s WHERE t1.id = s.id RETURNING t1.id, s.d, s`,
		`\plan DELETE FROM t1 USING (SELECT id, a FROM t2 WHERE a > 0) s WHERE t1.id = s.id RETURNING s.*, t1.id`,
		`DELETE FROM t1 USING (SELECT id, a FROM t2 WHERE a > 0) s WHERE t1.id = s.id RETURNING s.*, t1.id`,
		`\plan DELETE FROM t1 USING vj WHERE t1.id = vj.id RETURNING vj.*, t1.id`,
		`DELETE FROM t1 USING vj WHERE t1.id = vj.id RETURNING vj.*, t1.id`,
	},
	"a join takes no number": {
		`\plan DELETE FROM t1 USING (t2 LEFT JOIN t3 ON t2.id = t3.id) LEFT JOIN t3 z ON z.id = t2.w AND t3.d IS NULL WHERE t1.id = t2.id AND t1.a = t2.a RETURNING t1.id, t3.d, z.d`,
		`DELETE FROM t1 USING (t2 LEFT JOIN t3 ON t2.id = t3.id) LEFT JOIN t3 z ON z.id = t2.w AND t3.d IS NULL WHERE t1.id = t2.id AND t1.a = t2.a RETURNING t1.id, t3.d, z.d`,
	},
	"a condition in WHERE on the nullable side of an outer join is checked above all joins": {
		`\plan DELETE FROM t1 USING (SELECT x.id, y.d FROM t2 x LEFT JOIN t3 y ON x.id = y.id AND x.a = 1) s WHERE t1.id = s.id AND s.d IS NULL`,
		`DELETE FROM t1 USING (SELECT x.id, y.d FROM t2 x LEFT JOIN t3 y ON x.id = y.id AND x.a = 1) s WHERE t1.id = s.id AND s.d IS NULL`,
		`\plan DELETE FROM t1 USING vl WHERE t1.id = vl.id AND vl.d IS NULL`,
		`DELETE FROM t1 USING vl WHERE t1.id = vl.id AND vl.d IS NULL`,
	},
	"a RIGHT or FULL join is not made an anti join": {
		`\plan DELETE FROM t1 USING (SELECT x.id FROM t2 x FULL JOIN t3 y ON x.id = y.id WHERE y.id IS NULL) s WHERE t1.id = s.id`,
		`DELETE FROM t1 USING (SELECT x.id FROM t2 x FULL JOIN t3 y ON x.id = y.id WHERE y.id IS NULL) s WHERE t1.id = s.id`,
	},
	"the joins that the server is asked about come in another order": {
		`\plan UPDATE t1 SET b = d FROM t2 JOIN t3 ON t2.w = t3.id WHERE t1.id = t2.id RETURNING d, w, t1.id`,
		`UPDATE t1 SET b = d FROM t2 JOIN t3 ON t2.w = t3.id WHERE t1.id = t2.id RETURNING d, w, t1.id`,
		`\plan DELETE FROM t1 USING t2 LEFT JOIN t3 ON t2.w = t3.id WHERE t1.id = t2.id RETURNING d, w, t1.id`,
		`DELETE FROM t1 USING t2 LEFT JOIN t3 ON t2.w = t3.id WHERE t1.id = t2.id RETURNING d, w, t1.id`,
	},
	"goopg groups on the server here": {
		`\plan DELETE FROM t1 USING (SELECT max(id) AS m FROM t2 GROUP BY a) s WHERE t1.id = s.m RETURNING s.m, t1.id`,
		`DELETE FROM t1 USING (SELECT max(id) AS m FROM t2 GROUP BY a) s WHERE t1.id = s.m RETURNING s.m, t1.id`,
	},
	"a view's table has another number, and columns of the table that the view does not have are returned, of local tables too": {
		`\plan UPDATE v1 SET vb = t2.c || va FROM t2 WHERE v1.vid = t2.id AND t2.w > 1 RETURNING v1.*, t2.w`,
		`UPDATE v1 SET vb = t2.c || va FROM t2 WHERE v1.vid = t2.id AND t2.w > 1 RETURNING v1.*, t2.w`,
		`\plan DELETE FROM v1 USING t2 WHERE v1.vid = t2.id AND t2.a > 0 RETURNING vid, t2.*, v1`,
		`DELETE FROM v1 USING t2 WHERE v1.vid = t2.id AND t2.a > 0 RETURNING vid, t2.*, v1`,
	},
	"a view's table has another number": {
		`\plan UPDATE vchk SET b = t2.c FROM t2 WHERE vchk.id = t2.id AND t2.w < 4`,
		`UPDATE vchk SET b = t2.c FROM t2 WHERE vchk.id = t2.id AND t2.w < 4`,
		`\plan UPDATE vchk SET a = t2.w FROM t2 WHERE vchk.id = t2.id RETURNING vchk.id`,
		`UPDATE vchk SET a = t2.w FROM t2 WHERE vchk.id = t2.id RETURNING vchk.id`,
	},
	"tableoid and ctid of the target are those of the row; the original returns 0 and an invalid ctid from a join": {
		`\plan UPDATE t1 SET b = t2.c FROM t2 WHERE t1.id = t2.id AND t2.w < 4 RETURNING t1.tableoid::regclass, t2.tableoid::regclass, t2.id`,
		`UPDATE t1 SET b = t2.c FROM t2 WHERE t1.id = t2.id AND t2.w < 4 RETURNING t1.tableoid::regclass, t2.tableoid::regclass, t2.id`,
		`\plan DELETE FROM t1 USING t2 WHERE t1.id = t2.id AND t2.w < 4 RETURNING t1 IS NULL, t2 IS NOT NULL, t1.ctid = '(0,2)'`,
		`DELETE FROM t1 USING t2 WHERE t1.id = t2.id AND t2.w < 4 RETURNING t1 IS NULL, t2 IS NOT NULL, t1.ctid = '(0,2)'`,
	},
	"a subquery in RETURNING makes all columns come back": {
		`\plan DELETE FROM t1 USING t2 WHERE t1.id = t2.id AND t2.w < 4 RETURNING t2.id, (SELECT b FROM loc WHERE loc.a = t2.w)`,
		`DELETE FROM t1 USING t2 WHERE t1.id = t2.id AND t2.w < 4 RETURNING t2.id, (SELECT b FROM loc WHERE loc.a = t2.w)`,
	},
	"the columns of a row are fetched, not the row": {
		`\plan UPDATE t1 SET b = t2.c FROM t2 WHERE t1.id = t2.id AND t2.w < 4 RETURNING t2.w, t2, t1`,
		`UPDATE t1 SET b = t2.c FROM t2 WHERE t1.id = t2.id AND t2.w < 4 RETURNING t2.w, t2, t1`,
		`\plan DELETE FROM nulls USING nulls o WHERE nulls.x IS NOT DISTINCT FROM o.x RETURNING nulls, o, o IS NULL, nulls IS NULL`,
		`DELETE FROM nulls USING nulls o WHERE nulls.x IS NOT DISTINCT FROM o.x RETURNING nulls, o, o IS NULL, nulls IS NULL`,
		`\plan UPDATE t1 SET b = t3.d FROM t2, t3 WHERE t1.id = t2.id AND t2.w = t3.id RETURNING t3.d, t2.w, t1.id`,
		`UPDATE t1 SET b = t3.d FROM t2, t3 WHERE t1.id = t2.id AND t2.w = t3.id RETURNING t3.d, t2.w, t1.id`,
	},
	"only the columns of a subquery's table that are used are fetched": {
		`\plan DELETE FROM t1 WHERE id IN (SELECT id FROM t2)`,
		`DELETE FROM t1 WHERE id IN (SELECT id FROM t2)`,
		`\plan DELETE FROM t1 WHERE EXISTS (SELECT 1 FROM t2 WHERE t2.id = t1.id AND t2.a > 0) RETURNING id`,
		`DELETE FROM t1 WHERE EXISTS (SELECT 1 FROM t2 WHERE t2.id = t1.id AND t2.a > 0) RETURNING id`,
		`\plan UPDATE t1 SET a = 9 WHERE NOT EXISTS (SELECT 1 FROM t2 WHERE t2.id = t1.id)`,
		`UPDATE t1 SET a = 9 WHERE NOT EXISTS (SELECT 1 FROM t2 WHERE t2.id = t1.id)`,
		`\plan DELETE FROM t1 USING t2 WHERE t1.id = t2.id AND EXISTS (SELECT 1 FROM t3 WHERE t3.id = t2.w AND t3.a > 0)`,
		`DELETE FROM t1 USING t2 WHERE t1.id = t2.id AND EXISTS (SELECT 1 FROM t3 WHERE t3.id = t2.w AND t3.a > 0)`,
		`\plan UPDATE t1 SET b = t2.c FROM t2 WHERE t1.id = t2.id AND t1.a IN (SELECT a FROM t3 WHERE d < 'd3') RETURNING t1.id, t2.id`,
		`UPDATE t1 SET b = t2.c FROM t2 WHERE t1.id = t2.id AND t1.a IN (SELECT a FROM t3 WHERE d < 'd3') RETURNING t1.id, t2.id`,
	},
	"a function is not evaluated while planning": {
		`\plan UPDATE nulls SET y = localf(1) FROM nulls o WHERE nulls.x IS NOT DISTINCT FROM o.x RETURNING nulls, o, o IS NULL, nulls.x`,
		`UPDATE nulls SET y = localf(1) FROM nulls o WHERE nulls.x IS NOT DISTINCT FROM o.x RETURNING nulls, o, o IS NULL, nulls.x`,
	},
	"a NULL parameter is not made a constant": {
		`\plan EXECUTE up(NULL, 'q')`,
		`EXECUTE up(NULL, 'q')`,
	},
	"another plan or way to write it, of local tables too": {
		`\plan DELETE FROM nulls USING nulls o WHERE nulls.x IS NOT DISTINCT FROM o.x AND localf(coalesce(o.x, 1)) = 2 RETURNING nulls, o, o IS NULL, nulls IS NULL`,
		`\plan UPDATE t1 SET a = (SELECT max(a) FROM loc) FROM t2 WHERE t1.id = t2.id AND t2.a = (SELECT min(a) FROM loc) RETURNING t1.id, t1.a, t2.a`,
		`\plan DELETE FROM t1 USING t2 WHERE t1.id = t2.id AND t2.w > (SELECT count(*) FROM loc) RETURNING t2.w`,
		`\plan DELETE FROM t1 USING t2, t3 WHERE t1.id = t2.id AND t2.w = t3.id AND localf(t3.a) = t1.a + 1`,
		`\plan DELETE FROM gen USING t2 WHERE gen.a = t2.w AND t2.w = 1 RETURNING gen.*, t2.w`,
		`DELETE FROM gen USING t2 WHERE gen.a = t2.w AND t2.w = 1 RETURNING gen.*, t2.w`,
		`\plan DELETE FROM loc USING t1, t2 WHERE t1.id = t2.id AND t2.w = loc.a RETURNING loc.*, t2.c, t1.b`,
		`DELETE FROM loc USING t1, t2 WHERE t1.id = t2.id AND t2.w = loc.a RETURNING loc.*, t2.c, t1.b`,
		`\plan WITH u AS (UPDATE t1 SET b = t2.c FROM t2 WHERE t1.id = t2.id AND t2.w < 4 RETURNING t1.id, t2.w) SELECT u.id, u.w, loc.b FROM u LEFT JOIN loc ON loc.a = u.w ORDER BY 1`,
		`EXPLAIN (VERBOSE, COSTS OFF, FORMAT JSON) UPDATE t1 SET b = t2.c FROM t2 WHERE t1.id = t2.id RETURNING t2.w`,
	},
	"the scans end in another order": {
		`UPDATE t1 SET b = o2.c FROM o2 WHERE t1.id = o2.id AND o2.w < 4 RETURNING t1.id, o2.c`,
	},
})

// TestPostgresFdwDMLJoin runs UPDATE ... FROM and DELETE ... USING on foreign
// tables like TestPostgresFdwJoin.
func TestPostgresFdwDMLJoin(t *testing.T) {
	for step := range fdwDMLJoinDiffers {
		if strings.HasPrefix(step, `\changes`) {
			t.Errorf("a wrong change of data cannot be accepted: %s", step)
		}
	}
	runFdwScriptTest(t, "testdata/postgres_fdw_dmljoin", fdwDMLJoinDiffers, tidyFdwDMLJoin)
}

var (
	fdwLockedJoinRE   = regexp.MustCompile(`SELECT .*? FROM (.* FOR UPDATE OF r\d+)`)
	fdwInnerUniqueRE  = regexp.MustCompile(`(?m)^= *Inner Unique: true\n`)
	fdwCursorRE       = regexp.MustCompile(`(DECLARE|FETCH \d+ FROM|CLOSE) c\d+\b`)
	fdwPreparedRE     = regexp.MustCompile(`pgsql_fdw_prep_\d+`)
	fdwJoinRelationRE = regexp.MustCompile(`^= *Relations: `)
)

// tidyFdwDMLJoin leaves out what always differs. goopg fetches the columns of a
// row where PostgreSQL fetches the row, and has no local plan of a foreign join,
// which PostgreSQL keeps for EvalPlanQual and whose scans take cursor numbers.
// Prepared statements are numbered through the session.
func tidyFdwDMLJoin(reply string) string {
	reply = fdwLockedJoinRE.ReplaceAllString(fdwInnerUniqueRE.ReplaceAllString(reply, ""), "SELECT ... FROM $1")
	reply = fdwCursorRE.ReplaceAllString(reply, "$1 cN")
	reply = fdwPreparedRE.ReplaceAllString(reply, "prep")
	var out []string
	skip := 0 // the indentation of what belongs to the foreign join
	for _, line := range strings.Split(reply, "\n") {
		body := strings.TrimLeft(strings.TrimPrefix(line, "="), " ")
		indent := len(line) - len(body)
		if skip > 0 && indent == skip && strings.HasPrefix(body, "->") || skip > 0 && indent > skip {
			continue
		}
		if indent < skip {
			skip = 0
		}
		if fdwJoinRelationRE.MatchString(line) {
			skip = indent
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}
