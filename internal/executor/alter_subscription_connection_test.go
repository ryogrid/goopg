package executor

import (
	"errors"
	"reflect"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
)

// TestAlterSubscriptionConnection pins ALTER_SUBSCRIPTION_CONNECTION
// (subscriptioncmds.c): the conninfo is checked, then subconninfo is
// written (heap row column 13) and the launcher is woken; a rejected
// command changes nothing. M0149-0080d.
func TestAlterSubscriptionConnection(t *testing.T) {
	ctx, _, cleanup := newDDLFixture(t)
	t.Cleanup(cleanup)
	ctx.PubSub = catalog.NewPubSub()
	if err := runDDL(t, ctx, "CREATE SUBSCRIPTION s CONNECTION 'host=old' PUBLICATION p WITH (connect = false)"); err != nil {
		t.Fatal(err)
	}
	wakes := 0
	ctx.OnSubscriptionChange = func() { wakes++ }
	if err := runDDL(t, ctx, "ALTER SUBSCRIPTION s CONNECTION 'host=new options=''-c a=b'''"); err != nil {
		t.Fatal(err)
	}
	const want = "host=new options='-c a=b'"
	check := func() {
		t.Helper()
		sub, ok := ctx.PubSub.LookupSubscription("s")
		if !ok {
			t.Fatal("subscription s not registered")
		}
		if got := buildPGSubscriptionRow(sub)[13].StringValue(); sub.Conninfo != want || got != want {
			t.Errorf("Conninfo = %q, row = %q, want %q", sub.Conninfo, got, want)
		}
		if wakes != 1 {
			t.Errorf("launcher woken %d times, want 1", wakes)
		}
	}
	check()
	for sql, msg := range map[string]string{
		"ALTER SUBSCRIPTION s CONNECTION 'foobar'":      `invalid connection string syntax: missing "=" after "foobar" in connection info string`,
		"ALTER SUBSCRIPTION nosuch CONNECTION 'host=h'": `subscription "nosuch" does not exist`,
	} {
		var ee *ExecError
		if err := runDDL(t, ctx, sql); !errors.As(err, &ee) || ee.Message != msg {
			t.Errorf("%s: %v, want %q", sql, err, msg)
		}
	}
	check()
}

// TestParseConninfoValues pins conninfo_parse's values: quoting, backslash
// escapes in both forms, spaces around '=', and the last duplicate winning.
func TestParseConninfoValues(t *testing.T) {
	for in, want := range map[string]map[string]string{
		"": {},
		"host=h options='-c log_statement_stats=on'": {"host": "h", "options": "-c log_statement_stats=on"},
		`options='it\'s \\ ok' port = 5`:             {"options": `it's \ ok`, "port": "5"},
		`dbname=with\ space user=''`:                 {"dbname": "with space", "user": ""},
		"host=a host=b":                              {"host": "b"},
		`dbname=x\`:                                  {"dbname": "x"},
	} {
		got, err := ParseConninfo(in)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("ParseConninfo(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
}
