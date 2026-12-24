package testport

import (
	"context"
	"database/sql"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_CurrentOf compares current_of.sql with what PostgreSQL 18.3 prints for
// it, and then looks at rows that another transaction changes meanwhile.
func TestPort_CurrentOf(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "currentof", "--encoding=UTF8", "--locale=C")
	n.Start()
	defer n.Stop("fast")
	script, err := os.Open("testdata/current_of.sql")
	if err != nil {
		t.Fatal(err)
	}
	defer script.Close()
	want, err := os.ReadFile("testdata/current_of.txt")
	if err != nil {
		t.Fatal(err)
	}
	install := filepath.Join(repo, "postgres", "local_install")
	cmd := exec.Command(filepath.Join(install, "bin", "psql"), "-X", "-q", "-A", "-t", "-d", n.ConnStr())
	cmd.Env = append(os.Environ(), "LC_ALL=C", "LD_LIBRARY_PATH="+filepath.Join(install, "lib"))
	cmd.Stdin = script
	got, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("psql: %v\n%s", err, got)
	}
	g, w := strings.Split(string(got), "\n"), strings.Split(string(want), "\n")
	for i := range max(len(g), len(w)) {
		if i >= len(g) || i >= len(w) || g[i] != w[i] {
			t.Fatalf("line %d of the output differs from current_of.txt\ngot  %q\nwant %q", i+1,
				strings.Join(g[min(i, len(g)):min(i+5, len(g))], "\n"), strings.Join(w[min(i, len(w)):min(i+5, len(w))], "\n"))
		}
	}
	t.Run("foreign", func(t *testing.T) { currentOfForeign(t, n.ConnStr()+" sslmode=disable") })
	t.Run("concurrent", func(t *testing.T) { currentOfConcurrent(t, n.ConnStr()+" sslmode=disable") })
}

// currentOfForeign: a tree with a foreign member is refused before the remote
// server is asked. PostgreSQL refuses it when the foreign scan returns a row.
func currentOfForeign(t *testing.T, dsn string) {
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`create extension if not exists postgres_fdw;
		create server nowhere foreign data wrapper postgres_fdw options (host '127.0.0.1', port '1');
		create user mapping for current_user server nowhere;
		create table fp(k int, v int) partition by list(k);
		create table fp1 partition of fp for values in (1);
		create foreign table fp2 partition of fp for values in (2) server nowhere;
		insert into fp1 values (1,10),(1,11)`); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"update fp set v = 0 where current of c", "delete from fp where current of c", "update fp2 set v = 0 where current of c",
		"update fp set v = 0 from fp1 where current of c", "with d as (delete from fp where current of c returning *) select * from d"} {
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec("declare c cursor for select * from fp1; move c"); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(s); err == nil || !strings.Contains(err.Error(), "WHERE CURRENT OF is not supported for this table type") {
			t.Errorf("%s: %v", s, err)
		}
		tx.Rollback() //nolint:errcheck
	}
}

// currentOfConcurrent: a cursor without FOR UPDATE does not lock its rows. The
// newest version of the row is changed, whatever is in it, and a deleted row is
// left alone.
func currentOfConcurrent(t *testing.T, dsn string) {
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	for _, s := range []string{"create table con(k int, v int) partition by list(k)", "create table con1 partition of con for values in (1)",
		"create table con2 partition of con for values in (2)"} {
		if _, err := db.ExecContext(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		name, other string
		open        bool // the other transaction is still open when the cursor's row is changed
		want        string
	}{
		{"updated", "update con set v = v + 100 where v = 21", false, "1/10 2/20 2/122"},
		{"being updated", "update con set v = v + 100 where v = 21", true, "1/10 2/20 2/122"},
		{"deleted", "delete from con where v = 21", false, "1/10 2/20"},
		{"being deleted", "delete from con where v = 21", true, "1/10 2/20"},
	} {
		t.Run(c.name, func(t *testing.T) {
			exec := func(q interface {
				ExecContext(context.Context, string, ...any) (sql.Result, error)
			}, s string, args ...any) {
				t.Helper()
				if _, err := q.ExecContext(ctx, s, args...); err != nil {
					t.Fatalf("%s: %v", s, err)
				}
			}
			exec(db, "truncate con")
			exec(db, "insert into con values (1,10),(2,20),(2,21)")
			a, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer a.Rollback() //nolint:errcheck
			exec(a, "declare c cursor for select * from con where v < 30")
			exec(a, "move 3 from c")
			b, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer b.Rollback() //nolint:errcheck
			exec(b, c.other)
			done := make(chan error, 1)
			if c.open {
				go func() {
					_, err := a.ExecContext(ctx, "update con set v = v + $1 where current of c", 1)
					done <- err
				}()
				select {
				case err := <-done:
					t.Fatalf("the update did not wait: %v", err)
				case <-time.After(500 * time.Millisecond):
				}
				exec(b, "commit")
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			} else {
				exec(b, "commit")
				exec(a, "update con set v = v + $1 where current of c", 1)
			}
			exec(a, "commit")
			var got string
			if err := db.QueryRowContext(ctx, "select string_agg(k||'/'||v, ' ' order by v) from con").Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got != c.want {
				t.Fatalf("got %s, want %s", got, c.want)
			}
		})
	}
}
