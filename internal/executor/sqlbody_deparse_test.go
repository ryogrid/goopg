package executor

import (
	"testing"
)

// TestSQLBodyParamName pins get_parameter's naming rule for deparseSQLBody:
// a named parameter prints bare unless a query level has a range table entry,
// then as function.name; an unnamed one prints as $n. M0150-0140.
func TestSQLBodyParamName(t *testing.T) {
	env := &viewEnv{params: []viewParam{{name: "a", typ: 23, typmod: -1}, {typ: 23, typmod: -1}}, funcName: "f"}
	q := newViewQuery(env, nil)
	if n := q.paramNode(0); n == nil || n.kind != ruleParam || n.name != "a" {
		t.Fatalf("param a without FROM: %+v", n)
	}
	if n := q.paramNode(1); n == nil || n.name != "$2" {
		t.Fatalf("unnamed param: %+v", n)
	}
	q.rtes = append(q.rtes, &viewRTE{})
	if n := q.paramNode(0); n == nil || n.name != "f.a" {
		t.Fatalf("param a with a range table entry: %+v", n)
	}
	if n := q.paramNode(5); n != nil {
		t.Fatalf("out of range param: %+v", n)
	}
}
