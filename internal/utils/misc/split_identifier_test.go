package misc

import (
	"reflect"
	"testing"
)

func TestSplitIdentifierList(t *testing.T) {
	for in, want := range map[string][]string{
		"":                         nil,
		"stderr":                   {"stderr"},
		" Stderr , csvlog,jsonlog ": {"stderr", "csvlog", "jsonlog"},
		`"A""b", c`:                {`A"b`, "c"},
	} {
		got, ok := SplitIdentifierList(in)
		if !ok || !reflect.DeepEqual(got, want) {
			t.Errorf("SplitIdentifierList(%q) = %q, %v", in, got, ok)
		}
	}
	for _, in := range []string{"a,,b", "a,", `"a`, `"a"b`, "a b"} {
		if _, ok := SplitIdentifierList(in); ok {
			t.Errorf("SplitIdentifierList(%q) should fail", in)
		}
	}
}

func TestCheckLogDestination(t *testing.T) {
	for _, v := range []string{"stderr", "stderr, csvlog, jsonlog", "SYSLOG", ""} {
		if err := checkLogDestination(v); err != nil {
			t.Errorf("%q: %v", v, err)
		}
	}
	err := checkLogDestination("stderr, bogus")
	ve, ok := err.(*ValidationError)
	if !ok || ve.Detail != `Unrecognized key word: "bogus".` {
		t.Errorf("bogus: %#v", err)
	}
}
