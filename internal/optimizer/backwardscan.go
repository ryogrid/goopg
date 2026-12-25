package optimizer

import (
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// SupportsBackwardScan is ExecSupportsBackwardScan: a cursor on such a plan is
// scrollable without the word SCROLL. goopg can step back in every cursor, but
// PostgreSQL's answer decides whether a cursor may.
func SupportsBackwardScan(n Node) bool {
	switch x := n.(type) {
	case *Filter:
		return SupportsBackwardScan(x.Child)
	case *Project:
		return SupportsBackwardScan(x.Child)
	case *Result:
		return x.Child != nil && SupportsBackwardScan(x.Child)
	case *SubqueryScan:
		return SupportsBackwardScan(x.Child)
	case *LockRows:
		return SupportsBackwardScan(x.Child)
	case *Limit:
		return SupportsBackwardScan(x.Child)
	case *SetOp:
		return x.Op == parser.SetOpUnion && x.All && !x.AsyncAppend && SupportsBackwardScan(x.Left) && SupportsBackwardScan(x.Right)
	case *SeqScan:
		return x.TableSample == nil
	case *IndexScan:
		return x.Index.Method == "" || x.Index.Method == "btree" || x.Index.Method == "hash"
	case *Values:
		return len(x.schema) > 0 // else a Result
	case *IndexOnlyScan, *TidScan, *CTEScan, *MaterializedCTEScan, *Materialize, *Sort,
		*GenerateSeries, *GenerateSubscripts, *FromUnnest, *UserSrfScan, *ScalarFuncScan, *BuiltinSRFScan, *RowsFrom:
		return true
	}
	return false
}

// RepeatsRows reports whether n, run again under the same snapshot, returns the
// same rows in the same order: a cursor over it does not have to keep the rows
// that it could be sent back to.
func RepeatsRows(n Node, cat catalog.Catalog) bool {
	for scan := n; ; {
		switch x := scan.(type) {
		case *Filter:
			scan = x.Child
		case *Project:
			scan = x.Child
		case *SubqueryScan:
			scan = x.Child
		case *Limit:
			scan = x.Child
		case *SeqScan:
			return x.TableSample == nil && !x.Table.Virtual && repeatsValues(n, cat)
		case *IndexScan:
			return !x.Table.Virtual && repeatsValues(n, cat)
		default:
			return false
		}
	}
}

// repeatsValues reports that the expressions of n have neither a volatile
// function nor a sublink. One that cannot be walked counts as if it had.
func repeatsValues(n Node, cat catalog.Catalog) bool {
	repeats := true
	walkPlanExprs(n, func(e Expr) {
		var all []Expr
		if !WalkExprHostScope(e, func(x Expr) { all = append(all, x) }) || exprListHasVolatileBuiltin(all, cat) || exprListHasSublinkPlan(all) {
			repeats = false
		}
	})
	return repeats
}
