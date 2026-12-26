package parser

import (
	"testing"
)

func TestPartitionColGeneratedExprParsed(t *testing.T) {
	sql := `CREATE TABLE parttbl2 PARTITION OF parttbl
  (d WITH OPTIONS GENERATED ALWAYS AS (a + b + 1000) STORED)
  FOR VALUES IN (2)`
	stmts, err := Parse(sql)
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}
	if len(stmts) == 0 {
		t.Fatal("no stmts")
	}
	ct := stmts[0].(*CreateTableStmt)
	poc := ct.PartitionOf
	if poc == nil {
		t.Fatal("no PartitionOf")
	}
	if len(poc.ColumnOptions) != 1 {
		t.Fatalf("expected 1 ColumnOptions, got %d: %v", len(poc.ColumnOptions), poc.ColumnOptions)
	}
	cg := poc.ColumnOptions[0]
	if cg.Name != "d" || !cg.GeneratedAlways || cg.GeneratedVirtual {
		t.Errorf("expected a stored generated column d, got %+v", cg)
	}
	if cg.GeneratedExpr != "a + b + 1000" {
		t.Errorf("expected GeneratedExpr='a + b + 1000', got %q", cg.GeneratedExpr)
	}
}

// TestPartitionChildWithStorageParams covers DU-002 slice 191: a leaf partition
// child may carry a WITH (storage params) clause after FOR VALUES. The parser
// previously stopped at FOR VALUES and rejected the trailing WITH.
func TestPartitionChildWithStorageParams(t *testing.T) {
	sql := `CREATE TABLE leaf PARTITION OF parent FOR VALUES IN (1) WITH (fillfactor=70)`
	stmts, err := Parse(sql)
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}
	ct := stmts[0].(*CreateTableStmt)
	if ct.PartitionOf == nil {
		t.Fatal("no PartitionOf")
	}
	if got := ct.With["fillfactor"]; got != "70" {
		t.Errorf("expected With[fillfactor]=70, got %q (With=%v)", got, ct.With)
	}
}

// TestPartitionChildWithStorageParamsAfterSubPartitionBy ensures the WITH clause
// is parsed even when the child is itself sub-partitioned (the executor rejects
// storage params on a partitioned child, but the parse must succeed so the
// executor can emit the proper error).
func TestPartitionChildWithStorageParamsAfterSubPartitionBy(t *testing.T) {
	sql := `CREATE TABLE mid PARTITION OF top FOR VALUES IN (1) PARTITION BY RANGE (id) WITH (fillfactor=70)`
	stmts, err := Parse(sql)
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}
	ct := stmts[0].(*CreateTableStmt)
	if ct.PartitionBy == nil {
		t.Fatal("expected PartitionBy on sub-partitioned child")
	}
	if got := ct.With["fillfactor"]; got != "70" {
		t.Errorf("expected With[fillfactor]=70, got %q (With=%v)", got, ct.With)
	}
}

// TestPartitionChildUsingClause covers DU-002 slice 193: a leaf partition child
// may carry a USING <access_method> clause (after FOR VALUES / PARTITION BY,
// before WITH), exactly like the non-partition CREATE TABLE path. The PG grammar
// is OptPartitionSpec table_access_method_clause OptWith OnCommitOption
// OptTableSpace, so USING precedes WITH. The parser previously stopped before
// USING, leaving it unconsumed so the statement failed with a syntax error.
// goopg has a single heap access method, so the name is accepted and discarded;
// the parse must simply succeed.
func TestPartitionChildUsingClause(t *testing.T) {
	sql := `CREATE TABLE leaf PARTITION OF parent FOR VALUES IN (1) USING heap`
	stmts, err := Parse(sql)
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}
	ct := stmts[0].(*CreateTableStmt)
	if ct.PartitionOf == nil {
		t.Fatal("no PartitionOf")
	}
}

// TestPartitionChildUsingBeforeWith ensures USING is consumed when it precedes a
// WITH (storage params) clause — the PG grammar order is table_access_method_clause
// → OptWith, so both trailers must be parsed and WITH must still be captured.
func TestPartitionChildUsingBeforeWith(t *testing.T) {
	sql := `CREATE TABLE leaf PARTITION OF parent FOR VALUES IN (1) USING heap WITH (fillfactor=70) TABLESPACE pg_default`
	stmts, err := Parse(sql)
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}
	ct := stmts[0].(*CreateTableStmt)
	if ct.PartitionOf == nil {
		t.Fatal("no PartitionOf")
	}
	if got := ct.With["fillfactor"]; got != "70" {
		t.Errorf("expected With[fillfactor]=70, got %q (With=%v)", got, ct.With)
	}
}

// TestPartitionChildTablespaceClause covers DU-002 slice 192: a leaf partition
// child may carry a trailing TABLESPACE clause (after FOR VALUES, any WITH, and
// ON COMMIT), exactly like the non-partition CREATE TABLE path. The parser
// previously stopped before TABLESPACE, leaving it unconsumed so the statement
// failed with a syntax error. As of M0122-0007 the name is captured on
// CreateTableStmt.Tablespace (the executor resolves and stores it); this test
// only pins that the parse succeeds, see create_tablespace_test.go for the
// captured-name assertion.
func TestPartitionChildTablespaceClause(t *testing.T) {
	sql := `CREATE TABLE leaf PARTITION OF parent FOR VALUES IN (1) TABLESPACE pg_default`
	stmts, err := Parse(sql)
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}
	ct := stmts[0].(*CreateTableStmt)
	if ct.PartitionOf == nil {
		t.Fatal("no PartitionOf")
	}
}

// TestPartitionChildTablespaceAfterWith ensures the TABLESPACE clause is parsed
// when it follows a WITH (storage params) clause — the PG grammar order is
// OptWith → OnCommitOption → OptTableSpace, so both trailers must be consumed.
func TestPartitionChildTablespaceAfterWith(t *testing.T) {
	sql := `CREATE TABLE leaf PARTITION OF parent FOR VALUES IN (1) WITH (fillfactor=70) TABLESPACE pg_default`
	stmts, err := Parse(sql)
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}
	ct := stmts[0].(*CreateTableStmt)
	if ct.PartitionOf == nil {
		t.Fatal("no PartitionOf")
	}
	if got := ct.With["fillfactor"]; got != "70" {
		t.Errorf("expected With[fillfactor]=70, got %q (With=%v)", got, ct.With)
	}
}

// TestGeneratedColumnExprCanonicalSpacing covers DU-002 slice 289: the stored
// GeneratedExpr text must reproduce pg_get_expr's spacing so pg_dump round-trips
// function-call and parenthesised generation expressions. PG stores the
// expression as a parsed node and pg_dump re-emits it via pg_get_expr, which
// renders function calls tightly (`upper(fn)`), argument lists with `, `
// (`coalesce(a, b)`), grouping/precedence parens tightly (`(a + b) * 2`), and
// spaces binary operators. A naive space-join of the captured tokens produced
// `upper ( fn )` / `( a + b ) * 2`, which diverged from pg_get_expr and broke the
// pg_dump round-trip. joinGeneratedExprTokens fixes the spacing; the result must
// also re-parse to the same node (evalGeneratedExpr re-parses the stored string),
// which `SELECT <expr>` parsing here confirms implicitly.
func TestGeneratedColumnExprCanonicalSpacing(t *testing.T) {
	cases := []struct {
		name string
		expr string
		want string
	}{
		{"func_call", "upper(fn)", "upper(fn)"},
		{"func_two_args", "coalesce(fn, gn)", "coalesce(fn, gn)"},
		{"grouping_parens", "(fa + fb) * 2", "(fa + fb) * 2"},
		{"nested_call_in_arith", "upper(fn) || gn", "upper(fn) || gn"},
		{"plain_operator_chain", "fa + fb + 1000", "fa + fb + 1000"},
		{"concat", "fa || fb", "fa || fb"},
		// DU-002 slice 294: string-literal arguments must be RE-QUOTED. The lexer
		// stores a literal's unquoted body (`'-'` → "-"), so the pre-fix helper
		// space-joined it raw into the malformed `concat(fa, -, fb)`. The fix
		// re-quotes TokenStringLit (doubling embedded quotes) and gates the
		// punctuation spacing on TokenSymbol.
		{"string_literal_arg", "concat(fa, '-', fb)", "concat(fa, '-', fb)"},
		{"string_literal_operand", "fa || '-' || fb", "fa || '-' || fb"},
		{"embedded_quote_literal", "concat(fa, '''', fb)", "concat(fa, '''', fb)"},
		// DU-002 slice 295: a string literal whose BODY IS A COMMA directly
		// collides with the argument-separator comma. The TokenSymbol gating
		// (slice 294) must keep the literal `','` distinct from the separators;
		// a Value-based switch would have matched the `,` case and produced the
		// malformed `concat(fa,,,fb)` (literal collapsed into the separators).
		{"comma_literal_arg", "concat(fa, ',', fb)", "concat(fa, ',', fb)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sql := "CREATE TABLE g (fa text, fb text, fn text, gn text, b text GENERATED ALWAYS AS (" + tc.expr + ") STORED)"
			stmts, err := Parse(sql)
			if err != nil {
				t.Fatalf("parse error: %v", err)
			}
			ct := stmts[0].(*CreateTableStmt)
			var got string
			for i := range ct.Columns {
				if ct.Columns[i].Name == "b" {
					got = ct.Columns[i].GeneratedExpr
				}
			}
			if got != tc.want {
				t.Errorf("GeneratedExpr = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestGeneratedColumnStorageStrategy covers DU-002 slice 194: a generated
// column records its declared storage strategy (STORED vs VIRTUAL) so
// pg_attribute.attgenerated can report the PG-faithful 'v'/'s' code and pg_dump
// re-emits the original keyword. PG18's default (no keyword) is VIRTUAL.
func TestGeneratedColumnStorageStrategy(t *testing.T) {
	cases := []struct {
		name        string
		decl        string
		wantVirtual bool
	}{
		{"stored", "GENERATED ALWAYS AS (a + 1) STORED", false},
		{"virtual", "GENERATED ALWAYS AS (a + 1) VIRTUAL", true},
		{"bare_defaults_virtual", "GENERATED ALWAYS AS (a + 1)", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sql := "CREATE TABLE g (a integer, b integer " + tc.decl + ")"
			stmts, err := Parse(sql)
			if err != nil {
				t.Fatalf("parse error: %v", err)
			}
			ct := stmts[0].(*CreateTableStmt)
			var bcol *ColumnDef
			for i := range ct.Columns {
				if ct.Columns[i].Name == "b" {
					bcol = &ct.Columns[i]
				}
			}
			if bcol == nil {
				t.Fatal("column b not found")
			}
			if !bcol.GeneratedAlways {
				t.Errorf("expected GeneratedAlways=true")
			}
			if bcol.GeneratedExpr != "a + 1" {
				t.Errorf("expected GeneratedExpr='a + 1', got %q", bcol.GeneratedExpr)
			}
			if bcol.GeneratedVirtual != tc.wantVirtual {
				t.Errorf("GeneratedVirtual=%v, want %v", bcol.GeneratedVirtual, tc.wantVirtual)
			}
		})
	}
}
