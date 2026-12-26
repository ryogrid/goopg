package postmaster

import (
	"testing"

	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/utils/misc"
)

// TestSessionDefaultIsolation pins xact.c StartTransaction's
// XactIsoLevel = DefaultXactIsoLevel: every transaction the server begins
// starts at the session's default_transaction_isolation (pgbench 001 sets it
// through PGOPTIONS). READ UNCOMMITTED runs as READ COMMITTED. M0095-0004i12.
func TestSessionDefaultIsolation(t *testing.T) {
	if got := sessionDefaultIsolation(nil); got != transam.IsolationReadCommitted {
		t.Errorf("nil session: %v", got)
	}
	sess := misc.NewSessionRegistry(misc.BuildDefaultRegistry())
	for _, c := range []struct {
		value string
		want  transam.IsolationLevel
	}{
		{"read committed", transam.IsolationReadCommitted},
		{"repeatable read", transam.IsolationRepeatableRead},
		{"serializable", transam.IsolationSerializable},
		{"read uncommitted", transam.IsolationReadCommitted},
	} {
		if err := sess.Set("default_transaction_isolation", c.value, false); err != nil {
			t.Fatalf("SET %s: %v", c.value, err)
		}
		if got := sessionDefaultIsolation(sess); got != c.want {
			t.Errorf("default_transaction_isolation=%q: got %v, want %v", c.value, got, c.want)
		}
	}
}

// TestStmtRequiresSnapshot pins pquery.c PlannedStmtRequiresSnapshot: only
// transaction control, LOCK, SET/RESET/SET TRANSACTION, SHOW, SET CONSTRAINTS
// and the efficiency exemptions run without a snapshot, so an RR/SSI
// transaction pins its snapshot at the first other statement. M0095-0004i12.
func TestStmtRequiresSnapshot(t *testing.T) {
	for q, want := range map[string]bool{
		"BEGIN":                false,
		"COMMIT":               false,
		"SAVEPOINT s":          false,
		"LOCK TABLE t":         false,
		"SET work_mem = '2MB'": false,
		"RESET work_mem":       false,
		"SET TRANSACTION ISOLATION LEVEL SERIALIZABLE": false,
		"SHOW transaction_isolation":                   false,
		"SHOW TRANSACTION ISOLATION LEVEL":             false,
		"LISTEN c":                                     false,
		"CHECKPOINT":                                   false,
		"SELECT 1":                                     true,
		"UPDATE t SET a = 1":                           true,
		"COPY t TO STDOUT":                             true,
		"CREATE TABLE t2 (a int)":                      true,
	} {
		stmts, err := parser.Parse(q)
		if err != nil || len(stmts) != 1 {
			t.Fatalf("parse %q: %v", q, err)
		}
		if got := executor.StmtRequiresSnapshot(stmts[0]); got != want {
			t.Errorf("executor.StmtRequiresSnapshot(%q) = %v, want %v", q, got, want)
		}
	}
}
