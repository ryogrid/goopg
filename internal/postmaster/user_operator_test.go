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

var userOperatorsDiffer = differs(map[string][]string{
	"the built-in operator: another error, for text operands": {`select !!- 4, !!-4, 1 +++ 2 +++ 3, 'a' *+ 'b', 'a' *<> 'b'`, `update t set c = c *+ 'z' where a === 1 returning c`, `select 'a'::text + 1, 'a' + 1`, `select 'a'::mood + 'b'::mood`},
	"regtype does not show the case of a name": {
		`select oprname, oprnamespace::regnamespace, oprleft::regtype, oprright::regtype, oprcode, oprrest, oprjoin, oprcanhash, oprcanmerge, oprkind, oprcom::regoperator from pg_operator where oid > 16000 and oprcode <> 0 order by 1,3`,
	},
	"a name built-in operators have too is printed with its schema": {`select pg_get_viewdef('v3'::regclass)`},
	"with any operator: a cast to a domain does not check it":       {`select 6::dm`},
	"with any operator: the schema of the function, of the domain": {
		`select pg_get_triggerdef(oid) from pg_trigger where tgrelid='t'::regclass`, `insert into public.dt values (6)`,
	},
	"refused, as these expressions are evaluated without the operator lookup": {
		`create table g(a int, b bool generated always as (a === 1) stored)`, `insert into g values (1)`, `select * from g`,
		`create index gi on t ((a === b))`, `create index gp on t(a) where a === b`,
	},
})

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
	compareFdwSteps(t, steps, userOperatorsFile, userOperatorsDiffer)
}
