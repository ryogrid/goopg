package testport

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_CopyProgram pins M0150-0150: COPY … FROM / TO PROGRAM runs the
// command through the shell in the data directory (copy.c OpenPipeStream),
// reads its standard output / writes its standard input, and fails a COPY
// whose program does not exit 0 with 38000 program "…" failed and
// wait_result_to_str's detail. A program killed by SIGPIPE after COPY FROM
// stopped at \. is not an error. Only pg_execute_server_program may do it.
// Expected values are PostgreSQL 18.3's.
func TestPort_CopyProgram(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "copyprogram")
	n.Start()
	out := filepath.Join(t.TempDir(), "out.txt")

	n.SafePSQL("postgres", `create table cp(a int, b text);
copy cp from program 'printf "1\tx\n2\ty\n"';
copy cp from program 'printf "3,z\n"' with (format csv);
copy cp from program 'printf "4\tw\n\\.\n"; yes "5	v"'`)
	if got := n.SafePSQL("postgres", "select string_agg(a || b, ',' order by a) from cp"); got != "1x,2y,3z,4w" {
		t.Errorf("rows: got %q", got)
	}
	n.SafePSQL("postgres", "copy (select a, b from cp order by a) to program 'cat > "+out+"'")
	if b, err := os.ReadFile(out); err != nil || string(b) != "1\tx\n2\ty\n3\tz\n4\tw\n" {
		t.Errorf("COPY TO PROGRAM wrote %q, %v", b, err)
	}
	pwd := filepath.Join(t.TempDir(), "pwd.txt")
	n.SafePSQL("postgres", "copy cp to program 'pwd > "+pwd+"'")
	if b, err := os.ReadFile(pwd); err != nil || !strings.HasSuffix(strings.TrimSpace(string(b)), filepath.Base(n.DataDir())) {
		t.Errorf("the program's working directory: %q, %v (data directory %s)", b, err, n.DataDir())
	}
	for _, tc := range []struct{ sql, want string }{
		{"copy cp from program 'printf \"9\\tq\\n\"; exit 3'", `ERROR:  program "printf "9\tq\n"; exit 3" failed` + "\nDETAIL:  child process exited with exit code 3"},
		{"copy cp from program 'exit 127'", "DETAIL:  command not found"},
		{"copy cp to program 'exit 2'", "DETAIL:  child process exited with exit code 2"},
		{"copy cp to program 'kill -TERM $$'", "DETAIL:  child process was terminated by signal 15: Terminated"},
		{"create role cpu login; set role cpu; copy cp from program 'true'", `ERROR:  permission denied to COPY to or from an external program` + "\nDETAIL:  Only roles with privileges of the \"pg_execute_server_program\" role may COPY to or from an external program."},
	} {
		_, err := n.PSQL("postgres", tc.sql)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: want %q in %v", tc.sql, tc.want, err)
		}
	}
	if got := n.SafePSQL("postgres", "select count(*) from cp"); got != "4" {
		t.Errorf("failed COPYs must not keep rows: count %q", got)
	}
}
