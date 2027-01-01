// Package serverbin gives tests the goopg binary to run: the one that the
// environment names, or one built from the tree.
package serverbin

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
)

// Env names the variable with the path of the server binary to test. A relative
// path is taken from the repository root.
const Env = "GOOPG_TEST_BINARY"

var (
	mu    sync.Mutex
	built = map[string]string{} // repository root -> binary
	pipes []io.Closer           // of removeWithParent; the collector would close them
)

// Path returns the server binary: that of Env, otherwise ./cmd/goopg of repoRoot,
// built once per process. The built one is removed when the process has ended.
func Path(repoRoot string) (string, error) {
	root, err := filepath.Abs(repoRoot)
	if err != nil {
		return "", err
	}
	if bin := os.Getenv(Env); bin != "" {
		if !filepath.IsAbs(bin) {
			bin = filepath.Join(root, bin)
		}
		if _, err := exec.LookPath(bin); err != nil {
			return "", fmt.Errorf("%s: %w", Env, err)
		}
		return bin, nil
	}
	mu.Lock()
	defer mu.Unlock()
	if bin := built[root]; bin != "" {
		return bin, nil
	}
	dir, err := os.MkdirTemp("", "goopg-serverbin-")
	if err != nil {
		return "", err
	}
	bin := filepath.Join(dir, "goopg")
	cmd := exec.Command("go", "build", "-o", bin, "./cmd/goopg")
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		_ = os.RemoveAll(dir)
		return "", fmt.Errorf("go build ./cmd/goopg: %w\n%s", err, out)
	}
	removeWithParent(dir)
	built[root] = bin
	return bin, nil
}

// Install puts the server binary at dst, for tests that need it beside other
// programs. It is a hard link if possible, never a symbolic one: pg_ctl and its
// like resolve those before they look for the programs beside them.
func Install(repoRoot, dst string) error {
	bin, err := Path(repoRoot)
	if err != nil {
		return err
	}
	if bin, err = filepath.EvalSymlinks(bin); err != nil {
		return err
	}
	if os.Link(bin, dst) == nil {
		return nil
	}
	in, err := os.Open(bin)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// removeWithParent removes dir once this process is gone, however it ends: a
// shell waits for the end of a pipe that only this process holds open.
func removeWithParent(dir string) {
	w := exec.Command("/bin/sh", "-c", `read _; rm -rf -- "$1"`, "sh", dir)
	w.Dir = "/"
	w.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, err := w.StdinPipe()
	if err != nil {
		return
	}
	pipes = append(pipes, stdin)
	_ = w.Start()
}
