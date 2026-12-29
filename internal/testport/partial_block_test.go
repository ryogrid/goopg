package testport

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/cluster"
)

// TestPort_PartialBlockAfterCrash starts a server whose relation files, those of
// the catalogs and all forks too, end in a partial block. That is what a crash
// leaves of an extension; PostgreSQL ignores it (_mdnblocks).
func TestPort_PartialBlockAfterCrash(t *testing.T) {
	c := newCluster(t, "partial_block")
	mustInitStart(t, c)
	run := func(q, want string) {
		t.Helper()
		r := runPSQL(t, c, "-qAt", "-v", "ON_ERROR_STOP=1", "-c", q)
		if got := strings.TrimSpace(r.Stdout); r.ExitCode != 0 || got != want {
			t.Fatalf("%s: %q %s, want %q", q, got, r.Stderr, want)
		}
	}
	run(`create extension amcheck;
		create table t (id int primary key, v text);
		create unlogged table u (id int primary key);
		create function fill(a int, b int) returns void language sql as
		$$ insert into t select i, (select string_agg(md5(i || '/' || j), '') from generate_series(1, 200) j) from generate_series(a, b) i $$`, "")
	run("select fill(1, 300)", "")
	run("vacuum t", "")
	const sum = "select count(*), md5(string_agg(md5(v), '' order by id)) from t"
	before := strings.TrimSpace(runPSQL(t, c, "-qAt", "-c", sum).Stdout)
	run("insert into u values (1)", "")
	if err := c.Kill(); err != nil {
		t.Fatal(err)
	}

	files := 0
	name := regexp.MustCompile(`^[0-9]+(_fsm|_vm|_init)?$`)
	for _, dir := range []string{"base", "global"} {
		if err := filepath.WalkDir(filepath.Join(c.DataDir(), dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !name.MatchString(d.Name()) {
				return err
			}
			f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
			if err != nil {
				return err
			}
			defer f.Close()
			_, err = f.Write([]byte(strings.Repeat("x", 1000)))
			files++
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	if files < 100 {
		t.Fatalf("only %d relation files", files)
	}

	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	run(sum, before)
	run("select count(*) from u", "0")
	run("select fill(301, 600); insert into u select generate_series(1, 2000)", "")
	run("select count(*), count(distinct v), min(length(v)) from t", "600|600|6400")
	run("select count(*) from verify_heapam('t', check_toast => true)", "0")
	run("select count(bt_index_check(indexrelid)) from pg_index where indrelid = 't'::regclass", "1")
	run("create table t2 as select * from t", "")
	run("vacuum full t", "")
	run("select count(*) from t2 join t using (id, v)", "600")
	if err := c.Restart(cluster.ShutdownFast); err != nil {
		t.Fatal(err)
	}
	run("select count(*), count(distinct v), min(length(v)) from t", "600|600|6400")
}
