package optimizer

import (
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// alteredWhilePlanning lets another transaction rename a column right after the
// planner has looked the table up for the n-th time.
type alteredWhilePlanning struct {
	catalog.Catalog
	n      int
	rename func(*catalog.Table)
}

func (c *alteredWhilePlanning) Unwrap() catalog.Catalog { return c.Catalog }

func (c *alteredWhilePlanning) LookupTable(name parser.ObjectName, dbOid ...uint32) (*catalog.Table, bool) {
	t, ok := c.Catalog.LookupTable(name, dbOid...)
	if c.n--; c.n == 0 {
		c.rename(t)
	}
	return t, ok
}

func TestPlanDuringAlterTable(t *testing.T) {
	plan := func(sql string, cat catalog.Catalog) error {
		stmts, err := parser.Parse(sql)
		if err != nil {
			t.Fatal(err)
		}
		_, err = Plan(stmts[0], cat)
		return err
	}
	for n := 1; ; n++ {
		base := catalog.NewInMemory()
		if _, err := base.CreateTable(parser.ObjectName{Name: "t"}, []catalog.Column{{Name: "m", Type: catalog.Type{Name: "int4"}}}); err != nil {
			t.Fatal(err)
		}
		other := base.ForSession("s2").WithUndo(func(func()) {})
		other.Uncommitted(func(func()) {})
		cat := &alteredWhilePlanning{Catalog: base.ForSession("s1"), n: n, rename: func(tbl *catalog.Table) {
			catalog.Track(other, tbl)
			tbl.Columns = []catalog.Column{{Name: "m2", Type: tbl.Columns[0].Type}}
		}}
		if err := plan("SELECT m FROM t", cat); err != nil {
			t.Errorf("altered after lookup %d: %v", n, err)
		}
		if cat.n > 0 { // there are fewer lookups
			if n == 1 {
				t.Error("the table was not altered")
			}
			return
		}
		if plan("SELECT m2 FROM t", cat) == nil {
			t.Error("the change of the other transaction is visible")
		}
	}
}
