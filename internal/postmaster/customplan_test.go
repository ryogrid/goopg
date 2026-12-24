package postmaster

import (
	"errors"
	"testing"

	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/optimizer"
)

// costNode is a plan of a known cost.
type costNode struct {
	optimizer.PlanCost
	optimizer.Node
}

func (n *costNode) Output() optimizer.Schema { return nil }

func costing(total float64) *costNode {
	n := &costNode{}
	n.TotalCost, n.CostSet = total, true
	return n
}

// TestPlanSourceChoice follows choose_custom_plan (plancache.c).
func TestPlanSourceChoice(t *testing.T) {
	run := func(src *planSource, params int, mode string, opts planOptions, custom, generic float64) string {
		made := ""
		node, err := src.get(params, mode, opts, 0.0025, func(c bool) (plannedStmt, error) {
			if c {
				made += "c"
				return plannedStmt{node: costing(custom), relations: 1}, nil
			}
			made += "g"
			return plannedStmt{node: costing(generic)}, nil
		})
		if err != nil || node == nil {
			t.Fatal(node, err)
		}
		return made
	}
	for _, c := range []struct {
		name            string
		params          int
		mode            string
		opts            planOptions
		custom, generic float64
		want            []string
	}{
		{"no parameters", 0, "auto", 0, 1, 100, []string{"g", "g"}},
		// Planning is charged with 1000 * 0.0025 * (1 + 1) = 5.
		{"generic within the cost of planning", 1, "auto", 0, 10, 14, []string{"c", "c", "c", "c", "c", "g", "g"}},
		{"generic is dearer", 1, "auto", 0, 10, 16, []string{"c", "c", "c", "c", "c", "gc", "c", "c"}},
		{"forced generic", 1, "force_generic_plan", planCustom, 1, 100, []string{"g", "g"}},
		{"forced custom", 1, "force_custom_plan", planGeneric, 100, 1, []string{"c", "c", "c", "c", "c", "c", "c"}},
		{"option generic", 1, "auto", planGeneric, 1, 100, []string{"g"}},
		{"option custom", 1, "auto", planCustom, 100, 1, []string{"c", "c", "c", "c", "c", "c", "c"}},
	} {
		src := &planSource{}
		for i, want := range c.want {
			if got := run(src, c.params, c.mode, c.opts, c.custom, c.generic); got != want {
				t.Errorf("%s, execution %d: planned %q, want %q", c.name, i+1, got, want)
			}
		}
		if n := src.customPlans + src.genericPlans; n != int64(len(c.want)) {
			t.Errorf("%s: %d plans counted", c.name, n)
		}
	}
	src := &planSource{}
	if _, err := src.get(1, "", 0, 0.0025, func(bool) (plannedStmt, error) { return plannedStmt{}, errors.New("no plan") }); err == nil || src.customPlans != 0 {
		t.Error("a failed plan is counted", err)
	}
}

func TestPlanCacheValueFree(t *testing.T) {
	pc := newPlanCache()
	if pc.isValueFree("k") {
		t.Error("marked at the start")
	}
	pc.markValueFree("k")
	if !pc.isValueFree("k") || pc.isValueFree("other") {
		t.Error("mark")
	}
	pc.store("k", costing(1), executor.ExclusiveLockEpoch())
	if e, ok := pc.lookup("k"); !ok || e.valueFree {
		t.Error("an unknown plan does not depend on the values", ok)
	}
}
