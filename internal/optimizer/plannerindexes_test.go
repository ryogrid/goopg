package optimizer

import (
	"testing"

	"github.com/goopg/goopg/internal/catalog"
)

type indexList struct {
	catalog.Catalog
	list []*catalog.Index
}

func (c indexList) IndexesOnTable(*catalog.Table, ...uint32) []*catalog.Index { return c.list }

func TestPlannerIndexesLeavesOutUnusable(t *testing.T) {
	checks := 0
	verdict := func(ordered bool) *catalog.IndexOrder {
		return catalog.NewIndexOrder(func() bool { checks++; return ordered })
	}
	cat := indexList{list: []*catalog.Index{
		{Name: "good"}, {Name: "invalid", Invalid: true}, {Name: "checked", Order: verdict(true)}, {Name: "misordered", Order: verdict(false)},
	}}
	for range 2 {
		got := ""
		for _, idx := range plannerIndexes(cat, nil) {
			got += idx.Name + " "
		}
		if got != "checked good " {
			t.Errorf("usable indexes: %s", got)
		}
	}
	if checks != 2 {
		t.Errorf("%d checks of two indexes, want one each", checks)
	}
}
