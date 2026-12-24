package optimizer

import (
	"math"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
)

// get_agg_clause_costs counts the procost of the transition and of the final
// function; cost_agg has the one row of AGG_PLAIN done at its startup.
func TestUserAggregateCosts(t *testing.T) {
	cp := defaultCostParams()
	agg := &Aggregate{Aggs: []AggregateCall{{Name: "s2", UserAgg: &catalog.UserAggregate{Name: "s2"}, userTransOps: 100, userFinalOps: 1000}}}
	ac := aggClauseCosts(cp, agg, aggSplitSimple)
	if ac.transPerTuple != 100*cp.cpuOperatorCost || ac.finalPerGroup != 1000*cp.cpuOperatorCost {
		t.Fatalf("costs are %+v", ac)
	}
	// PostgreSQL 18.3: select s2(a) from q1, 5000 rows in 73.00.
	got := costAggNode(cp, agg, AggStrategyHashed, 5000, 0, 73, 0, 1, 4, ac)
	if math.Abs(got.Startup-1325.50) > 0.005 || math.Abs(got.Total-1325.51) > 0.005 {
		t.Errorf("cost %.2f..%.2f, PostgreSQL has 1325.50..1325.51", got.Startup, got.Total)
	}
}
