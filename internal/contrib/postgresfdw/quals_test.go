package postgresfdw

import (
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/rexpr"
)

// declined lists conditions postgres_fdw sends and this package evaluates
// locally. The result is the same, so an entry here is lost speed, not a bug.
var declined = map[string]string{
	"trim(t) = 'foo'":       "goopg's grammar",
	"ia = ARRAY[1, 2]":      "goopg rejects the comparison",
	"ia = ARRAY[c1, 2]":     "goopg rejects the comparison",
	"c1 = '0x1F'":           "non-decimal integer literals",
	"ia = '{{1,2},{3,4}}'":  "multidimensional array literals",
	"iv = interval '1' day": "interval literals with fields",
	"m = '12.34'":           "money literals",
	"r && int4range(1, 5)":  "constant call not in foldable.tsv",
	"pi() > f8":             "constant call not in foldable.tsv",
	"f_ext(1) = c1":         "constant call of a user function",
	"f_over_ext('a') = c1":  "constant call of a user function",
}

// planned lists conditions PostgreSQL's planner rewrites through an equivalence
// class before postgres_fdw sees them; goopg's planner does not. With another
// spelling of the same condition (tc < t) postgres_fdw sends it.
var planned = map[string]string{
	"nm = t":  "((nm = t))",
	"tc = t":  "((tc = t))",
	"tc = tc": "((tc = tc))",
}

func (f *fixture) remoteWhere(t *testing.T, scope *rexpr.Scope, cond string, params *Params) (sql string, local bool, reason string) {
	t.Helper()
	conds, reason := f.where(t, scope, "ft", cond)
	if reason != "" {
		return "-", true, reason
	}
	remote, rest := ClassifyConditions(f.cat, f.rel, conds)
	stmt, err := DeparseSelectStmtForRel(f.cat, f.rel, nil, remote, nil, false, params)
	if err != nil {
		t.Fatalf("%s: %v", cond, err)
	}
	const head = `SELECT c1 FROM "S 1"."T 1"`
	if stmt.SQL == head {
		return "-", len(rest) > 0, ""
	}
	return strings.TrimPrefix(stmt.SQL, head+" WHERE "), len(rest) > 0, ""
}

func TestQualsMatchPostgresFdw(t *testing.T) {
	f := newFixture(t)
	seen := map[string]bool{}
	for _, l := range readFixture(t, "quals.out") {
		cond, want := l[0], l[1]
		if want == "const" {
			continue
		}
		if want == "error" {
			if got, _, _ := f.remoteWhere(t, f.scope, cond, &Params{}); got != "-" {
				t.Errorf("%s: sent %s, PostgreSQL rejects it", cond, got)
			}
			continue
		}
		wantLocal := l[2] == "local"
		if declined[cond] != "" {
			want, wantLocal = "-", true
			seen[cond] = true
		}
		if p := planned[cond]; p != "" {
			want, wantLocal = p, false
			seen[cond] = true
		}
		got, local, reason := f.remoteWhere(t, f.scope, cond, &Params{})
		if got != want || local != wantLocal {
			t.Errorf("%s\n got %s local=%v %s\nwant %s local=%v", cond, got, local, reason, want, wantLocal)
		}
	}
	if len(seen) != len(declined)+len(planned) {
		t.Errorf("%d of %d listed conditions are in quals.out", len(seen), len(declined)+len(planned))
	}
}

func TestParamsMatchPostgresFdw(t *testing.T) {
	f := newFixture(t)
	for _, l := range readFixture(t, "params.out") {
		types, cond, want := l[0], l[1], l[2]
		scope := *f.scope
		scope.ParamTypes = map[int]uint32{}
		f.params = nil
		for _, n := range strings.Split(types, ",") {
			elem, isArray := strings.CutSuffix(n, "[]")
			f.params = append(f.params, catalog.Type{Name: elem, IsArray: isArray})
		}
		params := &Params{}
		got, _, reason := f.remoteWhere(t, &scope, cond, params)
		if got != want {
			t.Errorf("%s: %s\n got %s %s\nwant %s", types, cond, got, reason, want)
		}
		// Every $n of the remote query has its expression.
		for i := range params.List {
			if !strings.Contains(got, "$"+strconv.Itoa(i+1)) {
				t.Errorf("%s: parameter %d is not used", got, i+1)
			}
		}
	}
	f.params = nil

	// Undeclared parameters take the type of their context.
	scope := *f.scope
	scope.ParamTypes = map[int]uint32{}
	if got, _, _ := f.remoteWhere(t, &scope, "d = $1 AND c1 = $2", &Params{}); got != "((d = $1::date)) AND ((c1 = $2::integer))" {
		t.Error(got)
	}
	if scope.ParamTypes[1] != 1082 || scope.ParamTypes[2] != 23 {
		t.Error(scope.ParamTypes)
	}
	// The remote EXPLAIN has no values to pass.
	if got, _, _ := f.remoteWhere(t, &scope, "c1 = $2", nil); got != "((c1 = ((SELECT null::integer)::integer)))" {
		t.Error(got)
	}
	// A custom plan has them.
	scope.Bound = func(id int) (rexpr.ParamValue, bool) {
		return rexpr.ParamValue{Text: map[int]string{1: "2020-1-2", 2: "7"}[id]}, true
	}
	if got, _, _ := f.remoteWhere(t, &scope, "d = $1 AND c1 = $2", &Params{}); got != "((d = '2020-01-02')) AND ((c1 = 7))" {
		t.Error(got)
	}
	scope.Bound = func(int) (rexpr.ParamValue, bool) { return rexpr.ParamValue{IsNull: true}, true }
	if conds, _ := f.where(t, &scope, "ft", "c1 = $2"); len(conds) != 1 || !conds[0].(*rexpr.Const).IsNull {
		t.Error(conds)
	}
}

// TestSessionSettings: literals are read under the session's settings and sent
// in the form every server reads the same way.
func TestSessionSettings(t *testing.T) {
	f := newFixture(t)
	settings := map[string]string{"timezone": "Asia/Tokyo", "datestyle": "SQL, DMY"}
	f.scope.Settings = func(n string) (string, bool) { v, ok := settings[strings.ToLower(n)]; return v, ok }
	for cond, want := range map[string]string{
		"d = '02/01/2020'":         "((d = '2020-01-02'))",
		"tsz > '02/01/2020 10:00'": "((tsz > '2020-01-02 10:00:00+09'))",
	} {
		if got, _, reason := f.remoteWhere(t, f.scope, cond, &Params{}); got != want {
			t.Errorf("%s: got %s %s, want %s", cond, got, reason, want)
		}
	}
	settings["intervalstyle"] = "sql_standard"
	if got, _, _ := f.remoteWhere(t, f.scope, "iv = '-1 2:03:04'", &Params{}); got != "((iv = '-1 days -02:03:04'))" {
		t.Error(got)
	}
}

// TestRegConstants: a constant of a reg* type is sent if its object is known to the
// remote server (deparse.c, foreign_expr_walker).
func TestRegConstants(t *testing.T) {
	const ours, member = 20001, 20002
	f := newFixture(t)
	classes := map[uint32]uint32{}
	f.rel.Server.ExtensionOf = func(class, oid uint32) uint32 {
		if oid == member {
			classes[class]++
			return testExtension
		}
		return 0
	}
	sent := func(typ, object uint32, value string) bool {
		w := exprWalker{cat: f.cat, rel: f.rel, relids: f.rel.scanRel().Relids()}
		return w.walk(&rexpr.Const{Base: rexpr.Base{TypeOID: typ, TypeMod: -1}, Object: object, Value: value}, &locCxt{}, nil)
	}
	for typ, class := range map[uint32]uint32{
		24: 1255, 2202: 1255, 2203: 2617, 2204: 2617, 2205: 1259, 2206: 1247,
		3734: 3602, 3769: 3600, 4089: 2615, 4096: 1260, 4191: 3456,
	} {
		initdb := typ == 3734 || typ == 3769 // text search objects of initdb
		if !sent(typ, 11, "x") || !sent(typ, 0, "-") || sent(typ, 0, "x") || sent(typ, ours, "x") || sent(typ, 13228, "x") != initdb {
			t.Errorf("type %d", typ)
		}
		classes = map[uint32]uint32{}
		if !sent(typ, member, "x") || classes[class] != 1 {
			t.Errorf("type %d: member of an extension, classes %v", typ, classes)
		}
		w := exprWalker{cat: f.cat, rel: f.rel}
		if !w.constShippable(&rexpr.Const{Base: rexpr.Base{TypeOID: typ}, IsNull: true}) {
			t.Errorf("type %d: NULL", typ)
		}
	}
}

// TestExtensionMembership: the functions the fixtures ship need the extension.
func TestExtensionMembership(t *testing.T) {
	f := newFixture(t)
	if got, _, _ := f.remoteWhere(t, f.scope, "f_ext(c1) = 1", &Params{}); got != "((public.f_ext(c1) = 1))" {
		t.Error(got)
	}
	f.rel.Server.ShippableExtensions = nil
	if got, _, _ := f.remoteWhere(t, f.scope, "f_ext(c1) = 1", &Params{}); got != "-" {
		t.Error(got)
	}
}

func TestAggregatesMatchPostgresFdw(t *testing.T) {
	f := newFixture(t)
	for _, l := range readFixture(t, "aggs.out") {
		plan, err := f.plan(t, "SELECT "+l[0]+" FROM ft")
		if err != nil {
			t.Errorf("%s: %v", l[0], err)
			continue
		}
		var agg *optimizer.Aggregate
		for n := plan; agg == nil; {
			switch x := n.(type) {
			case *optimizer.Aggregate:
				agg = x
			case *optimizer.Project:
				n = x.Child
			default:
				t.Fatalf("%s: %T", l[0], n)
			}
		}
		rel := &RelInfo{Kind: UpperRel, Server: f.rel.Server, Outer: f.rel}
		got := ""
		for _, call := range agg.Aggs {
			a, reason := f.scope.ResolveAggregate(call)
			if reason != "" || !IsForeignExpr(f.cat, rel, a) {
				got = "-" + reason
				break
			}
			rel.GroupedTlist = append(rel.GroupedTlist, rexpr.TargetEntry{Expr: a})
		}
		if got == "" {
			stmt, err := DeparseSelectStmtForRel(f.cat, rel, BuildTlistToDeparse(rel), nil, nil, false, &Params{})
			if err != nil {
				t.Fatal(err)
			}
			got = strings.TrimPrefix(stmt.SQL, "SELECT ")
			if len(stmt.RetrievedAttrs) != len(agg.Aggs) {
				t.Errorf("%s: retrieved %v", l[0], stmt.RetrievedAttrs)
			}
		}
		if got != l[1] {
			t.Errorf("%s\n got %s\nwant %s", l[0], got, l[1])
		}
	}
}

// TestOperatorOfExtension: a user-defined operator is sent only while a listed
// extension has it as a member, always with its schema.
func TestOperatorOfExtension(t *testing.T) {
	f := newFixture(t)
	for cond, want := range map[string]string{
		"c1 === c2":                       "((c1 OPERATOR(public.===) c2))",
		"c1 operator(public.===) c2 + 1":  "((c1 OPERATOR(public.===) (c2 + 1)))",
		"c1 === any (array[c2, 3])":       "((c1 OPERATOR(public.===) ANY (ARRAY[c2, 3])))",
		"NOT (c1 === c2)":                 "((NOT (c1 OPERATOR(public.===) c2)))",
		"c1 === c2 OR c1 ==== c2":         "-", // ==== is not in the extension
		"c1 ==== c2":                      "-",
		"c1 operator(public.====) c2 + 1": "-",
	} {
		if got, _, reason := f.remoteWhere(t, f.scope, cond, &Params{}); got != want {
			t.Errorf("%s: got %s %s, want %s", cond, got, reason, want)
		}
	}
	f.rel.Server.ShippableExtensions = nil
	if got, _, _ := f.remoteWhere(t, f.scope, "c1 === c2", &Params{}); got != "-" {
		t.Error(got)
	}
}

// TestResolveConcurrently: sessions resolve at the same time, over shared
// built-in objects.
func TestResolveConcurrently(t *testing.T) {
	f := newFixture(t)
	plan, err := f.plan(t, "SELECT c1 FROM ft WHERE d > '2020-01-01' AND t = lower('ABC') AND f_ext(c1) = 1.5")
	if err != nil {
		t.Fatal(err)
	}
	pred := predicate(plan)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			scope := *f.scope
			scope.Catalog = rexpr.NewCatalog(f.mem)
			if conds, reason := scope.ResolveQual(pred); len(conds) != 3 {
				t.Errorf("%d conditions, %s", len(conds), reason)
			}
		})
	}
	wg.Wait()
}

func BenchmarkResolve(b *testing.B) {
	t := &testing.T{}
	f := newFixture(t)
	plan, err := f.plan(t, "SELECT c1 FROM ft WHERE d > '2020-01-01' AND c1 = 1 AND t = 'x'")
	if err != nil {
		b.Fatal(err)
	}
	pred := predicate(plan)
	for b.Loop() {
		scope := *f.scope
		scope.Catalog = rexpr.NewCatalog(f.mem)
		scope.ResolveQual(pred)
	}
}
