package serverbin

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeScript(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestPathFromEnvironment(t *testing.T) {
	root := t.TempDir()
	writeScript(t, filepath.Join(root, "server"), "#!/bin/sh\necho given\n")
	for _, value := range []string{"server", filepath.Join(root, "server")} {
		t.Setenv(Env, value)
		bin, err := Path(root)
		if err != nil || bin != filepath.Join(root, "server") {
			t.Fatalf("%s=%s: %q, %v", Env, value, bin, err)
		}
	}
	dst := filepath.Join(t.TempDir(), "goopg")
	if err := Install(root, dst); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(dst); err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("installed: %v, %v", fi, err)
	}
	if out, err := exec.Command(dst).CombinedOutput(); err != nil || string(out) != "given\n" {
		t.Fatalf("%s: %q, %v", dst, out, err)
	}

	// A wrong value is an error, not a silent build of the default server.
	t.Setenv(Env, "missing")
	if bin, err := Path(root); err == nil || !strings.Contains(err.Error(), Env) {
		t.Fatalf("missing binary: %q, %v", bin, err)
	}
}

// The binary is built once, and is gone after the process that built it.
func TestPathBuildsOnce(t *testing.T) {
	if dir := os.Getenv("SERVERBIN_TEST_ROOT"); dir != "" {
		first, err := Path(dir)
		if err != nil {
			t.Fatal(err)
		}
		if again, err := Path(dir); err != nil || again != first {
			t.Fatalf("second call: %q, %v, first %q", again, err, first)
		}
		if out, err := exec.Command(first).CombinedOutput(); err != nil || string(out) != "built" {
			t.Fatalf("%q, %v", out, err)
		}
		writeScript(t, filepath.Join(dir, "path"), first)
		return
	}
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "cmd", "goopg"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeScript(t, filepath.Join(root, "go.mod"), "module example.com/m\n\ngo 1.25\n")
	writeScript(t, filepath.Join(root, "cmd", "goopg", "main.go"), "package main\n\nimport \"os\"\n\nfunc main() { os.Stdout.WriteString(\"built\") }\n")
	child := exec.Command(os.Args[0], "-test.run=^TestPathBuildsOnce$")
	child.Env = append(os.Environ(), "SERVERBIN_TEST_ROOT="+root, Env+"=")
	if out, err := child.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	bin, err := os.ReadFile(filepath.Join(root, "path"))
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(filepath.Dir(string(bin))); os.IsNotExist(err) {
			return
		} else if time.Now().After(deadline) {
			t.Fatalf("%s is still there: %v", bin, err)
		}
	}
}
