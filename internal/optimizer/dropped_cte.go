package optimizer

// droppedCTEs are the CTE scans of a part of the plan that a dummy rel
// replaced. PG has planned a referenced CTE by then (SS_process_ctes), so its
// subplan stays with the query level: EXPLAIN prints it and the level pays for
// it, though it is never executed.
type droppedCTEs struct{ scans []*CTEScan }

func (c *InitPlanCharge) droppedCTEList() *droppedCTEs     { return c.dropped }
func (c *InitPlanCharge) setDroppedCTEList(d *droppedCTEs) { c.dropped = d }

type droppedCTECarrier interface {
	droppedCTEList() *droppedCTEs
	setDroppedCTEList(*droppedCTEs)
}

// DroppedCTEScans returns the scans of CTEs whose references were replaced by
// n, or by a dummy rel that n took the place of.
func DroppedCTEScans(n Node) []*CTEScan {
	if c, ok := n.(droppedCTECarrier); ok && c.droppedCTEList() != nil {
		return c.droppedCTEList().scans
	}
	return nil
}

func mergeDroppedCTEs(a, b *droppedCTEs) *droppedCTEs {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	return &droppedCTEs{scans: append(append([]*CTEScan(nil), a.scans...), b.scans...)}
}

// keepDroppedCTEs records on to the CTEs that from reads, before to takes the
// place of from in the plan.
func keepDroppedCTEs(to, from Node) {
	c, ok := to.(droppedCTECarrier)
	if !ok {
		return
	}
	var scans []*CTEScan
	seen := map[Node]bool{}
	var walk func(n Node)
	walk = func(n Node) {
		if n == nil || seen[n] {
			return
		}
		seen[n] = true
		scans = append(scans, DroppedCTEScans(n)...)
		switch s := n.(type) {
		case *CTEScan:
			scans = append(scans, s)
			return
		case *SubqueryScan:
			// PG does not plan the subquery of a dummy rel, nor its CTEs. A CTE
			// of this level that only the subquery reads is missed here.
			return
		}
		kids, _ := planChildNodes(n)
		for _, k := range kids {
			walk(k)
		}
		for _, sp := range NodeSubplans(n) {
			walk(sp)
		}
	}
	walk(from)
	if len(scans) > 0 {
		c.setDroppedCTEList(mergeDroppedCTEs(c.droppedCTEList(), &droppedCTEs{scans: scans}))
	}
}
