package postmaster

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/lib/pq"

	"github.com/goopg/goopg/internal/extension"
	"github.com/goopg/goopg/internal/initdb"
)

// TestExtensionScripts runs testdata/extension/script.sql, a statement a line,
// with the extensions of testdata/extension/extension and compares the results
// with PostgreSQL 18.3's. To make the expected output again, start a server
// with
//
//	extension_control_path = '<this directory>/testdata/extension:$system'
//
// and pass the URL of an empty database in GOOPG_EXTENSION_ORACLE.
func TestExtensionScripts(t *testing.T) {
	script, err := os.ReadFile("testdata/extension/script.sql")
	if err != nil {
		t.Fatal(err)
	}
	const expected = "testdata/extension/script.expected"
	if url := os.Getenv("GOOPG_EXTENSION_ORACLE"); url != "" {
		if err := os.WriteFile(expected, []byte(runStatements(t, url, string(script))), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(expected)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range readExtensions(t, "testdata/extension/extension") {
		extension.Register(e)
		t.Cleanup(func() { extension.Unregister(e) })
	}
	dir := t.TempDir()
	if err := initdb.Init(initdb.Options{DataDir: dir}); err != nil {
		t.Fatal(err)
	}
	s := startDBIDRestartServer(t, dir)
	defer s.close(t)
	got := runStatements(t, "postgres://postgres@"+s.addr+"/postgres?sslmode=disable", string(script))
	w, g := strings.Split(string(want), "\n\n"), strings.Split(got, "\n\n")
	for i := range min(len(w), len(g)) {
		if w[i] != g[i] {
			t.Errorf("PostgreSQL:\n%s\ngoopg:\n%s", w[i], g[i])
		}
	}
}

var controlLine = regexp.MustCompile(`(?m)^(\w+) = '?(.*?)'?$`)

// readExtensions reads control files and scripts as PostgreSQL has them.
func readExtensions(t *testing.T, dir string) (out []*extension.Extension) {
	files, err := filepath.Glob(dir + "/*.control")
	if err != nil || len(files) == 0 {
		t.Fatalf("no control files: %v", err)
	}
	for _, f := range files {
		text, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		name := strings.TrimSuffix(filepath.Base(f), ".control")
		e := &extension.Extension{Name: name, Superuser: true, Scripts: map[string]string{}}
		for _, m := range controlLine.FindAllStringSubmatch(string(text), -1) {
			switch m[1] {
			case "default_version":
				e.DefaultVersion = m[2]
			case "comment":
				e.Comment = m[2]
			case "schema":
				e.Schema = m[2]
			case "relocatable":
				e.Relocatable = m[2] == "true"
			case "superuser":
				e.Superuser = m[2] == "true"
			case "trusted":
				e.Trusted = m[2] == "true"
			case "requires":
				e.Requires = strings.Split(m[2], ", ")
			case "no_relocate":
				e.NoRelocate = strings.Split(m[2], ", ")
			default:
				t.Fatalf("%s: %s", f, m[0])
			}
		}
		scripts, _ := filepath.Glob(dir + "/" + name + "--*.sql")
		for _, s := range scripts {
			text, err := os.ReadFile(s)
			if err != nil {
				t.Fatal(err)
			}
			e.Scripts[strings.TrimSuffix(strings.TrimPrefix(filepath.Base(s), name+"--"), ".sql")] = string(text)
		}
		out = append(out, e)
	}
	return out
}

// runStatements returns every statement with its rows, notices and error,
// separated by empty lines.
func runStatements(t *testing.T, url, script string) string {
	base, err := pq.NewConnector(url)
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	report := func(e *pq.Error) {
		fmt.Fprintf(&out, "%s %s: %s\n", e.Severity, e.Code, e.Message)
		where := e.Where
		if e.InternalQuery != "" {
			// goopg has no internal queries in its errors: it shows the
			// statement in the context.
			where = fmt.Sprintf("SQL statement \"%s\"\n%s", strings.TrimSuffix(e.InternalQuery, ";"), where)
		}
		for _, f := range [][2]string{{"DETAIL", e.Detail}, {"HINT", e.Hint}, {"CONTEXT", where}} {
			if f[1] != "" {
				fmt.Fprintf(&out, "%s: %s\n", f[0], f[1])
			}
		}
	}
	db := sql.OpenDB(pq.ConnectorWithNoticeHandler(base, report))
	defer db.Close()
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for _, stmt := range strings.Split(strings.TrimSpace(script), "\n") {
		fmt.Fprintf(&out, "%s\n", stmt)
		if err := queryInto(ctx, conn, stmt, &out); err != nil {
			e, ok := err.(*pq.Error)
			if !ok {
				t.Fatalf("%s: %v", stmt, err)
			}
			report(e)
		}
		out.WriteString("\n")
	}
	return out.String()
}

func queryInto(ctx context.Context, conn *sql.Conn, stmt string, out *strings.Builder) error {
	rows, err := conn.QueryContext(ctx, stmt)
	if err != nil {
		return err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return err
	}
	for rows.Next() {
		vals, ptrs := make([]sql.NullString, len(cols)), make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return err
		}
		for i, v := range vals {
			if i > 0 {
				out.WriteString(" | ")
			}
			out.WriteString(v.String)
		}
		out.WriteString("\n")
	}
	return rows.Err()
}
