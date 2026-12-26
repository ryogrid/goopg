package parser

import (
	"fmt"
	"strings"
	"testing"
)

// TestParseNamedArgColonEqual covers the legacy `name := value` named-argument
// spelling that `pg_amcheck` emits for the amcheck SQL surface (M0110-0003 S5).
// The values land in fc.Args in the order written and the names in fc.ArgNames.
func TestParseNamedArgColonEqual(t *testing.T) {
	cases := []struct {
		name     string
		sql      string
		wantArgs int
	}{
		{
			// pg_amcheck prepare_btree_command (non-parent form).
			name:     "bt_index_check",
			sql:      `SELECT bt_index_check(index := c.oid, heapallindexed := false)`,
			wantArgs: 2,
		},
		{
			// pg_amcheck prepare_btree_command (parent form, with checkunique).
			name:     "bt_index_parent_check",
			sql:      `SELECT bt_index_parent_check(index := c.oid, heapallindexed := false, rootdescend := false, checkunique := true)`,
			wantArgs: 4,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stmts, err := Parse(tc.sql)
			if err != nil {
				t.Fatalf("Parse error: %v", err)
			}
			if len(stmts) != 1 {
				t.Fatalf("expected 1 stmt, got %d", len(stmts))
			}
			sel, ok := stmts[0].(*SelectStmt)
			if !ok {
				t.Fatalf("expected *SelectStmt, got %T", stmts[0])
			}
			args := targetFuncArgs(sel)
			if args == nil {
				t.Fatalf("no *FuncCall found in parsed statement")
			}
			if len(args) != tc.wantArgs {
				t.Fatalf("expected %d positional args after name-stripping, got %d", tc.wantArgs, len(args))
			}
		})
	}
}

// TestParseNamedArgColonEqualFromSRF covers the FROM-clause SRF sibling path:
// pg_amcheck's prepare_heap_command emits verify_heapam(...) with `:=` named
// arguments inside a comma-join with pg_class (an implicit-LATERAL correlation).
// Parsing must keep the six positional args in order; the
// `c.oid` correlated reference parses as a ColumnRef (lateral *resolution* is a
// separate planner concern, intentionally not exercised here).
func TestParseNamedArgColonEqualFromSRF(t *testing.T) {
	sql := `SELECT v.blkno FROM pg_catalog.pg_class c, ` +
		`verify_heapam(relation := c.oid, on_error_stop := false, check_toast := false, ` +
		`skip := 'none', startblock := 0, endblock := 0) v`
	stmts, err := Parse(sql)
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	sel, ok := stmts[0].(*SelectStmt)
	if !ok {
		t.Fatalf("expected *SelectStmt, got %T", stmts[0])
	}
	var tf *TableFuncRef
	for i := range sel.From {
		if sel.From[i].TableFunc != nil {
			tf = sel.From[i].TableFunc
			break
		}
	}
	if tf == nil {
		t.Fatalf("no TableFuncRef found in FROM clause")
	}
	if tf.Name != "verify_heapam" {
		t.Fatalf("expected verify_heapam SRF, got %q", tf.Name)
	}
	if len(tf.Args) != 6 {
		t.Fatalf("expected 6 positional args after name-stripping, got %d", len(tf.Args))
	}
	// First positional arg is the correlated `c.oid` reference.
	if _, ok := tf.Args[0].(*ColumnRef); !ok {
		t.Fatalf("expected first arg to be *ColumnRef (c.oid), got %T", tf.Args[0])
	}
}

// TestParseSchemaQualifiedFromSRF covers M0110-0003 AC-002 gap #5: pg_amcheck
// builds each per-relation heap check as
//
//	FROM pg_catalog.pg_class c, "public".verify_heapam(...) v
//
// i.e. it qualifies the SRF with the *relation's* schema (here public), not
// pg_catalog. Previously goopg's FROM-clause range-var path only accepted an
// unqualified or pg_catalog-qualified SRF name, so the user-schema-qualified
// form fell through to the derived-subquery branch and failed with
// `expected ')' after subquery in FROM (got ()`. The parser must now dispatch a
// schema-qualified `name(args)` in FROM as a TableFunc, discarding the schema
// qualifier and dispatching builtins (verify_heapam) by their bare lowercased
// name. Both the quoted (`"public".`) and bare (`public.`) qualifiers are
// covered, since pg_amcheck quotes identifiers.
func TestParseSchemaQualifiedFromSRF(t *testing.T) {
	cases := []struct {
		name string
		sql  string
	}{
		{
			name: "quoted_schema",
			sql: `SELECT v.blkno FROM pg_catalog.pg_class c, ` +
				`"public".verify_heapam(relation := c.oid, on_error_stop := false, ` +
				`check_toast := false, skip := 'none', startblock := 0, endblock := 0) v`,
		},
		{
			name: "bare_schema",
			sql: `SELECT v.blkno FROM pg_catalog.pg_class c, ` +
				`public.verify_heapam(relation := c.oid, on_error_stop := false, ` +
				`check_toast := false, skip := 'none', startblock := 0, endblock := 0) v`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stmts, err := Parse(tc.sql)
			if err != nil {
				t.Fatalf("Parse error: %v", err)
			}
			sel, ok := stmts[0].(*SelectStmt)
			if !ok {
				t.Fatalf("expected *SelectStmt, got %T", stmts[0])
			}
			var tf *TableFuncRef
			for i := range sel.From {
				if sel.From[i].TableFunc != nil {
					tf = sel.From[i].TableFunc
					break
				}
			}
			if tf == nil {
				t.Fatalf("no TableFuncRef found in FROM clause")
			}
			// Schema qualifier is discarded; the builtin dispatches by bare name.
			if tf.Name != "verify_heapam" {
				t.Fatalf("expected verify_heapam SRF, got %q", tf.Name)
			}
			if len(tf.Args) != 6 {
				t.Fatalf("expected 6 positional args after name-stripping, got %d", len(tf.Args))
			}
			if _, ok := tf.Args[0].(*ColumnRef); !ok {
				t.Fatalf("expected first arg to be *ColumnRef (c.oid), got %T", tf.Args[0])
			}
		})
	}
}

// TestParseNamedArgColonEqualEquivalentToFatArrow confirms `:=` and `=>` produce
// the same positional argument list, so the two spellings are interchangeable.
func TestParseNamedArgColonEqualEquivalentToFatArrow(t *testing.T) {
	colonEq, err := Parse(`SELECT bt_index_check(index := c.oid, heapallindexed := false)`)
	if err != nil {
		t.Fatalf("Parse(:=) error: %v", err)
	}
	fatArrow, err := Parse(`SELECT bt_index_check(index => c.oid, heapallindexed => false)`)
	if err != nil {
		t.Fatalf("Parse(=>) error: %v", err)
	}
	a := targetFuncArgs(colonEq[0].(*SelectStmt))
	b := targetFuncArgs(fatArrow[0].(*SelectStmt))
	if a == nil || b == nil {
		t.Fatalf("missing FuncCall: := %v, => %v", a, b)
	}
	if len(a) != len(b) {
		t.Fatalf(":= produced %d args, => produced %d", len(a), len(b))
	}
}

// targetFuncArgs returns the Args of the first *FuncCall in the select's target
// list, or nil if there is none.
func targetFuncArgs(sel *SelectStmt) []Expr {
	for _, tgt := range sel.Targets {
		if fc, ok := tgt.Expr.(*FuncCall); ok {
			return fc.Args
		}
	}
	return nil
}

func TestParseArgNames(t *testing.T) {
	names := func(sql string) ([]string, bool) {
		stmts, err := Parse(sql)
		if err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		switch st := stmts[0].(type) {
		case *CallStmt:
			return st.ArgNames, st.Variadic
		case *SelectStmt:
			if len(st.From) > 0 {
				tf := st.From[0].TableFunc
				if tf.RowsFuncs != nil {
					return tf.RowsFuncs[0].ArgNames, tf.RowsFuncs[0].Variadic
				}
				return tf.ArgNames, tf.Variadic
			}
			fc := st.Targets[0].Expr.(*FuncCall)
			return fc.ArgNames, fc.ExplicitArray()
		}
		return nil, false
	}
	for _, call := range []string{"SELECT f(%s)", "SELECT * FROM f(%s)", "SELECT * FROM ROWS FROM (f(%s), g(1))", "CALL f(%s)"} {
		for args, want := range map[string]string{
			`1, 2`:                            "[] false",
			`1, b => 2`:                       `["" "b"] false`,
			`a := 1, "B c" => 2`:              `["a" "B c"] false`,
			`1, VARIADIC v`:                   "[] true",
			`1, VARIADIC c => ARRAY[1, 2]`:    `["" "c"] true`,
			`1, VARIADIC c => '{1,2}'::int[]`: `["" "c"] true`,
		} {
			sql := fmt.Sprintf(call, args)
			if n, v := names(sql); fmt.Sprintf("%q %v", n, v) != want {
				t.Errorf("%s: %q %v, want %s", sql, n, v, want)
			}
		}
		for args, want := range map[string]struct {
			msg string
			off int // of the caret in args
		}{
			`a => 1, 2`:              {"positional argument cannot follow named argument", 8},
			`a => 1, b => 2, a := 3`: {`argument name "a" used more than once`, 16},
			`VARIADIC v, 2`:          {`syntax error at or near ","`, 10},
			`1 + 2 => 3`:             {`syntax error at or near "=>"`, 6},
		} {
			sql := fmt.Sprintf(call, args)
			_, err := Parse(sql)
			se, ok := err.(*SyntaxError)
			if !ok || !strings.HasPrefix(se.Error(), want.msg) || se.Pos != strings.Index(call, "%s")+want.off {
				t.Errorf("%s: %v (%+v)", sql, err, se)
			}
		}
	}
}

func TestArgListSQL(t *testing.T) {
	if got := ArgListSQL([]string{"1", "v"}, []string{"", "B c"}, true); got != `1, VARIADIC "B c" => v` {
		t.Error(got)
	}
}
