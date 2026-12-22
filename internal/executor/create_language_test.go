package executor

import (
	"testing"

	"github.com/goopg/goopg/internal/catalog"
)

// TestCreateLanguageWithHandler pins M0110-0001c: CREATE [TRUSTED]
// [PROCEDURAL] LANGUAGE name HANDLER h [INLINE i] [VALIDATOR v] registers a
// pg_language row (proclang.c CreateProceduralLanguage) — goopg's parser
// rejected the statement outright, and 002_pg_dump creates pltestlang this
// way. The handler, inline handler and validator resolve as LookupFuncName
// with (), (internal) and (oid); a second CREATE is 42710 and an unknown
// handler 42883.
func TestCreateLanguageWithHandler(t *testing.T) {
	ctx, cleanup := newFSMFixture(t)
	defer cleanup()
	im := ctx.Catalog.(*catalog.InMemory)
	db := catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)
	if err := runDDL(t, ctx, "CREATE TRUSTED PROCEDURAL LANGUAGE pltest HANDLER plpgsql_call_handler INLINE plpgsql_inline_handler VALIDATOR plpgsql_validator"); err != nil {
		t.Fatalf("CREATE LANGUAGE: %v", err)
	}
	l, ok := im.LookupUserLanguage(db, "pltest")
	if !ok {
		t.Fatal("pltest not registered")
	}
	if !l.Trusted || l.Handler == 0 || l.Inline == 0 || l.Validator == 0 {
		t.Fatalf("pltest = %+v, want trusted with handler, inline and validator", *l)
	}
	found := false
	for _, r := range im.PGLanguageRowsForTest(db) {
		if r[1] == "pltest" && r[3] == "t" && r[4] == "t" {
			found = true
		}
	}
	if !found {
		t.Fatal("pg_language has no lanispl/lanpltrusted row for pltest")
	}
	err := runDDL(t, ctx, "CREATE LANGUAGE pltest HANDLER plpgsql_call_handler")
	if ee, ok := err.(*ExecError); !ok || ee.Code != "42710" {
		t.Fatalf("duplicate CREATE LANGUAGE: got %v, want 42710", err)
	}
	if err := runDDL(t, ctx, "CREATE OR REPLACE LANGUAGE pltest HANDLER plpgsql_call_handler NO VALIDATOR"); err != nil {
		t.Fatalf("CREATE OR REPLACE LANGUAGE: %v", err)
	}
	if l, _ := im.LookupUserLanguage(db, "pltest"); l.Validator != 0 || l.Trusted {
		t.Fatalf("OR REPLACE did not replace the row: %+v", *l)
	}
	err = runDDL(t, ctx, "CREATE LANGUAGE pl2 HANDLER no_such_handler")
	if ee, ok := err.(*ExecError); !ok || ee.Code != "42883" {
		t.Fatalf("unknown handler: got %v, want 42883", err)
	}
}
