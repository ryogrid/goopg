package optimizer

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// seqScanOnly lists the functions that ask for a *SeqScan (or, in the
// executor, *optimizer.SeqScan) and not for a *ForeignScan, with the reason why
// that is right. The number is how often the function does so.
var seqScanOnly = map[string]struct {
	n   int
	why string
}{
	"backwardscan.go:RepeatsRows":                     {1, "rows of another server cannot be read again under the same snapshot"},
	"backwardscan.go:SupportsBackwardScan":            {1, "a foreign scan cannot step back"},
	"cardinality.go:IsSmallDimensionSide":              {1, "reads a size hint that only heap scans get"},
	"scan_input_rewrite.go:findSeqScanOfColumn":        {1, "looks for a scan to make an index scan of"},
	"considerparallel.go:addBaseRelPartialPaths":       {1, "no parallel foreign scans"},
	"considerparallel.go:subPlanParallelSafe":          {1, "unknown nodes are unsafe, as a foreign scan is"},
	"targetlist_dml.go:nameTarget":                     {1, "a foreign target gets its alias where its change is planned"},
	"groupingpaths.go:indexOrderedAggInput":            {1, "looks for an index"},
	"exprkeystats.go:bindExprKeys":                     {1, "a foreign table has no indexes"},
	"exprkeystats.go:scanExprKeys":                     {1, "a foreign table has no indexes"},
	"targetcost.go:applyMemberTargets":                 {1, "the scans that appendRelSeqScanCost has priced"},
	"joinsearch.go:appendRelSeqScanCost":               {1, "declines appendrels with other members"},
	"joinsearch.go:baseSeqScanCostInputs":              {1, "a wrapper costs its paths itself"},
	"joinsearch.go:initialRelRows":                     {1, "sizeForeignRels sets the size later"},
	"joinsearch.go:prebuiltLeafDisabledNodes":          {1, "no enable_* setting for foreign scans"},
	"orderedpartitionappend.go:memberKeyExpr":          {1, "partition indexes only"},
	"orderedpartitionappend.go:memberSeqScan":          {1, "partition indexes only"},
	"appendrelpartial.go:ownScan":                      {1, "no parallel foreign scans"},
	"appendrelpartial.go:partialMemberScan":            {1, "no parallel foreign scans"},
	"parallel.go:drivingScan":                          {1, "no parallel foreign scans"},
	"parallel.go:stampParallelScan":                    {1, "no parallel foreign scans"},
	"parallel.go:unstampParallelScan":                  {1, "no parallel foreign scans"},
	"appendrelmember.go:addLocalMemberPaths":           {1, "a foreign member has foreignMember"},
	"appendrelmember.go:splitAppendMember":             {1, "foreign scans that are not planned yet come next"},
	"paramappend.go:filteredMemberPath":                {1, "a foreign member has its own parameterized paths"},
	"partitionwisejoin.go:appendChildRel":              {1, "declines foreign partitions"},
	"planner.go:findCtidLeafSchema":                    {1, "a foreign leaf has its ctid column from the start"},
	"planner.go:planIsBareSeqScanTree":                 {1, "asks whether an index scan could replace it"},
	"planner.go:tryPromoteOrderedIndexOnlyScan":        {1, "looks for an index"},
	"planner.go:isPlainPlan":                          {1, "a foreign table takes all passes"},
	"plancost.go:DeriveLegacyDisplayCost":             {2, "a foreign scan has the costs of its path"},
	"tidscan.go:currentRowScans":                      {1, "CURRENT OF is refused for foreign tables"},
	"epqplan.go:heapScanOf":                            {1, "scans of heaps only"},
	"reduce_unique_semijoins.go:pulledSemiRhsIsUnique": {1, "looks for a unique index"},
	"executor.go:buildCompleteChild":                   {2, "heap scan that builds with its filter"},
	"executor.go:buildNode":                            {1, "only a heap scan evaluates its filter itself"},
	"executor.go:buildRec":                             {2, "other nodes are built by buildNode"},
	"executor.go:markProjectScanReads":                 {2, "heap tuple deforming"},
	"expr.go:extractCorrSubqHashInfo":                  {1, "optimization for heap scans"},
	"operators_storage.go:extractScan":                 {2, "the target of UPDATE and DELETE"},
	"parallel_hash_build.go:coopDrivingScan":           {1, "no parallel foreign scans"},
	"parallel_hash_build.go:extractSeqScanFromPlan":    {1, "no parallel foreign scans"},
	"scan_deform.go:rowMarksFrom":                      {1, "heap tuple deforming"},
	"scan_deform.go:deformSideWidth":                   {1, "for scans with an empty schema"},
}

// TestSeqScanUsersKnowForeignScan fails for a new type switch or assertion on
// *SeqScan that ignores *ForeignScan. A foreign scan takes the place of a
// sequential scan in a plan, so code that looks for the one usually means both;
// where it does not, add the function to seqScanOnly.
func TestSeqScanUsersKnowForeignScan(t *testing.T) {
	found := map[string]int{}
	for _, dir := range []string{".", "../executor", "../postmaster"} {
		fset := token.NewFileSet()
		pkgs, err := parser.ParseDir(fset, dir, func(fi fs.FileInfo) bool {
			return !strings.HasSuffix(fi.Name(), "_test.go")
		}, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, pkg := range pkgs {
			for name, file := range pkg.Files {
				for _, d := range file.Decls {
					fd, ok := d.(*ast.FuncDecl)
					if !ok || fd.Body == nil {
						continue
					}
					if n := seqScanWithoutForeign(fd.Body); n > 0 {
						found[filepath.Base(name)+":"+fd.Name.Name] += n
					}
				}
			}
		}
	}
	var keys []string
	for k := range found {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if found[k] != seqScanOnly[k].n {
			t.Errorf("%s: %d uses of *SeqScan without *ForeignScan, expected %d", k, found[k], seqScanOnly[k].n)
		}
	}
	for k, v := range seqScanOnly {
		if v.why == "" || found[k] == 0 {
			t.Errorf("%s: stale entry, or one without a reason", k)
		}
	}
}

func seqScanWithoutForeign(body *ast.BlockStmt) int {
	isType := func(e ast.Expr, name string) bool {
		st, ok := e.(*ast.StarExpr)
		if !ok {
			return false
		}
		switch x := st.X.(type) {
		case *ast.Ident:
			return x.Name == name
		case *ast.SelectorExpr:
			return x.Sel.Name == name
		}
		return false
	}
	n, assertedForeign, asserted := 0, 0, 0
	ast.Inspect(body, func(node ast.Node) bool {
		switch x := node.(type) {
		case *ast.TypeSwitchStmt:
			seq, foreign := false, false
			for _, c := range x.Body.List {
				for _, e := range c.(*ast.CaseClause).List {
					seq = seq || isType(e, "SeqScan")
					foreign = foreign || isType(e, "ForeignScan")
				}
			}
			if seq && !foreign {
				n++
			}
		case *ast.TypeAssertExpr:
			if x.Type != nil && isType(x.Type, "SeqScan") {
				asserted++
			}
			if x.Type != nil && isType(x.Type, "ForeignScan") {
				assertedForeign++
			}
		}
		return true
	})
	if asserted > assertedForeign {
		n += asserted - assertedForeign
	}
	return n
}
