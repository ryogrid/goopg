package executor

import (
	"errors"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
)

// TestAlterSubscriptionSkipAndDisableOnError pins M0149-0071 against PG
// 18.3's AlterSubscription (subscriptioncmds.c):
//   - WITH (disable_on_error = true) and ALTER ... SET (disable_on_error =
//     false) set subdisableonerr (heap row column 9);
//   - ALTER SUBSCRIPTION ... SKIP (lsn = 'X/Y') sets subskiplsn (heap row
//     column 2), lsn = NONE resets it, lsn = '0/0' is "invalid WAL location
//     (LSN): 0/0" and any other option is "unrecognized subscription
//     parameter" (the subscription.sql cases).
func TestAlterSubscriptionSkipAndDisableOnError(t *testing.T) {
	ctx, _, cleanup := newDDLFixture(t)
	t.Cleanup(cleanup)
	ctx.PubSub = catalog.NewPubSub()
	if err := runDDL(t, ctx, "CREATE SUBSCRIPTION s CONNECTION 'host=remote dbname=app' PUBLICATION p1 WITH (connect = false, disable_on_error = true)"); err != nil {
		t.Fatal(err)
	}
	row := func() Row {
		sub, ok := ctx.PubSub.LookupSubscription("s")
		if !ok {
			t.Fatal("subscription s not registered")
		}
		return buildPGSubscriptionRow(sub)
	}
	if r := row(); !r[9].BoolValue() || r[2].Int != 0 {
		t.Fatalf("after CREATE: subdisableonerr=%v subskiplsn=%d, want true / 0", r[9].BoolValue(), r[2].Int)
	}
	if err := runDDL(t, ctx, "ALTER SUBSCRIPTION s SET (disable_on_error = false)"); err != nil {
		t.Fatal(err)
	}
	if r := row(); r[9].BoolValue() {
		t.Error("ALTER SET (disable_on_error = false) left subdisableonerr true")
	}
	if err := runDDL(t, ctx, "ALTER SUBSCRIPTION s SKIP (lsn = '0/12345')"); err != nil {
		t.Fatal(err)
	}
	if r := row(); r[2].Int != 0x12345 {
		t.Errorf("subskiplsn = %X, want 12345", r[2].Int)
	}
	if got := catalog.FormatLSN(0x12345); got != "0/12345" {
		t.Errorf("FormatLSN = %q", got)
	}
	if err := runDDL(t, ctx, "ALTER SUBSCRIPTION s SKIP (lsn = NONE)"); err != nil {
		t.Fatal(err)
	}
	if r := row(); r[2].Int != 0 {
		t.Errorf("after lsn = NONE: subskiplsn = %X, want 0", r[2].Int)
	}
	for sql, want := range map[string]string{
		"ALTER SUBSCRIPTION s SKIP (lsn = '0/0')":      "invalid WAL location (LSN): 0/0",
		"ALTER SUBSCRIPTION s SKIP (binary = true)":    `unrecognized subscription parameter: "binary"`,
		"ALTER SUBSCRIPTION nosuch SKIP (lsn = '0/1')": `subscription "nosuch" does not exist`,
	} {
		err := runDDL(t, ctx, sql)
		var ee *ExecError
		if !errors.As(err, &ee) || ee.Message != want {
			t.Errorf("%s: err = %v, want %q", sql, err, want)
		}
	}
}
