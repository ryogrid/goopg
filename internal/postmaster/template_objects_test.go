package postmaster

import (
	"os"
	"testing"

	"github.com/goopg/goopg/internal/libpq/client"
)

// CREATE DATABASE ... TEMPLATE with extensions, foreign-data objects, functions
// and operators in the template, compared with PostgreSQL's replies. Record
// them as those of postgres_fdw_scan_test.go.

const templateObjectsFile = "testdata/template_objects.txt"

var templateObjectsDiffer = differs(map[string][]string{
	"for every view: all columns of its table are fetched": {"SELECT * FROM v ORDER BY x"},
})

func TestTemplateObjects(t *testing.T) {
	oracle := os.Getenv("GOOPG_PGFDW_ORACLE")
	remote := startRemote(t, localInstallBin(t))
	remote.Exec(t, `CREATE TABLE loc (a int, b text); INSERT INTO loc VALUES (1, 'r1'), (2, 'r2')`)
	addr := ""
	if oracle != "" {
		addr = startFdwOracle(t, oracle)
	} else {
		addr = startFdwCluster(t)
	}
	admin := connectLocal(t, addr)
	in := func(db string) *fdwLocal { return connectLocal(t, addr, client.KV{Key: "dbname", Value: db}) }

	admin.must("CREATE DATABASE tmpl")
	l := in("tmpl")
	l.must("CREATE SCHEMA ext; CREATE EXTENSION postgres_fdw SCHEMA ext")
	createServer(l, remote.Port(), "s1", "", false)
	steps := runFdwScript(t, l, remote, "testdata/template_objects.sql")
	l.conn.Close()

	admin.must("CREATE DATABASE copy TEMPLATE tmpl")
	l = in("copy")
	steps = append(steps, runFdwScript(t, l, remote, "testdata/template_objects_copy.sql")...)
	l.conn.Close()
	l = in("tmpl")
	steps = append(steps, runFdwScript(t, l, remote, "testdata/template_objects_after.sql")...)
	l.conn.Close()
	if oracle != "" {
		if err := os.WriteFile(templateObjectsFile, []byte(formatFdwSteps(steps)), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	compareFdwSteps(t, steps, templateObjectsFile, templateObjectsDiffer)
}
