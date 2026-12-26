package plpgsql

import "testing"

// TestKeywordNamedVariables pins pl_gram.y decl_varname: any word PL/pgSQL
// does not reserve (pl_reserved_kwlist.h) names a variable, including SQL
// keywords such as EXISTS, and the variable can be assigned and used as an
// INTO target. pgbench 001's retry scripts declare `exists boolean`.
// M0095-0004i8.
func TestKeywordNamedVariables(t *testing.T) {
	blk, err := Parse(`DECLARE exists boolean; value int; BEGIN
  SELECT EXISTS (SELECT 1) INTO STRICT exists;
  exists := NOT exists;
  EXECUTE 'SELECT 1' INTO value;
END`)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(blk.Declarations) != 2 || blk.Declarations[0].Name != "exists" || blk.Declarations[1].Name != "value" {
		t.Fatalf("declarations = %+v", blk.Declarations)
	}
	if len(blk.Statements) != 3 {
		t.Fatalf("got %d statements, want 3", len(blk.Statements))
	}
	si, ok := blk.Statements[0].(*SelectIntoStmt)
	if !ok || len(si.Targets) != 1 || si.Targets[0] != "exists" || !si.Strict {
		t.Errorf("statement 0 = %#v, want SELECT ... INTO STRICT exists", blk.Statements[0])
	}
	if as, ok := blk.Statements[1].(*AssignStmt); !ok || as.Target != "exists" {
		t.Errorf("statement 1 = %#v, want assignment to exists", blk.Statements[1])
	}
	if ex, ok := blk.Statements[2].(*ExecuteStmt); !ok || len(ex.Into) != 1 || ex.Into[0] != "value" {
		t.Errorf("statement 2 = %#v, want EXECUTE ... INTO value", blk.Statements[2])
	}

	// An unreserved PL/pgSQL keyword followed by ':=' is an assignment, not
	// the statement it would otherwise start (pl_scanner.c lookahead).
	blk, err = Parse(`DECLARE return int := 42; BEGIN return := return + 1; return return; END`)
	if err != nil {
		t.Fatalf("Parse(return-named variable): %v", err)
	}
	if as, ok := blk.Statements[0].(*AssignStmt); !ok || as.Target != "return" {
		t.Errorf("statement 0 = %#v, want assignment to return", blk.Statements[0])
	}

	// PL/pgSQL-reserved words stay unusable as variable names.
	for _, src := range []string{
		"DECLARE begin int; BEGIN END",
		"DECLARE strict int; BEGIN END",
		"DECLARE loop int; BEGIN END",
	} {
		if _, err := Parse(src); err == nil {
			t.Errorf("Parse(%q) succeeded, want an error", src)
		}
	}
}
