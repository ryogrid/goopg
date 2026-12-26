package testport

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/lib/pq"

	"github.com/goopg/goopg/internal/testutil/cluster"
)

// permissionsOracle rewrites the expected answers of the permission scripts
// from a running PostgreSQL 18.3.
var permissionsOracle = flag.String("permissions-oracle", "", "connection string of a scratch PostgreSQL to take the expected answers from")

// TestPort_DDLPermissions runs each script of testdata/permissions, one
// statement per line, or "[role] statement" for one that role o<role> runs in
// a transaction of its own that is rolled back, and compares every answer with PostgreSQL's.
func TestPort_DDLPermissions(t *testing.T) {
	for _, name := range []string{"roles", "objects", "moved"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()
			script := "testdata/permissions/" + name + ".sql"
			answers := "testdata/permissions/" + name + ".txt"
			if *permissionsOracle != "" {
				db, err := sql.Open("postgres", *permissionsOracle)
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				conn, err := db.Conn(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				if err := os.WriteFile(answers, []byte(strings.Join(permissionAnswers(t, ctx, conn, script), "\n")+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			want, err := os.ReadFile(answers)
			if err != nil {
				t.Fatal(err)
			}
			c := newCluster(t, "ddlperm")
			mustInitStart(t, c)
			defer func() { _ = c.Stop(cluster.ShutdownImmediate) }()
			db, conn := scConn(t, c, ctx)
			defer db.Close()
			defer conn.Close()
			got := permissionAnswers(t, ctx, conn, script)
			for i, w := range strings.Split(strings.TrimSuffix(string(want), "\n"), "\n") {
				if i >= len(got) {
					t.Fatalf("no answer for: %s", w)
				}
				if got[i] != w {
					t.Errorf("got  %s\nwant %s", got[i], w)
				}
			}
		})
	}
}

// permissionAnswers gives one line per statement: the statement, and its rows
// or its error.
func permissionAnswers(t *testing.T, ctx context.Context, conn *sql.Conn, script string) []string {
	t.Helper()
	f, err := os.Open(script)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []string
	in := bufio.NewScanner(f)
	for in.Scan() {
		q := in.Text()
		if q == "" || strings.HasPrefix(q, "--") {
			continue
		}
		role, stmt, byRole := strings.Cut(q, "] ")
		if role, byRole = strings.CutPrefix(role, "["); !byRole {
			out = append(out, q+" => "+permissionAnswer(ctx, conn, q))
			continue
		}
		for _, s := range []string{"BEGIN", "SET LOCAL ROLE o" + role} {
			if a := permissionAnswer(ctx, conn, s); a != "ok" {
				t.Fatalf("%s before %s: %s", s, q, a)
			}
		}
		out = append(out, q+" => "+permissionAnswer(ctx, conn, stmt))
		if a := permissionAnswer(ctx, conn, "ROLLBACK"); a != "ok" {
			t.Fatalf("ROLLBACK after %s: %s", q, a)
		}
	}
	if err := in.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func permissionAnswer(ctx context.Context, conn *sql.Conn, q string) string {
	rows, err := conn.QueryContext(ctx, q)
	if err == nil {
		defer rows.Close()
		cols, _ := rows.Columns()
		var lines []string
		for rows.Next() {
			vals, ptrs := make([]sql.NullString, len(cols)), make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err = rows.Scan(ptrs...); err != nil {
				break
			}
			fields := make([]string, len(cols))
			for i, v := range vals {
				fields[i] = v.String
			}
			lines = append(lines, strings.Join(fields, "|"))
		}
		if err == nil {
			err = rows.Err()
		}
		if err == nil {
			return strings.TrimSpace("ok " + strings.Join(lines, " / "))
		}
	}
	var pe *pq.Error
	if !errors.As(err, &pe) {
		return err.Error()
	}
	s := fmt.Sprintf("%s %s", pe.Code, pe.Message)
	if pe.Detail != "" {
		s += " | " + pe.Detail
	}
	return strings.ReplaceAll(s, "\n", " ")
}
