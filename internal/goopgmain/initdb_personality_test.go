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
	if code := runAsInitdb("initdb", []string{"-V"}, &out, &errb); code != 0 || !strings.HasPrefix(out.String(), "initdb (PostgreSQL) 18.") {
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
	if code := runAsInitdb("initdb", []string{"--no-sync"}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "no data directory specified") {
		t.Fatalf("no data directory: %d %q", code, errb.String())
	}
}

// TestInitdbPersonalityGetopt: an initdb command line is checked as glibc's
// getopt_long checks initdb's option table before the data directory is
// looked for, with getopt's messages (as PG 18.3's initdb prints them) and
// initdb's hint; a unique abbreviation is expanded. M0150-0104.
func TestInitdbPersonalityGetopt(t *testing.T) {
	const hint = "initdb: hint: Try \"initdb --help\" for more information.\n"
	for _, c := range []struct{ arg, msg string }{
		{"--bogus", "initdb: unrecognized option '--bogus'\n"},
		{"-q", "initdb: invalid option -- 'q'\n"},
		{"--lc", "initdb: option '--lc' is ambiguous; possibilities: '--lc-collate' '--lc-ctype' '--lc-monetary' '--lc-numeric' '--lc-time' '--lc-messages'\n"},
		{"--pgd", "initdb: option '--pgdata' requires an argument\n"},
		{"--no-sync=x", "initdb: option '--no-sync' doesn't allow an argument\n"},
		{"-D", "initdb: option requires an argument -- 'D'\n"},
	} {
		var out, errb bytes.Buffer
		if code := runAsInitdb("initdb", []string{c.arg}, &out, &errb); code != 1 || errb.String() != c.msg+hint {
			t.Errorf("%s: exit %d, stderr %q; want %q", c.arg, code, errb.String(), c.msg+hint)
		}
	}
	for _, c := range []struct {
		in   []string
		want string
	}{
		{[]string{"--pgd", "/x", "--no-s"}, ""}, // ambiguous: no-sync, no-sync-data-files
		{[]string{"--pgd=/x", "--nosy", "-kN", "-Uu"}, "--pgdata=/x --nosync -kN -Uu"},
		{[]string{"-D", "/x", "--", "--bogus"}, "-D /x -- --bogus"},
	} {
		got, msg := checkInitdbOptions("initdb", c.in)
		if c.want == "" {
			if msg == "" {
				t.Errorf("%v: accepted, want ambiguous", c.in)
			}
			continue
		}
		if msg != "" || strings.Join(got, " ") != c.want {
			t.Errorf("%v: %q, %q; want %q", c.in, got, msg, c.want)
		}
	}
}

// TestInitdbPersonalityErrorLabel: run as initdb, goopg init's error lines
// carry pg_fatal's "initdb: error: " label, as a PG build without ICU prints
// them for an ICU locale provider. M0150-0105.
func TestInitdbPersonalityErrorLabel(t *testing.T) {
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"--locale-provider", "icu", "--icu-locale", "en"}, "initdb: error: ICU is not supported in this build\n"},
		{[]string{"--icu-locale", "en"}, "initdb: error: --icu-locale cannot be specified unless locale provider \"icu\" is chosen\n"},
	} {
		var out, errb bytes.Buffer
		args := append(append([]string{}, c.args...), "-D", t.TempDir()+"/d")
		if code := runAsInitdb("initdb", args, &out, &errb); code != 1 || errb.String() != c.want {
			t.Errorf("%v: exit %d, stderr %q; want %q", c.args, code, errb.String(), c.want)
		}
	}
	var buf bytes.Buffer
	w := &initdbErrorWriter{w: &buf}
	_, _ = w.Write([]byte("goopg init: a"))
	_, _ = w.Write([]byte("b\nnot ours\ngoopg init: c"))
	w.flush()
	if got := buf.String(); got != "initdb: error: ab\nnot ours\ninitdb: error: c" {
		t.Errorf("relabel: %q", got)
	}
}
