package optimizer

import "testing"

// findAggregateGK returns the first Aggregate in the plan (depth-first).
func findAggregateGK(n Node) *Aggregate {
	if n == nil {
		return nil
	}
	if a, ok := n.(*Aggregate); ok {
		return a
	}
	for _, c := range gkChildren(n) {
		if a := findAggregateGK(c); a != nil {
			return a
		}
	}
	return nil
}

func gkChildren(n Node) []Node {
	switch x := n.(type) {
	case *Sort:
		return []Node{x.Child}
	case *Limit:
		return []Node{x.Child}
	case *Project:
		return []Node{x.Child}
	case *Filter:
		return []Node{x.Child}
	case *Gather:
		return []Node{x.Child}
	case *GatherMerge:
		return []Node{x.Child}
	case *Aggregate:
		return []Node{x.Child}
	}
	return nil
}

func hasSortNode(n Node) bool {
	if n == nil {
		return false
	}
	if _, ok := n.(*Sort); ok {
		return true
	}
	for _, c := range gkChildren(n) {
		if hasSortNode(c) {
			return true
		}
	}
	return false
}

// TestRedundantConstGroupKeyIsPruned pins M0146-0005ak's GROUP BY half: PG
// 16+ keeps in processed_groupClause only items whose pathkey is not
// redundant, so `GROUP BY ax, ay ... WHERE ax = 1` groups on ay alone and
// ax becomes a passthrough column. With every key pinned nothing is pruned
// (PG's keyless GroupAggregate returns no row on empty input).
func TestRedundantConstGroupKeyIsPruned(t *testing.T) {
	cat := scopeTestCatalog(t)
	agg := findAggregateGK(planSQL(t, cat, "SELECT ax, ay, count(*) FROM a WHERE ax = 1 GROUP BY ax, ay"))
	if agg == nil {
		t.Fatal("no aggregate")
	}
	if len(agg.GroupExprs) != 1 {
		t.Fatalf("group keys = %d, want 1 (ax pinned by WHERE)", len(agg.GroupExprs))
	}
	if cr, ok := agg.GroupExprs[0].(*ColumnRef); !ok || cr.Name != "ay" {
		t.Errorf("remaining key = %v, want ay", agg.GroupExprs[0])
	}
	if len(agg.Passthrough) == 0 {
		t.Error("pinned key must stay addressable as a passthrough column")
	}

	// M0146-0102: with every key pinned, PG prunes them all and runs a
	// keyless GROUPED aggregate (no row over empty input), which goopg marks
	// GroupedNoKeys.
	all := findAggregateGK(planSQL(t, cat, "SELECT ax, ay, count(*) FROM a WHERE ax = 1 AND ay = 2 GROUP BY ax, ay"))
	if all == nil || len(all.GroupExprs) != 0 || !all.GroupedNoKeys {
		t.Error("with every key pinned all keys are pruned and the aggregate stays grouped (GroupedNoKeys)")
	}
	// It is costed as PG's AGG_SORTED: it can start with its input.
	if in := legacyDisplayCostOf(all.Child); all.StartupCost != in.StartupCost || all.TotalCost <= in.TotalCost {
		t.Errorf("keyless grouped aggregate costs %v..%v over an input of %v..%v",
			all.StartupCost, all.TotalCost, in.StartupCost, in.TotalCost)
	}
	group := findAggregateGK(planSQL(t, cat, "SELECT ax FROM a WHERE ax = 1 GROUP BY ax"))
	if in := legacyDisplayCostOf(group.Child); group.TotalCost != in.TotalCost {
		t.Errorf("Group costs %v over an input of %v", group.TotalCost, in.TotalCost)
	}

	or := findAggregateGK(planSQL(t, cat, "SELECT ax, ay, count(*) FROM a WHERE ax = 1 OR ay = 2 GROUP BY ax, ay"))
	if or == nil || len(or.GroupExprs) != 2 {
		t.Error("an equality under OR pins nothing")
	}
}

// TestOrderItemPinnedByWhere pins the ORDER BY half: a pinned item sorts
// nothing (PG's redundant sort pathkey), so a query ordered only by pinned
// items needs no Sort.
func TestOrderItemPinnedByWhere(t *testing.T) {
	cat := scopeTestCatalog(t)
	for _, c := range []struct {
		sql  string
		keys int
	}{
		{"SELECT ax, ay FROM a WHERE ax = 1 ORDER BY ax", 0},
		{"SELECT ax FROM a WHERE a.ax = 1 AND ay > 3 ORDER BY ax, ay", 1},
		{"SELECT ax FROM a WHERE ax = 1 AND ay = ax ORDER BY ay, ax", 0},
		{"SELECT ax FROM a WHERE ax = 1.5 ORDER BY ax", 1}, // (ax)::numeric = 1.5
		{"SELECT a1.ax FROM a a1, a a2 WHERE a1.ax = 1 ORDER BY a2.ax", 1},
		{"SELECT a1.ax FROM a a1 JOIN a a2 ON a1.ax = a2.ax AND a2.ax = 1 ORDER BY a1.ax", 0},
		{"SELECT a1.ax FROM a a1 LEFT JOIN a a2 ON a2.ax = 1 ORDER BY a2.ax", 1},
		{"SELECT ax, 5 AS y FROM a ORDER BY y, current_date, ax", 1},
		{"SELECT ax FROM a ORDER BY random()", 1},
		{"SELECT ax, ay FROM a WHERE ax = 1 GROUP BY GROUPING SETS (ax, ay) ORDER BY ax, ay", 2},
	} {
		keys := 0
		forEachPlanNode(planSQL(t, cat, c.sql), func(n Node) bool {
			if s, ok := n.(*Sort); ok {
				keys = len(s.Keys)
			}
			return keys == 0
		})
		if keys != c.keys {
			t.Errorf("%s: %d sort keys, want %d", c.sql, keys, c.keys)
		}
	}
}

// TestSplitAggregateSortedUsesGatherMerge pins the run-time error fix: a
// sorted aggregate split by the parallel post-pass sits on a Gather Merge,
// never on a plain Gather (a sorted finalize needs merge-ordered input).
func TestSplitAggregateSortedUsesGatherMerge(t *testing.T) {
	agg := sizedAggFixture(t, 1000, 10, 1, 1)
	agg.Strategy = AggStrategySorted
	fin, ok := splitAggregate(agg, 2).(*Aggregate)
	if !ok {
		t.Fatal("split did not return an aggregate")
	}
	if fin == agg {
		t.Skip("fixture keys not expressible as merge keys")
	}
	if _, isGM := fin.Child.(*GatherMerge); !isGM {
		t.Fatalf("sorted finalize child = %T, want *GatherMerge", fin.Child)
	}
	if fin.Strategy != AggStrategySorted || fin.PartialSource == nil || fin.PartialSource.Strategy != AggStrategySorted {
		t.Error("both halves must stay sorted")
	}
}
