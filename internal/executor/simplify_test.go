package executor

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// evalErrorOf returns the error of an expression that the planner computed as the
// executor would have raised it.
func evalErrorOf(err error) error {
	if pe, ok := err.(*optimizer.PlanError); ok && strings.HasPrefix(pe.Code, "22") {
		return planErrorAsExec(err)
	}
	return err
}

func foldedTarget(t *testing.T, expr string) (string, error) {
	t.Helper()
	stmts, err := parser.Parse("SELECT " + expr)
	if err != nil {
		t.Fatal(err)
	}
	mem := catalog.NewInMemory()
	node, err := optimizer.Plan(stmts[0], catalog.WithSearchPath(mem, nil))
	if err != nil {
		return "", err
	}
	for {
		switch x := node.(type) {
		case *optimizer.Project:
			return formatExprQual(x.Targets[0], nil, false), nil
		case *optimizer.Result:
			t.Logf("%#v", x)
			return "", nil
		default:
			t.Fatalf("%T", node)
		}
	}
}

func TestConstantsAreSimplified(t *testing.T) {
	for _, c := range [][2]string{
		{"2::float8/3", "'0.6666666666666666'::double precision"},
		{"'a'||'b'", "'ab'::text"},
		{"'a'||1", "'a1'::text"},
		{"'5'::int8", "'5'::bigint"},
		{"'1 day'::interval*2", "'2 days'::interval"},
		{"extract(year from date '2020-01-01')", "'2020'::numeric"},
		{"array[1,2]||3", "'{1,2,3}'::integer[]"},
		{"int4range(1,5)*int4range(2,9)", "'[2,5)'::int4range"},
		{"(array[1,2])[1]", "1"},
		{"null::int+1", "NULL::integer"},
		{"5::oid", "'5'::oid"},
		{"'a'::bytea", `'\x61'::bytea`},
	} {
		got, err := foldedTarget(t, c[0])
		if got != c[1] || err != nil {
			t.Errorf("%s: %s, %v; want %s", c[0], got, err, c[1])
		}
	}
}
