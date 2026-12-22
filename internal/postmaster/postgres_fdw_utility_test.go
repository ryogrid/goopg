package postmaster

import (
	"os"
	"testing"
)

// ANALYZE of foreign tables and IMPORT FOREIGN SCHEMA, compared with PostgreSQL
// and the original postgres_fdw like the scans (postgres_fdw_scan_test.go).

const fdwUtilityFile = "testdata/postgres_fdw_utility.txt"

var fdwUtilityDiffers = differs(map[string][]string{
	"ANALYZE of several tables is one transaction, not one for each table": {
		`ANALYZE few, never`, `ANALYZE inh`, `ANALYZE p`, `ANALYZE`, `ANALYZE VERBOSE p`,
	},
	"the column list is checked before the first table is analyzed": {`ANALYZE few (nosuch)`, `ANALYZE few (b, b)`},
	"on local tables too: a relative n_distinct is stored as a number": {
		`SELECT attname, n_distinct FROM pg_stats WHERE tablename = 'few' ORDER BY attname`,
		`SELECT attname, inherited, n_distinct FROM pg_stats WHERE tablename = 'inh' ORDER BY 1, 2`,
	},
	"on local tables too: the SQLSTATE of the warning": {`ANALYZE bobs`},
	"on local tables too: timestamp has no typmod, names of types have no case": {
		`SELECT a.attname, format_type(a.atttypid, a.atttypmod), a.attnotnull FROM pg_attribute a WHERE a.attrelid = 'kinds.k'::regclass AND attnum > 0 ORDER BY attnum`,
	},
})

func TestPostgresFdwUtility(t *testing.T) {
	oracle := os.Getenv("GOOPG_PGFDW_ORACLE")
	remote := startRemote(t, localInstallBin(t))
	setup, err := os.ReadFile("testdata/postgres_fdw_utility_remote.sql")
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
	steps := runFdwScript(t, l, remote, "testdata/postgres_fdw_utility.sql")
	if oracle != "" {
		if err := os.WriteFile(fdwUtilityFile, []byte(formatFdwSteps(steps)), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	compareFdwSteps(t, steps, fdwUtilityFile, fdwUtilityDiffers)
}
