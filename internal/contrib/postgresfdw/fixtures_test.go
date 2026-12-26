package postgresfdw

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/rexpr"
)

// The fixtures under testdata were captured from the original postgres_fdw;
// testdata/capture.sh describes how.

const testExtension = 90001

type fixture struct {
	cat   *rexpr.Catalog
	mem   *catalog.InMemory
	fs    *catalog.Table
	rel   *RelInfo // the scan of ft
	scope *rexpr.Scope

	params []catalog.Type // of $1..., for plan
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	mem := catalog.NewInMemory()
	src, err := os.ReadFile("testdata/schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	stmts, err := parser.Parse(string(src))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range stmts {
		plan, err := optimizer.Plan(s, mem)
		if err != nil {
			t.Fatalf("%T: %v", s, err)
		}
		op, err := executor.Build(plan)
		if err != nil {
			t.Fatalf("%T: %v", s, err)
		}
		if err := op.Open(&executor.Context{Catalog: mem, CurrentDatabaseOid: catalog.DefaultDBOid}); err != nil {
			t.Fatalf("%T: %v", s, err)
		}
		if _, err := op.Next(); err != nil && err.Error() != "EOF" {
			t.Fatalf("%T: %v", s, err)
		}
		op.Close()
	}
	tbl, _ := mem.LookupTable(parser.ObjectName{Name: "ft"})
	fs, _ := mem.LookupTable(parser.ObjectName{Name: "fs"})
	tbl.ForeignOptions = []string{"schema_name=S 1", "table_name=T 1"}
	fs.ForeignOptions = []string{"schema_name=S 1", "table_name=T 2"}
	for i := range tbl.Columns {
		if tbl.Columns[i].Name == "opt" {
			tbl.Columns[i].FDWOptions = []string{"column_name=Remote Col"}
		}
	}
	members := map[uint32]bool{}
	for _, r := range mem.Routines().List() {
		if strings.HasSuffix(r.Name, "_ext") {
			members[r.OID] = true
		}
	}
	for _, a := range mem.ListUserAggregates() {
		if strings.HasSuffix(a.Name, "_ext") {
			members[a.OID] = true
		}
	}
	operators := map[uint32]bool{}
	for _, o := range mem.ListUserOperators() {
		operators[o.OID] = o.Name == "==="
	}
	server := &ServerInfo{
		ShippableExtensions: []uint32{testExtension},
		ExtensionOf: func(class, oid uint32) uint32 {
			if class == ProcedureRelationID && members[oid] || class == OperatorRelationID && operators[oid] {
				return testExtension
			}
			return 0
		},
	}
	cat := rexpr.NewCatalog(mem)
	return &fixture{
		cat: cat, mem: mem, fs: fs,
		rel: &RelInfo{Server: server, RTIndex: 1, Table: tbl, AttrsUsed: AttrSet{1: true}},
		scope: &rexpr.Scope{Catalog: cat, Rels: []rexpr.Rel{{RTIndex: 1, Table: tbl}}, Now: time.Now(),
			Settings: func(name string) (string, bool) {
				v, ok := map[string]string{"timezone": "America/New_York", "datestyle": "ISO, MDY"}[strings.ToLower(name)]
				return v, ok
			}},
	}
}

func (f *fixture) plan(t *testing.T, sql string) (optimizer.Node, error) {
	t.Helper()
	stmts, err := parser.Parse(sql)
	if err != nil {
		return nil, err
	}
	ps := optimizer.DefaultPlannerSettings()
	ps.TimeZone, _ = f.scope.Settings("timezone")
	ps.DateStyle, _ = f.scope.Settings("datestyle")
	if v, ok := f.scope.Settings("intervalstyle"); ok {
		ps.IntervalStyle = v
	}
	ps.EnablePresortedAggregate = false // its sort renumbers the aggregate's columns
	cat := catalog.WithSearchPath(f.mem, nil)
	cat.ParamTypes, cat.Settings = f.params, f.scope.Settings
	return optimizer.PlanWithSettings(stmts[0], cat, ps)
}

// predicate finds the plan's only filter.
func predicate(n optimizer.Node) optimizer.Expr {
	switch x := n.(type) {
	case *optimizer.Filter:
		return x.Predicate
	case *optimizer.Project:
		return predicate(x.Child)
	}
	return nil
}

// where resolves the condition of SELECT ... FROM table WHERE cond.
func (f *fixture) where(t *testing.T, scope *rexpr.Scope, table, cond string) ([]rexpr.Node, string) {
	t.Helper()
	plan, err := f.plan(t, "SELECT 1 FROM "+table+" WHERE "+cond)
	if err != nil {
		return nil, "goopg: " + err.Error()
	}
	pred := predicate(plan)
	if pred == nil {
		return nil, "" // a condition that is always true
	}
	return scope.ResolveQual(pred)
}

// readFixture returns the lines of a captured file as fields.
func readFixture(t *testing.T, name string) [][]string {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	var out [][]string
	for _, l := range strings.Split(strings.TrimSuffix(string(b), "\n"), "\n") {
		out = append(out, strings.Split(l, "\t"))
	}
	return out
}
