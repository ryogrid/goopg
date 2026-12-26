package postmaster

import (
	"os"
	"testing"

	"github.com/goopg/goopg/internal/libpq/client"
)

// Operators made by CREATE OPERATOR, compared with PostgreSQL's replies. Each
// script runs in a database of its own; the operators of one are unknown in the
// next. Record the replies as those of postgres_fdw_scan_test.go.

const userOperatorsFile = "testdata/user_operators.txt"

func TestUserOperators(t *testing.T) {
	oracle := os.Getenv("GOOPG_PGFDW_ORACLE")
	remote := startRemote(t, localInstallBin(t)) // only runFdwScript's log
	addr := ""
	if oracle != "" {
		addr = startFdwOracle(t, oracle)
	} else {
		addr = startFdwCluster(t)
	}
	admin := connectLocal(t, addr)
	var steps []fdwStep
	for _, name := range []string{"ops", "ddl", "stored"} {
		admin.must("CREATE DATABASE op_" + name)
		l := connectLocal(t, addr, client.KV{Key: "dbname", Value: "op_" + name})
		steps = append(steps, runFdwScript(t, l, remote, "testdata/user_operators_"+name+".sql")...)
		l.conn.Close()
	}
	if oracle != "" {
		if err := os.WriteFile(userOperatorsFile, []byte(formatFdwSteps(steps)), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	compareFdwSteps(t, steps, userOperatorsFile, nil)
}
