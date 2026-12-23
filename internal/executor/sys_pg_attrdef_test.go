package executor

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// TestCanonicalAttrdefText covers the writer-side branch that decides whether a
// column DEFAULT is stored as a CANONICAL PG18 pg_node_tree (leading '{', a real
// PG standby can stringToNode it) or degrades to goopg SQL text. M0123-S2
// sub-slice 2. The all-or-nothing / exact-type-match guard lives in
// pgnodes.ResolveForColumn; this pins the executor wrapper's two outputs and the
// leading-'{' discriminator the reload keys on.
func TestCanonicalAttrdefText(t *testing.T) {
	mustExpr := func(sql string) parser.Expr {
		e, err := parser.ParseExpr(sql)
		if err != nil {
			t.Fatalf("ParseExpr(%q): %v", sql, err)
		}
		return e
	}
	col := func(typeName, defaultSQL string) catalog.Column {
		return catalog.Column{Type: catalog.Type{Name: typeName}, DefaultExpr: mustExpr(defaultSQL)}
	}

	cases := []struct {
		name          string
		col           catalog.Column
		wantCanonical bool     // leading '{' expected
		wantContains  []string // substrings required in the output
	}{
		// Canonical: type matches the column exactly.
		{"int4-op", col("int4", "40 + 2"), true, []string{"OPEXPR", "23"}},
		{"int4-neg", col("int4", "-1"), true, []string{"CONST"}},
		{"text-func", col("text", "upper('x')"), true, []string{"FUNCEXPR", "871"}},
		{"int8-lit", col("int8", "5000000000"), true, []string{"CONST", "20"}},
		// now() on a timestamptz column resolves to a canonical FuncExpr (funcid
		// 1299, result 1184 == column type) — a real standby can evaluate it.
		{"now-tstz", col("timestamptz", "now()"), true, []string{"FUNCEXPR", "1299"}},
		// A timestamptz literal with an explicit offset folds to a canonical
		// by-value Const (consttype 1184, constlen 8). M0123-S4 sub-slice 4b.
		{"tstz-lit", col("timestamptz", "'2024-01-15 10:30:00+00'"), true, []string{"CONST", "1184", "constlen 8"}},
		// A timestamptz literal WITHOUT an offset is TimeZone-dependent → SQL text.
		{"tstz-lit-notz", col("timestamptz", "'2024-01-15 10:30:00'"), false, []string{"2024-01-15"}},
		// A date literal folds to a canonical by-value DateADT Const (consttype
		// 1082, constlen 4) — date_in is TimeZone-independent. M0123-S4 sub-slice 26.
		{"date-lit", col("date", "'2024-03-15'"), true, []string{"CONST", "1082", "constlen 4"}},
		// An invalid calendar triple (Feb 30) can't fold → SQL text fallback.
		{"date-lit-invalid", col("date", "'2024-02-30'"), false, []string{"2024-02-30"}},
		// An explicit `::date` / `::timestamptz` cast of a string literal folds to the
		// SAME by-value Const (parse-time unknown-literal coercion adds no cast node),
		// so the writer stores canonical adbin identical to the bare-literal form.
		// M0123-S4 sub-slice 27.
		{"date-cast", col("date", "'2024-03-15'::date"), true, []string{"CONST", "1082", "constlen 4"}},
		{"tstz-cast", col("timestamptz", "'2024-01-15 10:30:00+00'::timestamptz"), true, []string{"CONST", "1184", "constlen 8"}},
		// A `::timestamptz` cast of a TimeZone-dependent (no-offset) literal still
		// degrades to SQL text — the cast supplies the type, not determinism.
		{"tstz-cast-notz", col("timestamptz", "'2024-01-15 10:30:00'::timestamptz"), false, []string{"2024-01-15"}},
		// Integer literal in a numeric column: canonical via the implicit
		// int4_numeric cast FuncExpr (funcid 1740, funcformat 2). M0123-S4 sub-slice 4a.
		{"numeric-int-lit", col("numeric", "0"), true, []string{"FUNCEXPR", "1740", "1700"}},
		// Searched-form CASE over same-type non-collatable results resolves to a
		// canonical CASEEXPR (casetype 23 == column type). M0123-S4 sub-slice 7.
		{"case-expr", col("int4", "CASE WHEN true THEN 1 ELSE 2 END"), true, []string{"CASEEXPR", "CASEWHEN", "casetype 23"}},
		// A no-ELSE CASE keeps a typed NULL defresult and is still canonical.
		{"case-no-else", col("int4", "CASE WHEN true THEN 1 END"), true, []string{"CASEEXPR", "constisnull true"}},
		// An unknown-type STRING literal coerced to bool/int2/int4/int8 (explicit cast
		// or typed column context) folds to a canonical by-value Const via the type
		// input function, with NO cast node. M0123-S4 sub-slice 28.
		{"str-cast-int4", col("int4", "'123'::int4"), true, []string{"CONST", "23", "constlen 4"}},
		{"str-cast-int8", col("int8", "'123'::int8"), true, []string{"CONST", "20", "constlen 8"}},
		{"str-cast-int2", col("int2", "'12'::int2"), true, []string{"CONST", "21", "constlen 2"}},
		{"str-cast-bool", col("bool", "'t'::bool"), true, []string{"CONST", "16", "constlen 1"}},
		{"str-col-int4", col("int4", "'123'"), true, []string{"CONST", "23"}},
		{"str-col-bool", col("bool", "'yes'"), true, []string{"CONST", "16"}},
		// An unknown-type STRING literal coerced to text/numeric folds via textin /
		// numeric_in to a canonical by-value Const (no cast node), byte-identical to
		// the bare literal. `'5.50'` keeps dscale 2. M0123-S4 sub-slice 29.
		{"str-cast-text", col("text", "'foo'::text"), true, []string{"CONST", "25"}},
		{"str-cast-numeric", col("numeric", "'5.5'::numeric"), true, []string{"CONST", "1700"}},
		{"str-col-numeric", col("numeric", "'5.50'"), true, []string{"CONST", "1700"}},
		// A NaN string cast to numeric folds to a canonical digitless NUMERIC_SPECIAL
		// Const (consttype 1700, constlen -1). M0123-S4 sub-slice 29b.
		{"str-numeric-nan", col("numeric", "'NaN'::numeric"), true, []string{"CONST", "1700"}},
		// SQL-text fallback: a bare integer literal `5` in an int2 column is int4-typed
		// then wrapped in an int4→int2 cast FuncExpr (not modeled), so type != int2 → text.
		{"smallint-lit", col("int2", "5"), true, []string{"FUNCEXPR", "funcid 314", "funcresulttype 21", "CONST", "consttype 23"}},
		// A mixed-result-type CASE (int vs numeric) now folds via select_common_
		// type: casetype numeric (1700), the int result wrapped in the implicit
		// int4_numeric cast FuncExpr (funcid 1740). M0123-S4 sub-slice 13.
		{"case-mixed", col("numeric", "CASE WHEN true THEN 1 ELSE 2.5 END"), true, []string{"CASEEXPR", "casetype 1700", "FUNCEXPR", "1740"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := canonicalAttrdefText(NewContext(), &catalog.Table{}, tc.col)
			if got == "" {
				t.Fatalf("canonicalAttrdefText returned empty")
			}
			isCanonical := got[0] == '{'
			if isCanonical != tc.wantCanonical {
				t.Fatalf("canonical=%v want %v (adbin=%q)", isCanonical, tc.wantCanonical, got)
			}
			for _, sub := range tc.wantContains {
				if !strings.Contains(got, sub) {
					t.Errorf("adbin %q missing %q", got, sub)
				}
			}
		})
	}
}

// TestCanonicalAttrdefTextNilDefault guards the nil-DefaultExpr fast path.
func TestCanonicalAttrdefTextNilDefault(t *testing.T) {
	if got := canonicalAttrdefText(NewContext(), &catalog.Table{}, catalog.Column{Type: catalog.Type{Name: "int4"}}); got != "" {
		t.Fatalf("nil DefaultExpr = %q, want empty", got)
	}
}
