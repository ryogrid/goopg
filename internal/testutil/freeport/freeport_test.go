package freeport

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
)

// TestReserve: no port twice, in one process or in several, and none that
// somebody listens on.
func TestReserve(t *testing.T) {
	const n = 40
	if dir := os.Getenv("FREEPORT_HELPER"); dir != "" {
		lockDir, last = dir, lower // the worst case: all start at the same port
		for range n {
			p, err := Reserve()
			if err != nil {
				t.Fatal(err)
			}
			fmt.Println("port", p)
		}
		fmt.Println("done")
		_, _ = os.Stdin.Read(make([]byte, 1)) // hold them
		return
	}
	lockDir, last = t.TempDir(), lower
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	if free(busy.Addr().(*net.TCPAddr).Port) {
		t.Error("a port with a listener counts as free")
	}
	seen := map[int]bool{}
	for range 3 {
		cmd := exec.Command(os.Args[0], "-test.run", "^TestReserve$")
		cmd.Env = append(os.Environ(), "FREEPORT_HELPER="+lockDir)
		in, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() { in.Close(); _ = cmd.Wait() }()
		var text strings.Builder
		buf := make([]byte, 4096)
		for !strings.Contains(text.String(), "done\n") {
			k, err := out.Read(buf)
			text.Write(buf[:k])
			if err != nil {
				t.Fatalf("%v\n%s", err, text.String())
			}
		}
		for _, l := range strings.Split(text.String(), "\n") {
			if s, ok := strings.CutPrefix(l, "port "); ok {
				p, _ := strconv.Atoi(s)
				if p < lower || p > upper || seen[p] {
					t.Errorf("port %d given twice or out of range", p)
				}
				seen[p] = true
			}
		}
	}
	if len(seen) != 3*n {
		t.Errorf("%d ports, want %d", len(seen), 3*n)
	}
}
