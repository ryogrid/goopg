package optimizer

// M0146-0005dr — SS_charge_for_initplans (subselect.c:2248): the cost of a
// query level's initPlans is charged to the plan node that runs them.
//
// PG gives every query level (the statement, each sublink's subquery, each
// subquery it keeps as a Subquery Scan) its own list of initPlans: the
// uncorrelated sublinks it turned into InitPlans, and — SS_process_ctes —
// one per kept CTE. SS_charge_for_initplans adds their summed
// startup_cost + per_call_cost (SS_compute_initplan_cost, subselect.c:2312)
// to both the startup and the total cost of every path of the level's final
// rel, so the plan node at the top of the level carries the work its
// initPlans do; SS_attach_initplans hangs them there. TPC-DS Q59's Limit is
// 62384.58 in PG — its Sort's 8024.44 plus the `wss` CTE's 54360.13 — and
// goopg printed 7949.85, the Sort alone.
//
// goopg plans initPlans and CTE bodies as subtrees hung off expressions and
// CTE scans, priced nowhere above themselves. chargeInitPlans runs once, at
// Plan()'s tail while the Subquery Scan wrappers still mark PG's levels, and
// records each level's charge on its top node; the cost display
// (legacyDisplayCostOf / explainCostFields) adds it, so every node above a
// charged top — derived from its children — carries it too, as PG's do.

// InitPlanCharge is embedded in the plan nodes that can be the top of a
// query level. It holds that level's initPlan cost (zero elsewhere).
type InitPlanCharge struct {
	planPermissions
	initPlanCharge float64
	// levelTop marks a derived table's top that the join search priced as a
	// query level of its own (M0146-0005dw); the tail walk charges it as one.
	levelTop bool
	// queryLevelTop marks the top node of a query level (M0146-0104):
	// SS_attach_initplans hangs the level's initPlans there, where EXPLAIN
	// prints them, not on the node whose expression reads them.
	queryLevelTop bool
	// partialWall marks the top node of a FROM subquery with ORDER BY,
	// LIMIT or OFFSET. PG gives such a subquery's final rel no partial paths
	// (grouping_planner copies partial paths into final_rel only from a
	// current_rel that create_ordered_paths and the limit step leave without
	// any, planner.c), so no parallel section above the subquery may
	// partition its input: its order — which an enclosing array_agg or
	// string_agg reads — or its LIMIT would be lost. drivingScan stops here.
	// It sits on the subquery's own top node, which survives the trivial
	// SubqueryScan strip. P0-E27.
	partialWall bool
	// mergedLevels is the number of levels further out whose top was a Subquery Scan
	// above this node that is gone: their InitPlans are here, too
	// (clean_up_removed_plan_level).
	mergedLevels int
	// elided marks the top node of a subquery whose Subquery Scan is gone.
	elided bool
	// elidedAs is that Subquery Scan.
	elidedAs *SubqueryScan
	// loneMember marks the scan of a simple UNION ALL member that is left alone: a
	// relation of the query, but no RELOPT_BASEREL.
	loneMember bool
	// dropped are the CTEs read by what a dummy rel replaced (dropped_cte.go).
	dropped *droppedCTEs
}

func (c *InitPlanCharge) setElided(as *SubqueryScan) { c.elided, c.elidedAs = true, as }
func (c *InitPlanCharge) isElided() bool             { return c.elided }
func (c *InitPlanCharge) elidedScan() *SubqueryScan  { return c.elidedAs }

func (c *InitPlanCharge) setLoneMember()     { c.loneMember = true }
func (c *InitPlanCharge) isLoneMember() bool { return c.loneMember }

func (c *InitPlanCharge) merged() int { return c.mergedLevels }

// mergeLevel takes over the level of a Subquery Scan above, with its charge.
func (c *InitPlanCharge) mergeLevel(scan *InitPlanCharge) {
	c.mergedLevels += 1 + scan.mergedLevels
	c.initPlanCharge += scan.initPlanCharge
}

func isElided(n Node) bool {
	c, ok := n.(interface{ isElided() bool })
	return ok && c.isElided()
}

// isPartialWall reports the P0-E27 mark.
func (c *InitPlanCharge) isPartialWall() bool { return c.partialWall }

// setPartialWall sets the P0-E27 mark.
func (c *InitPlanCharge) setPartialWall() { c.partialWall = true }

// partialWallAt reports whether n is the top of a subquery that no parallel
// section above may partition (InitPlanCharge.partialWall).
func partialWallAt(n Node) bool {
	w, ok := n.(interface{ isPartialWall() bool })
	return ok && w.isPartialWall()
}

// markPartialWall sets the mark on n when its type carries one; it reports
// whether it could.
func markPartialWall(n Node) bool {
	w, ok := n.(interface{ setPartialWall() })
	if ok {
		w.setPartialWall()
	}
	return ok
}

// InitPlanChargeCost is the cost of the initPlans this node runs.
func (c *InitPlanCharge) InitPlanChargeCost() float64 { return c.initPlanCharge }

func (c *InitPlanCharge) setInitPlanCharge(v float64) { c.initPlanCharge = v }

func (c *InitPlanCharge) markLevelTop()    { c.levelTop = true }
func (c *InitPlanCharge) isLevelTop() bool { return c.levelTop }

func (c *InitPlanCharge) markQueryLevelTop()    { c.queryLevelTop = true }
func (c *InitPlanCharge) isQueryLevelTop() bool { return c.queryLevelTop }

// IsQueryLevelTop reports whether n is the top node of a query level as the
// charge walk found it (the statement, a sublink plan, a kept subquery or CTE
// body, a derived table the search priced as a level).
func IsQueryLevelTop(n Node) bool {
	c, ok := n.(initPlanCharger)
	return ok && c.isQueryLevelTop()
}

// LevelInitPlansOf returns the initPlans of the query level whose top node
// is n — what PG's SS_attach_initplans attaches to that node — or nil when
// n is not a level's top. They are read from the plan as it stands, not
// recorded when the charge walk ran: later passes (stripSublinkBodies)
// replace sublink expressions and bodies, and EXPLAIN numbers the final
// ones. The walk covers the level's own nodes: it stops at another level's
// top, a Subquery Scan's or CTE scan's body, and never enters a sublink's
// plan.
func LevelInitPlansOf(n Node) []SublinkRef {
	var modified Node // what a ModifyTable reads is of its level
	switch x := n.(type) {
	case *Insert:
		modified = x.Source
	case *Update:
		modified = x.Child
	case *Delete:
		modified = x.Child
	case *Merge:
		if x.Tree != nil {
			modified = x.Source
		}
	default:
		if top, ok := n.(initPlanCharger); !ok || !top.isQueryLevelTop() {
			return nil
		}
	}
	var out []SublinkRef
	seen := map[Node]bool{}
	claim := func(sl SublinkRef) {
		if !seen[sl.Plan] {
			seen[sl.Plan] = true
			out = append(out, sl)
		}
	}
	noValues, merged := isAppendRelLevel(n), 0
	if top, ok := n.(initPlanCharger); ok {
		merged = top.merged()
	}
	// inner says that x is of another level, and inside how many levels
	// are between.
	var walk func(x Node, inside int, inner bool)
	walk = func(x Node, inside int, inner bool) {
		if x == nil {
			return
		}
		if x != n && x != modified {
			if lt, ok := x.(initPlanCharger); ok && lt.isQueryLevelTop() {
				inner = true
				if !isAppendRelLevel(x) {
					inside += 1 + lt.merged()
				}
			}
		}
		for _, sl := range NodeSublinks(x) {
			if sl.Plan == nil || !SublinkIsInitPlan(sl.Expr) {
				continue
			}
			if o := outwardOf(sl.Expr); o == 0 && !inner || o > 0 && o >= inside && o <= inside+merged && !noValues {
				claim(sl)
			}
		}
		switch x := x.(type) {
		case *SubqueryScan:
			if x.Child != nil {
				walk(chargeTarget(x.Child), inside, true)
			}
			return
		case *CTEScan:
			if x.Inlined() && x.Child != nil {
				walk(chargeTarget(x.Child), inside, true)
			}
			return
		}
		kids, _ := planChildNodes(x)
		for _, k := range kids {
			walk(k, inside, inner)
		}
	}
	walk(n, 0, false)
	return out
}

// isAppendRelLevel says that n is the UNION ALL of a subquery. In PostgreSQL that is a part
// of the level around it, whose arms are the levels.
func isAppendRelLevel(n Node) bool {
	x, ok := n.(*SetOp)
	return ok && x.isLevelTop() && x.IsUnionAllAppendRel()
}

type initPlanCharger interface {
	InitPlanChargeCost() float64
	setInitPlanCharge(float64)
	markLevelTop()
	isLevelTop() bool
	markQueryLevelTop()
	isQueryLevelTop() bool
	merged() int
	mergeLevel(*InitPlanCharge)
}

// chargeDerivedLeafLevel charges a derived-table leaf of the join search as
// the query level it is, before the search prices it (M0146-0005dw). PG plans
// a subquery in FROM as its own level: SS_charge_for_initplans adds that
// level's initPlans to its final rel's paths (subselect.c), and the parent's
// SubqueryScan path costs the charged subplan, so the joins above carry the
// initPlans' work. goopg's plan keeps no Subquery Scan over such a leaf, so
// the tail walk filed its initPlans under the statement's top: the search
// priced the leaf without them — TPC-DS Q44's two ranked derived tables each
// ~16k short, so its top Merge Join started below its own inputs. The mark
// makes the tail walk charge the leaf as a level too, not again at the top.
func chargeDerivedLeafLevel(leaf Node) {
	c := &initPlanChargeWalk{done: map[Node]bool{}, cteSeen: map[Node]bool{}}
	target := chargeTarget(leaf)
	if scan, ok := target.(*SubqueryScan); ok {
		// The level is below the scan.
		if u, ok := chargeTarget(scan.Child).(*SetOp); ok {
			u.markLevelTop()
		}
		c.level(scan.Child)
		return
	}
	t, ok := target.(initPlanCharger)
	if !ok {
		return
	}
	t.markLevelTop()
	c.level(leaf)
}

// InitPlanChargeOf returns n's initPlan charge, zero when n carries none.
func InitPlanChargeOf(n Node) float64 {
	if c, ok := n.(initPlanCharger); ok {
		return c.InitPlanChargeCost()
	}
	return 0
}

// withInitPlanCharge adds n's charge to a display cost.
func withInitPlanCharge(n Node, pc PlanCost) PlanCost {
	if ch := InitPlanChargeOf(n); ch != 0 {
		pc.StartupCost += ch
		pc.TotalCost += ch
	}
	return pc
}

// chargeInitPlans computes and records every query level's initPlan charge
// beneath root. Idempotent: a charge is set, never added, so the re-entrant
// Plan() calls a view body or EXPLAIN's inner statement makes leave the same
// numbers.
func chargeInitPlans(root Node) {
	if root == nil {
		return
	}
	c := &initPlanChargeWalk{done: map[Node]bool{}, cteSeen: map[Node]bool{}}
	raised := c.level(root)
	if top, ok := chargeTarget(root).(initPlanCharger); ok {
		counted := map[Node]bool{}
		for _, r := range raised { // a level can be gone
			if !counted[r.Plan] {
				counted[r.Plan] = true
				top.setInitPlanCharge(top.InitPlanChargeCost() + initPlanCost(r.Expr, r.Plan))
			}
		}
	}
	// CTE bodies: PG charges each kept CTE to the level whose WITH declared
	// it. goopg's plan carries no declaring-level marker — EXPLAIN hoists
	// every `CTE <name>` section to the root for the same reason
	// (explain_cte.go) — so the statement's top is charged with every kept
	// body, which is the declaring level for a top-level WITH.
	if len(c.cteBodies) > 0 {
		target := chargeTarget(root)
		total := InitPlanChargeOf(target)
		for _, b := range c.cteBodies {
			total += legacyDisplayCostOf(chargeTarget(b)).TotalCost
		}
		if ch, ok := target.(initPlanCharger); ok {
			ch.setInitPlanCharge(total)
		}
	}
}

// raisedInitPlan is an InitPlan that belongs to a level further out by outward.
type raisedInitPlan struct {
	SublinkRef
	outward int
}

type initPlanChargeWalk struct {
	done      map[Node]bool
	cteSeen   map[Node]bool
	cteBodies []Node
}

// level charges the query level whose top node is top: the sum of
// initPlanCost over the uncorrelated sublinks hung off the level's own
// nodes. A sublink's plan, a kept Subquery Scan's subplan and a CTE body
// are levels of their own, charged first so a parent reads their charged
// cost. It returns the InitPlans that belong to a level further out.
func (c *initPlanChargeWalk) level(top Node) (raised []raisedInitPlan) {
	if top == nil || c.done[top] {
		return nil
	}
	c.done[top] = true
	charge := 0.0
	counted := map[Node]bool{}
	var walk func(n Node)
	self := chargeTarget(top)
	appendRel := isAppendRelLevel(self)
	take := func(from []raisedInitPlan) {
		for _, r := range from {
			if !appendRel {
				r.outward--
			}
			if r.outward > 0 {
				raised = append(raised, r)
			} else if !counted[r.Plan] {
				counted[r.Plan] = true
				charge += initPlanCost(r.Expr, r.Plan)
			}
		}
	}
	walk = func(n Node) {
		if n == nil {
			return
		}
		if n != self {
			if lt, ok := n.(initPlanCharger); ok && lt.isLevelTop() {
				// A derived table the search priced as its own level.
				take(c.level(n))
				return
			}
		}
		for _, s := range DroppedCTEScans(n) {
			walk(s)
		}
		for _, sl := range NodeSublinks(n) {
			if sl.Plan == nil {
				continue
			}
			c.level(sl.Plan)
			if r, ok := n.(*Result); ok && r.minmaxCharged && n != self {
				// Already in the Result's own cost (create_minmaxagg_path).
				continue
			}
			if o := outwardOf(sl.Expr); o > 0 {
				raised = append(raised, raisedInitPlan{sl, o})
				continue
			}
			if SublinkIsInitPlan(sl.Expr) && !counted[sl.Plan] {
				counted[sl.Plan] = true
				charge += initPlanCost(sl.Expr, sl.Plan)
			}
		}
		switch x := n.(type) {
		case *CTEDMLPrefix:
			for _, d := range x.DMls {
				c.level(d)
				c.cteBodies = append(c.cteBodies, d)
			}
			walk(x.Body)
			return
		case *SubqueryScan:
			if u, ok := chargeTarget(x.Child).(*SetOp); ok {
				u.markLevelTop()
			}
			take(c.level(x.Child))
			return
		case *SetOp:
			// Each arm of a set operation is a query level of its own
			// (recurse_set_operations plans it as a subquery, and an
			// appendrel member keeps its own init_plans too): PG prints
			// `w = (select 2)`'s InitPlan on that arm's scan, not on the
			// Append (M0146-0105). A nested link of the same chain is not
			// an arm, and the members of a table that has children are part of
			// this level.
			if isInheritanceAppendRel(x) || len(x.PartitionwiseParents) > 0 {
				for _, m := range AppendMembers(x) {
					walk(m)
				}
				return
			}
			for _, arm := range []Node{x.Left, x.Right} {
				if _, link := arm.(*SetOp); link {
					walk(arm)
				} else {
					take(c.level(arm))
				}
			}
			return
		case *CTEScan:
			if x.Child == nil {
				return
			}
			if _, ok := x.Child.(*WorkTableScan); ok {
				return // the scan itself, no query of a WITH list
			}
			take(c.level(x.Child))
			if !x.Inlined() && !c.cteSeen[x.Child] {
				c.cteSeen[x.Child] = true
				c.cteBodies = append(c.cteBodies, x.Child)
			}
			return
		}
		kids, _ := planChildNodes(n)
		for _, k := range kids {
			walk(k)
		}
	}
	walk(top)
	if ch, ok := chargeTarget(top).(initPlanCharger); ok {
		ch.setInitPlanCharge(charge)
		ch.markQueryLevelTop()
	}
	return raised
}

// chargeTarget is the node a level's charge is recorded on: its top, below
// any Project. PG's projection is the final path's target, not a node, and
// EXPLAIN renders a goopg Project into the node beneath it
// (walkPlanFiltered), so that node is where PG's final-rel path shows.
func chargeTarget(top Node) Node {
	for {
		switch x := top.(type) {
		case *Project:
			if x.Child == nil {
				return top
			}
			top = x.Child
		case *CTEDMLPrefix:
			top = x.Body
		case *Filter:
			if c, ok := x.Predicate.(*BooleanConst); !ok || !c.Value {
				return top
			}
			top = x.Child
		default:
			return top
		}
	}
}

// initPlanCost is SS_compute_initplan_cost's per-initPlan term,
// startup_cost + per_call_cost as cost_subplan (costsize.c) sets them for a
// non-hashed sublink with no parameters: an EXISTS fetches one row
// (startup + run cost / rows), every other kind reads all of them (the
// plan's total cost). The test expression's own cost is not added.
func initPlanCost(e Expr, plan Node) float64 {
	// The subplan's cost is its top printed node's, as for the charge.
	pc := legacyDisplayCostOf(chargeTarget(plan))
	if _, isExists := e.(*ExistsExpr); isExists {
		rows := pc.PlanRows
		if rows < 1 {
			rows = 1
		}
		return pc.StartupCost + (pc.TotalCost-pc.StartupCost)/rows
	}
	return pc.TotalCost
}
