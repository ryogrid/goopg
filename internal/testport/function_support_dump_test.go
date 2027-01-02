package testport

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_FunctionSupportDump: CREATE FUNCTION ... SUPPORT records the
// support function in pg_proc.prosupport (interpret_func_support) and
// pg_dump emits it (002_pg_dump "CREATE FUNCTION ... SUPPORT"), also after
// a restart. A function that does not take internal, or a non-superuser,
// is refused as in PG 18.3. M0110-0001v.
func TestPort_FunctionSupportDump(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "functionsupport")
	n.Start()
	n.SafePSQL("postgres", "create schema dump_test; "+
		"create function dump_test.func_with_support() returns int language sql as $$ SELECT 1 $$ support varchar_support; "+
		"create role nsu; grant create on schema dump_test to nsu")
	for sql, want := range map[string]string{
		"create function dump_test.f2() returns int language sql as $$ SELECT 1 $$ support int4eq":                        "function int4eq(internal) does not exist",
		"set role nsu; create function dump_test.f3() returns int language sql as $$ SELECT 1 $$ support varchar_support": "must be superuser to specify a support function",
	} {
		if out, err := n.PSQL("postgres", sql); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %q, %v (want %q)", sql, out, err, want)
		}
	}
	check := func(when string) {
		if got := n.SafePSQL("postgres", "select prosupport, prosupport::oid from pg_proc where proname = 'func_with_support'"); got != "varchar_support|3097" {
			t.Errorf("%s: prosupport %q", when, got)
		}
		out, err := exec.Command(filepath.Join(tapnode.BinDir(repo), "pg_dump"), "--restrict-key=x",
			"-h", n.Host(), "-p", n.Port(), "-U", n.User(), "postgres").CombinedOutput()
		if err != nil {
			t.Fatalf("%s: pg_dump: %v\n%s", when, err, out)
		}
		if !strings.Contains(string(out), "CREATE FUNCTION dump_test.func_with_support() RETURNS integer\n    LANGUAGE sql SUPPORT varchar_support\n") {
			t.Errorf("%s: pg_dump lacks SUPPORT:\n%s", when, out)
		}
	}
	check("after CREATE")
	n.Restart()
	check("after a restart")
}
