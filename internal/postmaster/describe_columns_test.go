package postmaster

import (
	"context"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/libpq"
	"github.com/goopg/goopg/internal/utils/misc"
)

// A plan with a foreign table is not cached, but Describe, which comes with every
// execution, must not plan the statement again: its columns are kept.
func TestDescribeKeepsColumnsOfForeignStatements(t *testing.T) {
	var server *Server
	addr, _ := startFdwServer(t, func(s *Server) { server = s })
	l := connectLocal(t, addr)
	l.must("CREATE EXTENSION IF NOT EXISTS postgres_fdw",
		"CREATE SERVER nowhere FOREIGN DATA WRAPPER postgres_fdw OPTIONS (host '127.0.0.1', port '1')",
		"CREATE USER MAPPING FOR CURRENT_USER SERVER nowhere",
		"CREATE FOREIGN TABLE dkf (a int, b text) SERVER nowhere")

	sess := misc.NewSessionRegistry(server.cfg.Registry)
	describe := func(sql string) []libpq.FieldDescription {
		t.Helper()
		f, ok := server.describeViaPlanner(context.Background(), sql, sess, "postgres", []catalog.Type{{Name: "int4"}})
		if !ok {
			t.Fatalf("%s: not described", sql)
		}
		return f
	}
	names := func(sql string) (out string) {
		t.Helper()
		for _, f := range describe(sql) {
			out += f.Name + " "
		}
		return out
	}
	// marked makes the kept columns recognizable.
	marked := func() (n int) {
		if m := server.pc.results.m.Load(); m != nil {
			m.Range(func(k, v any) bool {
				r := v.(resultFields)
				if len(r.fields) > 0 {
					r.fields[0].Name = "kept"
				}
				n++
				return true
			})
		}
		return n
	}

	const sel, upd = "SELECT * FROM dkf WHERE a = $1", "UPDATE dkf SET b = 'x' WHERE a = $1"
	f := describe(sel)
	if len(f) != 2 || f[0].Name != "a" {
		t.Fatalf("columns %+v", f)
	}
	f[0].Name = "changed by the caller"
	if got := names(sel); got != "a b " {
		t.Errorf("second Describe: %s", got)
	}
	if describe(upd) != nil {
		t.Error("an UPDATE without RETURNING has columns")
	}
	if n := marked(); n != 2 {
		t.Errorf("%d statements kept, want 2", n)
	}
	if got := names(sel); got != "kept b " {
		t.Errorf("the statement was planned again: %s", got)
	}
	l.must("ALTER FOREIGN TABLE dkf ADD COLUMN c int")
	if got := names(sel); got != "a b c " {
		t.Errorf("after ALTER: %s", got)
	}
}
