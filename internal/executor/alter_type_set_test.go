package executor

import (
	"testing"

	"github.com/goopg/goopg/internal/catalog"
)

// TestAlterTypeSetSendReceive: ALTER TYPE … SET (send = …, receive = …)
// records the base type's typsend / typreceive (AlterType, typecmds.c); NONE
// clears one, and an unknown property is 42601 "type attribute … not
// recognized".
func TestAlterTypeSetSendReceive(t *testing.T) {
	ctx, _, cleanup := newStorageFixture(t)
	defer cleanup()
	for _, sql := range []string{
		"CREATE TYPE myvarchar",
		"CREATE FUNCTION myvarcharin(cstring) RETURNS myvarchar LANGUAGE internal IMMUTABLE AS 'varcharin'",
		"CREATE FUNCTION myvarcharout(myvarchar) RETURNS cstring LANGUAGE internal IMMUTABLE AS 'varcharout'",
		"CREATE FUNCTION myvarcharsend(myvarchar) RETURNS bytea LANGUAGE internal IMMUTABLE AS 'varcharsend'",
		"CREATE FUNCTION myvarcharrecv(internal) RETURNS myvarchar LANGUAGE internal IMMUTABLE AS 'varcharrecv'",
		"CREATE TYPE myvarchar (input = myvarcharin, output = myvarcharout)",
		"ALTER TYPE myvarchar SET (send = myvarcharsend, receive = myvarcharrecv)",
	} {
		if err := runDDL(t, ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	im := ctx.Catalog.(*catalog.InMemory)
	ct := im.LookupCompositeType("myvarchar", ctx.CurrentDatabaseOid)
	if ct == nil || ct.Base == nil || ct.Base.Send == 0 || ct.Base.Receive == 0 {
		t.Fatalf("type = %+v", ct)
	}
	if err := runDDL(t, ctx, "ALTER TYPE myvarchar SET (send = NONE)"); err != nil {
		t.Fatal(err)
	}
	if ct.Base.Send != 0 {
		t.Errorf("send = NONE left %d", ct.Base.Send)
	}
	err := runDDL(t, ctx, "ALTER TYPE myvarchar SET (bogus = x)")
	if ee, ok := err.(*ExecError); !ok || ee.Code != "42601" {
		t.Errorf("unknown property: %v, want 42601", err)
	}
}
