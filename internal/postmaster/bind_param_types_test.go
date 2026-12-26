package postmaster

import (
	"reflect"
	"testing"

	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/parser"
)

// TestBindParamTypes checks where Bind's input types come from: a declared
// Parse OID first, else the first explicit $N::type cast; untyped and
// session-dependent (date/time) parameters are left to Execute.
// M0095-0004i4d.
func TestBindParamTypes(t *testing.T) {
	got := bindParamTypes("select $1::smallint, $2::int, $3, $4::date, $2::text", []uint32{0, 0, 20}, nil)
	want := map[int]string{1: "int2", 2: "int4", 3: "int8"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("bindParamTypes = %v, want %v", got, want)
	}
	_, err := executor.BindParamInput(&executor.Context{}, "1a", "int2")
	ee, ok := err.(*executor.ExecError)
	if !ok || ee.Message != `invalid input syntax for type smallint: "1a"` || ee.Code != "22P02" {
		t.Errorf("smallint '1a': %v", err)
	}
	if d, err := executor.BindParamInput(&executor.Context{}, "42", "int2"); err != nil || d.Int != 42 {
		t.Errorf("smallint '42': %v %v", d, err)
	}
	if got := bindParamContext("", 2, "1a", -1); got != "unnamed portal parameter $2 = '1a'" {
		t.Errorf("context: %q", got)
	}
	if got := bindParamContext("p", 1, "abc", 0); got != `portal "p" parameter $1 = '...'` {
		t.Errorf("context at max length 0: %q", got)
	}
}

// TestAnalyzeAtParseTellsCastsAndResult: Bind and Describe learn from the tree of
// Parse what they would otherwise parse the text for again.
func TestAnalyzeAtParseTellsCastsAndResult(t *testing.T) {
	const q = "declare c cursor for select 1 where cast($1 as bigint) = 2 and $2::int = 3"
	stmts, err := parser.Parse(q)
	if err != nil {
		t.Fatal(err)
	}
	want := map[int]string{1: "int8", 2: "int4"}
	if got := castParamTypes(stmts[0], q); !reflect.DeepEqual(got, want) {
		t.Errorf("castParamTypes = %v, want %v", got, want)
	}
	if got := bindParamTypes("not SQL ::", nil, want); !reflect.DeepEqual(got, want) {
		t.Errorf("bindParamTypes = %v, want the given %v", got, want)
	}
	if !returnsNothing(stmts[0]) {
		t.Error("DECLARE CURSOR has no result set")
	}
}
