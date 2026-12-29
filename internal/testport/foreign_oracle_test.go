package testport

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

var psqlNoise = regexp.MustCompile(`(?m)^psql:[^ ]*: |^LOCATION:.*\n`)

// TestPort_ForeignScripts runs the scripts of testdata/foreign with psql -a and
// compares what it prints with what PostgreSQL 18.3 printed for them:
//
//	psql -X -a -f NAME.sql 2>&1 | sed -E 's/^psql:[^ ]*: //; /^LOCATION:/d'
//
// with the installation's library directory replaced by extension.PkgLibDir.
func TestPort_ForeignScripts(t *testing.T) { runOracleScripts(t, "foreign") }

// TestPort_ExtensionScripts does the same for testdata/extension: libraries,
// LANGUAGE c functions and extensions.
func TestPort_ExtensionScripts(t *testing.T) { runOracleScripts(t, "extension") }

// TestPort_DMLScripts does the same for testdata/dml: INSERT, UPDATE, DELETE,
// MERGE and COPY on local tables.
func TestPort_DMLScripts(t *testing.T) { runOracleScripts(t, "dml") }

// TestPort_TableScripts does the same for testdata/tables: CREATE and ALTER
// TABLE with constraints, partitions and parents.
func TestPort_TableScripts(t *testing.T) { runOracleScripts(t, "tables") }
// TestPort_TypeScripts does the same for testdata/types: the resolution of
// functions, domains and the output of values.
func TestPort_TypeScripts(t *testing.T) { runOracleScripts(t, "types") }

// TestPort_ForeignPartitionScripts does the same for testdata/foreign_partitions:
// DDL of partitioned tables with postgres_fdw partitions. The server restarts after
// each group of DDL.
func TestPort_ForeignPartitionScripts(t *testing.T) {
	if restartMode(t) == "" {
		t.Setenv("GOOPG_SCRIPT_RESTART", "fast")
	}
	runOracleScripts(t, "foreign_partitions")
}

// TestPort_DecodingScripts does the same for testdata/decoding: test_decoding with
// values out of line.
func TestPort_DecodingScripts(t *testing.T) {
	runOracleScripts(t, "decoding", "wal_level = logical")
}

func runOracleScripts(t *testing.T, dir string, conf ...string) {
	if testing.Short() {
		t.Skip("skipping cluster test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	scripts, err := filepath.Glob("testdata/" + dir + "/*.sql")
	if err != nil || len(scripts) == 0 {
		t.Fatalf("no scripts: %v", err)
	}
	for _, script := range scripts {
		name := filepath.Base(script[:len(script)-len(".sql")])
		t.Run(name, func(t *testing.T) {
			want, err := os.ReadFile(script[:len(script)-len(".sql")] + ".expected")
			if err != nil {
				t.Fatal(err)
			}
			n := tapnode.NewGoopg(t, repo, "main")
			for _, c := range conf {
				n.AppendConf(c)
			}
			n.Start()
			cmd := n.PSQLCommandsCmd(n.ConnStr())
			cmd.Args = append(cmd.Args, "-a")
			var out string
			if restartMode(t) != "" {
				text, err := os.ReadFile(script)
				if err != nil {
					t.Fatal(err)
				}
				out = withRestarts(t, n, cmd, string(text), true)
			} else {
				cmd.Args = append(cmd.Args, "-f", script)
				printed, _ := cmd.CombinedOutput()
				out = string(printed)
			}
			got := psqlNoise.ReplaceAllString(out, "")
			if got != string(want) {
				t.Errorf("output differs from PostgreSQL's:\n%s", scriptDiff(t, string(want), got))
			}
		})
	}
}

func scriptDiff(t *testing.T, want, got string) string {
	t.Helper()
	dir := t.TempDir()
	for name, text := range map[string]string{"postgres": want, "goopg": got} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("diff", "-U3", "postgres", "goopg")
	cmd.Dir = dir
	out, _ := cmd.CombinedOutput()
	return string(out)
}
