package parser

import "testing"

func TestCursorWithHold(t *testing.T) {
	for sql, want := range map[string]bool{
		"DECLARE c CURSOR WITH HOLD FOR SELECT 1":                              true,
		"declare c scroll cursor with /* x */ hold for select 1":               true,
		"DECLARE cursor NO SCROLL CURSOR WITH HOLD FOR SELECT 1":               true,
		"DECLARE \"Odd name\" CURSOR WITH HOLD FOR SELECT 1":                   true,
		"DECLARE c CURSOR FOR SELECT 1":                                        false,
		"DECLARE c CURSOR WITHOUT HOLD FOR SELECT 1":                           false,
		"DECLARE c CURSOR FOR WITH hold AS (SELECT 1) SELECT * FROM hold":      false,
		"BEGIN; DECLARE c CURSOR WITH HOLD FOR SELECT 'a cursor'; SELECT 1":    true,
		"DECLARE a CURSOR WITH HOLD FOR SELECT 1; DECLARE c CURSOR FOR SELECT": false,
	} {
		// The last DECLARE of the text, as its statement's Pos() gives it.
		pos := -1
		toks, err := Lex(sql)
		if err != nil {
			t.Fatal(err)
		}
		for _, tok := range toks {
			if tok.Value == "declare" {
				pos = tok.Pos
			}
		}
		if got := CursorWithHold(sql, pos); got != want {
			t.Errorf("CursorWithHold(%q) = %v, want %v", sql, got, want)
		}
	}
	stmts, err := Parse("SELECT 1; DECLARE c CURSOR WITH HOLD FOR SELECT 1")
	if err != nil {
		t.Fatal(err)
	}
	if !CursorWithHold("SELECT 1; DECLARE c CURSOR WITH HOLD FOR SELECT 1", stmts[1].Pos()) {
		t.Error("DeclareCursorStmt.Pos() is not the offset of DECLARE")
	}
}
