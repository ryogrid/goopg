package testport

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/serverbin"
)

// TestJitDumpBitcode has the server write the modules of a statement into the data directory,
// as PostgreSQL names them, and only then.
func TestJitDumpBitcode(t *testing.T) {
	if os.Getenv(serverbin.Env) == "" {
		t.Skip(serverbin.Env + " names no server with LLVM")
	}
	c := newJitCluster(t, "jitdump", true)
	db, err := sql.Open("postgres", c.DSN())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	s := jitSession{t, conn}
	files := func() (names []string) {
		t.Helper()
		paths, err := filepath.Glob(filepath.Join(c.DataDir(), "*.bc"))
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range paths {
			names = append(names, filepath.Base(p))
		}
		return names
	}
	const q = "SELECT count(*) FROM jd WHERE a < 10"
	s.must("CREATE TABLE jd AS SELECT g AS a FROM generate_series(1, 1000) g")
	s.force(true)
	s.run(q)
	if got := files(); len(got) != 0 {
		t.Errorf("files without jit_dump_bitcode: %v", got)
	}
	// The kernel of the statement before is not used again.
	s.must("SET jit_dump_bitcode = on")
	pid := strings.Trim(s.run("SELECT pg_backend_pid()")[0], `" `)
	for n := 1; n <= 2; n++ {
		s.run(q)
		optimized := 0
		got := files()
		for _, name := range got {
			m := regexp.MustCompile(`^(\d+)\.(\d+)(\.optimized)?\.bc$`).FindStringSubmatch(name)
			if m == nil || m[1] != pid {
				t.Errorf("file %s of backend %s", name, pid)
			} else if m[3] != "" {
				optimized++
			}
		}
		if len(got) != 2*n || optimized != n {
			t.Errorf("files after %d statements: %v", n, got)
		}
	}
	s.must("RESET jit_dump_bitcode")
	s.run(q)
	if got := files(); len(got) != 4 {
		t.Errorf("files after RESET: %v", got)
	}
	s.must("CREATE ROLE jd_user")
	s.must("SET ROLE jd_user")
	if _, err := conn.ExecContext(context.Background(), "SET jit_dump_bitcode = on"); err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Errorf("SET by an ordinary role: %v", err)
	}
}
