package executor

import (
	"errors"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage"
)

// TestUnreadableRowIsAnError: a statement or a check that meets a row which
// cannot be decoded fails, instead of passing over the row and reporting success.
func TestUnreadableRowIsAnError(t *testing.T) {
	for _, c := range []struct{ name, setup, sql string }{
		{"UPDATE", "", "UPDATE t SET b = b + 1"},
		{"DELETE", "", "DELETE FROM t"},
		{"DELETE with a condition", "", "DELETE FROM t WHERE c = 'y'"},
		{"UPDATE by an index", "CREATE INDEX ON t (a)", "UPDATE t SET b = 3 WHERE a = 2"},
		{"SELECT", "", "SELECT * FROM t"},
		{"CREATE INDEX", "", "CREATE INDEX ON t (b)"},
		{"NULLS NOT DISTINCT", "CREATE UNIQUE INDEX ON t (b) NULLS NOT DISTINCT", "INSERT INTO t VALUES (4, NULL, 'x')"},
		{"foreign key added", "CREATE TABLE p (a int PRIMARY KEY); INSERT INTO p VALUES (1), (2)", "ALTER TABLE t ADD FOREIGN KEY (a) REFERENCES p"},
		{"referenced row deleted", "CREATE TABLE p (a int PRIMARY KEY); INSERT INTO p VALUES (1), (2), (3); ALTER TABLE t ADD FOREIGN KEY (a) REFERENCES p", "DELETE FROM p WHERE a = 3"},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx, _, cleanup := newDDLFixture(t)
			defer cleanup()
			setup := "CREATE TABLE t (a int, b int, c text); INSERT INTO t VALUES (1, 1, 'x'), (2, 2, 'y'); " + c.setup
			for _, sql := range strings.Split(strings.TrimSuffix(setup, "; "), "; ") {
				if _, err := runSQLCtxErr(t, ctx, sql); err != nil {
					t.Fatalf("%s: %v", sql, err)
				}
			}
			tbl, ok := ctx.Catalog.LookupTable(parser.ObjectName{Name: "t"})
			if !ok {
				t.Fatal("no table t")
			}
			s, err := ctx.Pool.Pin(storage.BufferTag{Rel: ctx.Catalog.RelFileNode(tbl)})
			if err != nil {
				t.Fatal(err)
			}
			item, err := storage.PageGetItemID(s.Page(), 2)
			if err != nil {
				t.Fatal(err)
			}
			// c gets a length beyond the end of the tuple.
			s.Page()[int(item.Offset)+int(item.Length)-2] = 0x7f
			ctx.Pool.Unpin(s)

			_, err = runSQLCtxErr(t, ctx, c.sql)
			var e *ExecError
			if !errors.As(err, &e) || e.Code != "XX001" {
				t.Errorf("%s: %v, want an error XX001", c.sql, err)
			}
		})
	}
}
