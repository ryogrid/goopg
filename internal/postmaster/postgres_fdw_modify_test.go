package postmaster

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/libpq/client"
)

const fdwModifyFile = "testdata/postgres_fdw_modify.txt"

// fdwModifyDiffers is like fdwScanDiffers. What the server stores is the same.
var fdwModifyDiffers = differs(map[string][]string{
	"EXPLAIN writes INSERT, Result and target lists differently for local tables too": {
		`EXPLAIN INSERT INTO t (a) VALUES (1)`, `EXPLAIN (VERBOSE, COSTS OFF) INSERT INTO t (a, b) VALUES (1, 'x') RETURNING a`,
		`EXPLAIN (VERBOSE, COSTS OFF) UPDATE t2 SET c = 1 WHERE localf(a) = 3 RETURNING a`,
		`\sql INSERT INTO t2 SELECT a + 200, b, c FROM t2 WHERE a < 100`, `\sql UPDATE v t2 SET vb = 'v' WHERE localf(va) = 6`,
		`EXPLAIN (VERBOSE, COSTS OFF, FORMAT JSON) UPDATE t2 SET c = 7 WHERE a = 3`,
		`EXPLAIN (VERBOSE, COSTS OFF, FORMAT JSON) INSERT INTO batch VALUES (1, 'x')`,
	},
	"a constant is converted when it is assigned, not while planning, so the error comes later": {
		`INSERT INTO t (a) VALUES (99999999999)`, `INSERT INTO t (a, c) VALUES (22, 123456789012)`,
		`UPDATE types SET ch = 'abcdef' WHERE id = 1`, `UPDATE types SET vc = 'abcdef' WHERE id = 1`,
	},
	"other words for the same error, on local tables too": {
		`UPDATE t2 SET c = l.x FROM LATERAL (SELECT t2.a + 1 AS x) l`, `UPDATE t2 x SET c = 1 FROM t2 x WHERE x.a = 1`,
		`UPDATE t2 SET c = 'x'`, `UPDATE t2 SET c = b`,
	},
	"the scans end in another order": {
		`UPDATE t2 SET c = o.a FROM t2 AS o WHERE t2.a = o.a AND o.a > 299 RETURNING t2.a, t2.c, o.a, o.c`,
	},
	"a view's table has another number, and the join condition is sent although constants imply it": {
		`UPDATE v SET vb = t2.b || 'x' FROM t2 WHERE v.va = t2.a AND t2.a = 300 RETURNING t2.a, v.va, vb, t2.b`,
		`DELETE FROM v USING t2 WHERE v.va = t2.a AND t2.a = 301 RETURNING v.*, t2.b`,
	},
	"the columns of a row are fetched, not the row": {
		`UPDATE other.t2 SET c = o.c + localf(1) FROM public.t2 o WHERE t2.a = 300 AND o.a = t2.a RETURNING t2.c`,
	},
	"permissions are checked when a scan starts, not before all of them": {`UPDATE uq SET b = 'x' FROM t WHERE t.a = 1`},
	"a subquery in RETURNING makes all columns come back": {
		`INSERT INTO t2 VALUES (302, 'x', 1) RETURNING a, (SELECT count(*) FROM loc WHERE loc.a < t2.c + 2)`,
		`DELETE FROM t2 WHERE a = 302 RETURNING a, (SELECT max(b) FROM loc WHERE loc.a = t2.c)`,
	},
	"extra_float_digits has no effect on a column, of local tables too": {
		`UPDATE types SET dd = '29.02.2020', f8 = 1.0 / 3 WHERE id = 1 RETURNING dd, f8`,
	},
	"DELETE on a local table filters what USING reads after the scan": {`DELETE FROM loc USING t2 WHERE t2.a = loc.a AND t2.a = 2`},
	"a scan closes its cursor after an error elsewhere":               {`UPDATE vc SET a = 1 WHERE a = 70`},
	"a NULL parameter is not made a constant":                         {`EXECUTE upd(110, NULL)`},
	"refused before the scan starts":                                  {`UPDATE t2 SET a = 1 WHERE CURRENT OF c`},
	"COPY has no line text or column in its context, words conversion errors its own way, and notices have no context, for local tables too": {
		"\\copy t (a, c) FROM STDIN | 4\t-4 | 5\t1000", `\copy t (a) FROM STDIN | 6 | x`, `\copy t (a) FROM STDIN | 7 | 1`,
		"\\copy uq FROM STDIN | 1\ta | 1\tb", "\\copy trg FROM STDIN | 20\tcopy | 13\tgone | -1\tnull", "\\copy trg FROM STDIN | 21\tcopy | -1\tnull | 22\tx",
	},
})

// TestPostgresFdwModify runs testdata/postgres_fdw_modify.sql; see
// TestPostgresFdwScan for how to record it.
func TestPostgresFdwModify(t *testing.T) {
	oracle := os.Getenv("GOOPG_PGFDW_ORACLE")
	remote := startRemote(t, localInstallBin(t))
	setup, err := os.ReadFile("testdata/postgres_fdw_modify_remote.sql")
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
	l.conn.SetNoticeHandler(func(f *client.Fields) { l.notices = append(l.notices, fieldsText(f)) })
	createServer(l, remote.Port(), "s1", "", false)
	l.must("SET timezone = 'UTC'")
	steps := runFdwScript(t, l, remote, "testdata/postgres_fdw_modify.sql")
	// Prepared statements are numbered through the session, so a difference in
	// one step would show in all that follow.
	for i := range steps {
		names := map[string]string{}
		steps[i].reply = regexp.MustCompile(`pgsql_fdw_prep_\d+`).ReplaceAllStringFunc(steps[i].reply, func(name string) string {
			if names[name] == "" {
				names[name] = fmt.Sprintf("prep%d", len(names)+1)
			}
			return names[name]
		})
	}
	if oracle != "" {
		if err := os.WriteFile(fdwModifyFile, []byte(formatFdwSteps(steps)), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	compareFdwSteps(t, steps, fdwModifyFile, fdwModifyDiffers)
}

// copyFrom runs a COPY with psql, as the client here cannot.
func (l *fdwLocal) copyFrom(arg string) string {
	l.t.Helper()
	sql, data, _ := strings.Cut(arg, " |")
	role := l.runAll("SELECT current_user", nil, false)
	in := "\\set QUIET\nSET ROLE " + strings.TrimPrefix(role, "= ") + ";\n\\unset QUIET\n\\set SHOW_CONTEXT always\nCOPY " + sql + ";\n"
	if strings.Contains(sql, "FROM STDIN") {
		for _, line := range strings.Split(data, " |") {
			if line != "" {
				in += strings.TrimPrefix(line, " ") + "\n"
			}
		}
		in += "\\.\n"
	}
	cmd := exec.Command(filepath.Join(localInstallBin(l.t), "psql"), "-X", "-f", "-", "-h", "127.0.0.1", "-p", l.port, "-U", "postgres", "-d", "postgres")
	cmd.Env = append(os.Environ(), "PGTZ=UTC")
	cmd.Stdin = strings.NewReader(in)
	out, _ := cmd.CombinedOutput()
	reply := regexp.MustCompile(`(?m)^psql:<stdin>:\d+: `).ReplaceAllString(string(out), "")
	// PostgreSQL sends some errors only after it has asked for the data.
	reply, _, _ = strings.Cut(reply, "error: invalid command")
	return strings.TrimSpace(reply)
}
