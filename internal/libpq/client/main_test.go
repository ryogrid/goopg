package client

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

// atExit has what must run after the last test.
var atExit []func()

// TestMain isolates the tests from the libpq settings of whoever runs them.
func TestMain(m *testing.M) {
	for _, e := range os.Environ() {
		if name, _, _ := strings.Cut(e, "="); strings.HasPrefix(name, "PG") {
			os.Unsetenv(name)
		}
	}
	home, err := os.MkdirTemp("", "libpqclient")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Setenv("HOME", home)
	os.Setenv("PGSYSCONFDIR", home)
	code := m.Run()
	for _, f := range atExit {
		f()
	}
	os.RemoveAll(home)
	os.Exit(code)
}

func writeFile(t *testing.T, path, content string, mode os.FileMode) string {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func kvs(settings ...string) []KV {
	var out []KV
	for _, x := range settings {
		k, v, _ := strings.Cut(x, "=")
		out = append(out, KV{k, v})
	}
	return out
}
