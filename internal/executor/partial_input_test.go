package executor

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/optimizer"
)

// A participant whose tree is not divided completely is an error: it would
// return all of its rows in each participant.
func TestDivideRefusesUndividedTrees(t *testing.T) {
	hash := func(typ optimizer.JoinType, parallel bool) *joinOp {
		return &joinOp{plan: &optimizer.Join{Algo: optimizer.JoinAlgoHash, Type: typ, ParallelHash: parallel}, left: &seqScanOp{}, right: &seqScanOp{}}
	}
	for name, tc := range map[string]struct {
		op   Operator
		want bool
	}{
		"scan":                     {&seqScanOp{}, true},
		"materialize":              {&materializeOp{child: &sortOp{child: &indexScanOp{}}}, true},
		"bitmap without a bitmap":  {&bitmapHeapScanOp{}, false},
		"union all":                {&setOp{left: &seqScanOp{}, right: &indexOnlyScanOp{}}, true},
		"union all, one side":      {&setOp{left: &seqScanOp{}, right: &scriptedOp{}}, false},
		"left join":                {hash(optimizer.JoinTypeLeft, false), true},
		"full join":                {hash(optimizer.JoinTypeFull, false), false},
		"right anti join":          {hash(optimizer.JoinTypeRightAnti, false), false},
		"full join, Parallel Hash": {hash(optimizer.JoinTypeFull, true), true},
		"no scan":                  {&scriptedOp{}, false},
	} {
		err := newParallelClaimSet().divide(tc.op)
		if (err == nil) != tc.want {
			t.Errorf("%s: %v", name, err)
		}
		if err != nil && !strings.Contains(err.Error(), "no scan to divide") {
			t.Errorf("%s: %v", name, err)
		}
	}
	j := hash(optimizer.JoinTypeFull, true)
	j.right = &scriptedOp{}
	if newParallelClaimSet().divide(j) == nil {
		t.Error("the build side of a Parallel Hash join without a scan is refused")
	}
}
