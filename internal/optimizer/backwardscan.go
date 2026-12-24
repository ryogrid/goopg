package optimizer

import "github.com/goopg/goopg/internal/parser"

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
