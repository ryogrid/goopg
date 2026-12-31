package goopgmain

import (
	"bytes"
	"reflect"
	"strings"
	"testing"
)

// TestInitdbPersonality: invoked as `initdb`, goopg answers -V as initdb
// does (pg_ctl's find_other_exec compares it with its own version) and
// accepts initdb's spellings of the data directory. M0095-0004f1.
func TestInitdbPersonality(t *testing.T) {
	if !invokedAsInitdb("/tools/initdb") || invokedAsInitdb("/tools/goopg") {
		t.Fatal("invokedAsInitdb")
	}
	var out, errb bytes.Buffer
	if code := runAsInitdb([]string{"-V"}, &out, &errb); code != 0 || !strings.HasPrefix(out.String(), "initdb (PostgreSQL) 18.") {
		t.Fatalf("initdb -V: %d %q", code, out.String())
	}
	noEnv := func(string) string { return "" }
	for _, c := range []struct {
		in   []string
		want []string
	}{
		{[]string{"-D", "/d", "--no-sync"}, []string{"-D", "/d", "--no-sync"}},
		{[]string{"--pgdata", "/d", "--no-sync"}, []string{"-D", "/d", "--no-sync"}},
		{[]string{"--pgdata=/d"}, []string{"-D", "/d"}},
		{[]string{"-D/d"}, []string{"-D", "/d"}},
		{[]string{"-U", "alice", "/d"}, []string{"-U", "alice", "-D", "/d"}},
		{[]string{"--encoding", "UTF8", "--locale=C", "/d"}, []string{"--encoding", "UTF8", "--locale=C", "-D", "/d"}},
	} {
		got, ok := translateInitdbArgs(c.in, noEnv)
		if !ok || !reflect.DeepEqual(got, c.want) {
			t.Errorf("translate(%v) = %v %v, want %v", c.in, got, ok, c.want)
		}
	}
	if got, ok := translateInitdbArgs([]string{"--no-sync"}, func(string) string { return "/env" }); !ok || !reflect.DeepEqual(got, []string{"-D", "/env", "--no-sync"}) {
		t.Errorf("PGDATA fallback: %v %v", got, ok)
	}
	out.Reset()
	errb.Reset()
	t.Setenv("PGDATA", "")
	if code := runAsInitdb([]string{"--no-sync"}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "no data directory specified") {
		t.Fatalf("no data directory: %d %q", code, errb.String())
	}
}
