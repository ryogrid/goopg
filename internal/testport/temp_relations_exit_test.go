package testport

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The end of a session and DISCARD TEMP removed temporary relations from
// memory only. Their rowtypes, files and sequences stayed, in databases other
// than postgres the tables with their rows as well, and a permanent table of
// the same name was gone until the next restart.
func TestPort_TempRelationsGoWithTheirSession(t *testing.T) {
	c := newRewriteCluster(t, "temp-relations-exit")
	mustSQL(t, c, `CREATE DATABASE other`)
	run := func(db, sql string) string {
		t.Helper()
		res, err := c.PSQL("-d", db, "-Atq", "-v", "ON_ERROR_STOP=1", "-c", sql)
		if err != nil || res.ExitCode != 0 {
			t.Fatalf("%s: %s: %v %s", db, sql, err, res.Stderr)
		}
		return strings.Join(strings.Fields(res.Stdout), " ")
	}
	const left = `SELECT relname FROM pg_class WHERE relpersistence = 't'
		UNION ALL SELECT typname FROM pg_type WHERE typname IN ('tt', '_tt', 'tv', '_tv')
		UNION ALL SELECT proname FROM pg_proc WHERE proname = 'uses_tt'
		UNION ALL SELECT relname FROM pg_class WHERE relname = 'ts'`
	for _, db := range []string{"postgres", "other"} {
		run(db, `CREATE TABLE sh (a int PRIMARY KEY); INSERT INTO sh VALUES (1), (2)`)
		run(db, `CREATE FUNCTION uses_sh(sh) RETURNS int LANGUAGE sql AS 'SELECT 1'`)
		const objects = `CREATE TEMP TABLE sh (b text); INSERT INTO sh VALUES ('temporary');
			CREATE TEMP TABLE tt (id serial PRIMARY KEY, t text); INSERT INTO tt (t) VALUES ('x');
			CREATE TEMP VIEW tv AS SELECT * FROM tt; CREATE TEMP SEQUENCE ts;
			CREATE FUNCTION uses_tt(tt) RETURNS int LANGUAGE sql AS 'SELECT 1';`
		if got := run(db, objects+`DISCARD TEMP;`+left+`; SELECT * FROM sh`); got != "1 2" {
			t.Errorf("%s: after DISCARD TEMP: %q, want the rows of the permanent table only", db, got)
		}
		run(db, objects)
		// The session ends after psql does.
		var got string
		for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
			if got = run(db, left); got == "" {
				break
			}
		}
		if got != "" {
			t.Errorf("%s: left after the session: %s", db, got)
		}
		if got := run(db, `SELECT * FROM sh`); got != "1 2" {
			t.Errorf("%s: permanent table after the session: %q", db, got)
		}
	}
	if files, _ := filepath.Glob(filepath.Join(c.DataDir(), "base", "*", "t*_*")); len(files) != 0 {
		t.Errorf("files left: %v", files)
	}
	restartAfter(t, c, true)
	for _, db := range []string{"postgres", "other"} {
		if got := run(db, left+`; SELECT * FROM sh; SELECT proname FROM pg_proc WHERE proname = 'uses_sh'`); got != "1 2 uses_sh" {
			t.Errorf("%s: after a restart: %q", db, got)
		}
	}
}

// Dropping temporary relations is part of the transaction.
func TestPort_TempRelationDropsRollBack(t *testing.T) {
	c := newRewriteCluster(t, "temp-relation-drops")
	res, err := c.PSQL("-Atq", "-c", `CREATE TABLE p (a int)`, "-c", `INSERT INTO p VALUES (1)`,
		"-c", `CREATE TEMP TABLE p (b int)`, "-c", `INSERT INTO p VALUES (2)`,
		"-c", `BEGIN`, "-c", `DISCARD TEMP`, "-c", `SELECT * FROM p`, "-c", `ROLLBACK`, "-c", `SELECT * FROM p`,
		"-c", `BEGIN`, "-c", `SAVEPOINT s`, "-c", `DISCARD TEMP`, "-c", `ROLLBACK TO s`, "-c", `COMMIT`, "-c", `SELECT * FROM p`,
		// The drop waits for the commit; it must not take the new table.
		"-c", `BEGIN`, "-c", `DROP TABLE p`, "-c", `CREATE TEMP TABLE p (c int)`, "-c", `INSERT INTO p VALUES (3)`, "-c", `COMMIT`,
		"-c", `SELECT * FROM p`, "-c", `DROP TABLE p`, "-c", `SELECT * FROM p`)
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("%v %s", err, res.Stderr)
	}
	if got, want := strings.Join(strings.Fields(res.Stdout), " "), "1 2 2 3 1"; got != want {
		t.Errorf("rows %s, want %s", got, want)
	}
	res, err = c.PSQL("-Atq", "-c", `CREATE TEMP TABLE w (a int)`, "-c", `CREATE TEMP TABLE w (b int)`)
	if err != nil || !strings.Contains(res.Stderr, `relation "w" already exists`) {
		t.Errorf("second temporary table of a name: %v %q", err, res.Stderr)
	}
}
