package goopgmain

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/utils/misc"
)

// TestMain: the locale of the environment must not decide the result of a test.
func TestMain(m *testing.M) {
	os.Setenv("LC_ALL", "C")
	os.Exit(m.Run())
}

// TestInitLocaleOfTheEnvironment: what no option names comes from LC_ALL, LC_* and LANG, as
// initdb does it; the first line of the output is initdb's.
func TestInitLocaleOfTheEnvironment(t *testing.T) {
	if !misc.LocaleAvailable("C.UTF-8") {
		t.Skip("no locale C.UTF-8")
	}
	all := func(name string) string {
		return `The database cluster will be initialized with locale "` + name + `".`
	}
	for _, c := range []struct {
		name, env string
		args      []string
		code      int
		want      string // in the output
		messages  string // lc_messages of postgresql.conf, "" if it is not set
	}{
		{"nothing", "", nil, 0, all("C"), ""},
		{"LANG", "LANG=C.UTF-8", nil, 0, all("C.UTF-8"), "C.UTF-8"},
		{"LC_ALL wins", "LANG=C.UTF-8 LC_ALL=C", nil, 0, all("C"), ""},
		{"one category", "LANG=C.UTF-8 LC_COLLATE=C", nil, 0, "  LC_COLLATE:  C\n  LC_CTYPE:    C.UTF-8\n", "C.UTF-8"},
		{"option wins", "LANG=C.UTF-8", []string{"--no-locale"}, 0, all("C"), "C"},
		{"option of a category", "LANG=C.UTF-8", []string{"--lc-messages=C"}, 0, "  LC_CTYPE:    C.UTF-8\n  LC_MESSAGES: C\n", "C"},
		{"unknown in the environment", "LANG=bogus", nil, 1, "invalid locale settings; check LANG and LC_* environment variables", ""},
		{"unknown option", "", []string{"--locale=bogus"}, 1, `invalid locale name "bogus"`, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			for _, v := range []string{"LC_ALL", "LC_COLLATE", "LC_CTYPE", "LC_MESSAGES", "LC_MONETARY", "LC_NUMERIC", "LC_TIME", "LANG"} {
				t.Setenv(v, "")
			}
			for _, kv := range strings.Fields(c.env) {
				k, v, _ := strings.Cut(kv, "=")
				t.Setenv(k, v)
			}
			dir := filepath.Join(t.TempDir(), "d")
			var out, errOut bytes.Buffer
			code := run(append([]string{"init", "-D", dir, "--no-sync"}, c.args...), &out, &errOut)
			if got := out.String() + errOut.String(); code != c.code || !strings.Contains(got, c.want) {
				t.Fatalf("exit %d, want %d with %q:\n%s", code, c.code, c.want, got)
			}
			if code != 0 {
				if _, err := os.Stat(dir); err == nil {
					t.Error("the data directory was made")
				}
				return
			}
			conf, err := os.ReadFile(filepath.Join(dir, "postgresql.conf"))
			if err != nil {
				t.Fatal(err)
			}
			got := ""
			for _, line := range strings.Split(string(conf), "\n") {
				if v, ok := strings.CutPrefix(line, "lc_messages = "); ok {
					got = strings.Trim(strings.Fields(v)[0], "'")
				}
			}
			if got != c.messages {
				t.Errorf("lc_messages %q, want %q", got, c.messages)
			}
		})
	}
}
