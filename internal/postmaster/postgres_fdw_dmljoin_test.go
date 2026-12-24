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
		`\plan DELETE FROM t1 USING vj WHERE t1.id = vj.id RETURNING vj.*, t1.id`,
		`DELETE FROM t1 USING vj WHERE t1.id = vj.id RETURNING vj.*, t1.id`,
	},
	"a RIGHT or FULL join is not made an anti join": {
		`\plan DELETE FROM t1 USING (SELECT x.id FROM t2 x FULL JOIN t3 y ON x.id = y.id WHERE y.id IS NULL) s WHERE t1.id = s.id`,
		`DELETE FROM t1 USING (SELECT x.id FROM t2 x FULL JOIN t3 y ON x.id = y.id WHERE y.id IS NULL) s WHERE t1.id = s.id`,
	},
	"the joins that the server is asked about come in another order": {
		`\plan UPDATE t1 SET b = d FROM t2 JOIN t3 ON t2.w = t3.id WHERE t1.id = t2.id RETURNING d, w, t1.id`,
		`UPDATE t1 SET b = d FROM t2 JOIN t3 ON t2.w = t3.id WHERE t1.id = t2.id RETURNING d, w, t1.id`,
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
	"the columns of a row are fetched, not the row": {
		`\plan UPDATE nulls SET y = coalesce(o.x, -1) FROM nulls o WHERE nulls.x IS NOT DISTINCT FROM o.x RETURNING nulls, o, o IS NULL, nulls.x`,
		`UPDATE nulls SET y = coalesce(o.x, -1) FROM nulls o WHERE nulls.x IS NOT DISTINCT FROM o.x RETURNING nulls, o, o IS NULL, nulls.x`,
		`\plan UPDATE t1 SET b = nulls::text FROM nulls WHERE t1.id = coalesce(nulls.x, 2) RETURNING t1.id, t1.b, nulls`,
		`UPDATE t1 SET b = nulls::text FROM nulls WHERE t1.id = coalesce(nulls.x, 2) RETURNING t1.id, t1.b, nulls`,
		`\plan UPDATE t1 SET a = localf(t2.a) FROM t2 WHERE t1.id = t2.id AND t2.w < 4 RETURNING t2, t1`,
		`UPDATE t1 SET a = localf(t2.a) FROM t2 WHERE t1.id = t2.id AND t2.w < 4 RETURNING t2, t1`,
		`\plan UPDATE t1 SET b = t2.c FROM t2 WHERE t1.id = t2.id AND t2.w < 4 RETURNING t2.w, t2, t1`,
		`UPDATE t1 SET b = t2.c FROM t2 WHERE t1.id = t2.id AND t2.w < 4 RETURNING t2.w, t2, t1`,
		`\plan DELETE FROM nulls USING nulls o WHERE nulls.x IS NOT DISTINCT FROM o.x RETURNING nulls, o, o IS NULL, nulls IS NULL`,
		`DELETE FROM nulls USING nulls o WHERE nulls.x IS NOT DISTINCT FROM o.x RETURNING nulls, o, o IS NULL, nulls IS NULL`,
	},
	"only the columns of a subquery's table that are used are fetched": {
		`DELETE FROM t1 WHERE id IN (SELECT id FROM t2)`,
		`DELETE FROM t1 WHERE EXISTS (SELECT 1 FROM t2 WHERE t2.id = t1.id AND t2.a > 0) RETURNING id`,
		`UPDATE t1 SET a = 9 WHERE NOT EXISTS (SELECT 1 FROM t2 WHERE t2.id = t1.id)`,
		`DELETE FROM t1 USING t2 WHERE t1.id = t2.id AND EXISTS (SELECT 1 FROM t3 WHERE t3.id = t2.w AND t3.a > 0)`,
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
		`\plan UPDATE t1 SET b = o.b || o.id FROM t1 o WHERE t1.id = o.id + 1`,
		`\plan DELETE FROM nulls USING nulls o WHERE nulls.x IS NOT DISTINCT FROM o.x AND localf(coalesce(o.x, 1)) = 2 RETURNING nulls, o, o IS NULL, nulls IS NULL`,
		`\plan UPDATE t1 SET a = (SELECT max(a) FROM loc) FROM t2 WHERE t1.id = t2.id AND t2.a = (SELECT min(a) FROM loc) RETURNING t1.id, t1.a, t2.a`,
		`\plan DELETE FROM t1 USING t2 WHERE t1.id = t2.id AND t2.w > (SELECT count(*) FROM loc) RETURNING t2.w`,
		`\plan DELETE FROM t1 USING t2, t3 WHERE t1.id = t2.id AND t2.w = t3.id AND localf(t3.a) = t1.a + 1`,
		`\plan DELETE FROM gen USING t2 WHERE gen.a = t2.w AND t2.w = 1 RETURNING gen.*, t2.w`,
		`DELETE FROM gen USING t2 WHERE gen.a = t2.w AND t2.w = 1 RETURNING gen.*, t2.w`,
		`\plan DELETE FROM loc USING t1, t2 WHERE t1.id = t2.id AND t2.w = loc.a RETURNING loc.*, t2.c, t1.b`,
		`DELETE FROM loc USING t1, t2 WHERE t1.id = t2.id AND t2.w = loc.a RETURNING loc.*, t2.c, t1.b`,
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
	fdwCursorRE   = regexp.MustCompile(`(DECLARE|FETCH \d+ FROM|CLOSE) c\d+\b`)
	fdwPreparedRE = regexp.MustCompile(`pgsql_fdw_prep_\d+`)
)

// tidyFdwDMLJoin leaves out the numbers of cursors, which the scans of a foreign
// join's local plan take too in PostgreSQL, and those of prepared statements,
// which go on through the session.
func tidyFdwDMLJoin(reply string) string {
	reply = fdwCursorRE.ReplaceAllString(reply, "$1 cN")
	return fdwPreparedRE.ReplaceAllString(reply, "prep")
}
