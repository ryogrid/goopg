package initdb

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestLocaleOrderOfTheEnvironment: a locale that does not order text by its bytes gives its
// LC_CTYPE but not its LC_COLLATE, and init says so.
func TestLocaleOrderOfTheEnvironment(t *testing.T) {
	const name = "en_US.UTF-8"
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "en_US.utf8"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOCPATH", dir)
	env := func(v string) string { return map[string]string{"LANG": name}[v] }
	var o Options
	messages, err := o.SetLocales(env)
	if err != nil {
		t.Fatal(err)
	}
	if o.LCCollate != "" || o.LCCtype != name || !strings.Contains(strings.Join(messages, "\n"), `LC_COLLATE is "C", not "`+name+`"`) {
		t.Errorf("LC_COLLATE %q, LC_CTYPE %q\n%s", o.LCCollate, o.LCCtype, strings.Join(messages, "\n"))
	}
	o = Options{Locale: name}
	messages, err = o.SetLocales(env)
	if err != nil || !strings.Contains(strings.Join(messages, "\n"), "WARNING") {
		t.Errorf("an explicit locale: %v\n%s", err, strings.Join(messages, "\n"))
	}
}
