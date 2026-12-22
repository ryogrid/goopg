package postmaster

import (
	"fmt"
	"os"
	"regexp"
	"testing"

	"github.com/goopg/goopg/internal/libpq/client"
)

const fdwGeneratedFile = "testdata/postgres_fdw_generated.txt"

// fdwGeneratedDiffers is like fdwScanDiffers. What the server stores is the same.
var fdwGeneratedDiffers = differs(map[string][]string{
	"aggregates are not pushed down":      {`SELECT count(v), max(w) FROM t`, `SELECT v, count(*) FROM t GROUP BY v ORDER BY v`},
	"a hash join instead of a merge join": {`SELECT x.v, y.w FROM t x JOIN t y ON x.w = y.w + 1 ORDER BY x.w`},
})

// TestPostgresFdwGenerated runs testdata/postgres_fdw_generated.sql; see
// TestPostgresFdwScan for how to record it.
func TestPostgresFdwGenerated(t *testing.T) {
	oracle := os.Getenv("GOOPG_PGFDW_ORACLE")
	remote := startRemote(t, localInstallBin(t))
	setup, err := os.ReadFile("testdata/postgres_fdw_generated_remote.sql")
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
	steps := runFdwScript(t, l, remote, "testdata/postgres_fdw_generated.sql")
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
		if err := os.WriteFile(fdwGeneratedFile, []byte(formatFdwSteps(steps)), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	compareFdwStepsAs(t, steps, fdwGeneratedFile, fdwGeneratedDiffers, withoutScanOrder)
}
