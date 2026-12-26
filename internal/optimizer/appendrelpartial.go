package optimizer

import (
	"math/bits"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
)

// addPartitionPartialPaths is the partial part of add_paths_to_append_rel for a
// partitioned table or an inheritance tree: an Append of the partial scans of the
// members, and one in which a member with a cheaper serial path is run by a single
// participant. Those of a UNION ALL come from addAppendRelPartialPaths.
func (s *searchCtx) addPartitionPartialPaths() {
	if s == nil || !s.parallelModeOK || s.cp.keepAppendRelsWhole {
		return
	}
	for i, rel := range s.levelRels(1) {
		if i >= len(s.relInfos) {
			break
		}
		so, f := appendRelLeaf(rel)
		if !isInheritanceAppendRel(so) || !rel.ConsiderParallel || s.relInfos[i].lateral != 0 {
			continue
		}
		members, numbers := childMembers(so)
		ps := relPartScheme(rel)
		if len(members) < 2 || ps != nil && len(members) != len(ps.parts) {
			continue
		}
		sized := s.sizedMembers[rel]
		if sized == nil {
			sized = s.sizeAppendMembers(i, rel, so, f, ps, members)
		}
		if !sized.ok {
			continue
		}
		partial, cheapest := make([]*Path, len(members)), make([]*Path, len(members))
		serial := false
		for j, m := range members {
			c := sized.rels[j]
			var p *Path
			if sized.fills[j] != nil {
				p = s.partialMemberScan(c, m, s.relInfos[i])
			} else if c.memberScan != nil {
				if p = s.partialMemberScan(c.memberScan, m, s.relInfos[i]); p != nil {
					p = &Path{Kind: PathAppendMember, Rel: c, Children: []*Path{p}, member: c.memberOf,
						Cost: p.Cost, Rows: p.Rows, DisabledNodes: p.DisabledNodes, ParallelSafe: true, ParallelWorkers: p.ParallelWorkers}
					s.baseRelNarrowedWidths(rel).applyTo(p)
				}
			}
			if p == nil {
				partial = nil
				break
			}
			partial[j], cheapest[j] = p, p
			if np := cheapestUnparameterized(c); np != nil && np.Kind != PathPrebuilt && np.DisabledNodes <= p.DisabledNodes &&
				(np.DisabledNodes < p.DisabledNodes || np.Cost.Total <= p.Cost.Total) {
				cheapest[j], serial = np, true
			}
		}
		if partial == nil {
			continue
		}
		rows := -1.0
		file := func(children []*Path) {
			p := newPartialAppendPath(rel, children, sized.fills, numbers, s.cp)
			p.pwParents = []*SetOp{so}
			if rows >= 0 {
				p.Rows = rows // the estimates of both are the same
			}
			rows = p.Rows
			addPartialPath(rel, p, "appendrel-children.partial")
		}
		file(partial)
		if serial && s.cp.enableParallelAppend {
			file(cheapest)
		}
	}
}

// partialMemberScan is the cheapest partial path of a member, which has one at any
// size (create_plain_partial_paths).
func (s *searchCtx) partialMemberScan(c *RelOptInfo, member Node, info baseRelInfo) *Path {
	tbl := memberTable(member)
	if _, ok := leafBaseScan(memberScanRoot(c.baseLeaf)).(*SeqScan); !ok || tbl == nil {
		return nil
	}
	info.table, info.statsTable, info.appendrel = tbl, nil, false
	info.baseRows = childRelTuples(c.baseLeaf, tbl)
	info.localFilter = memberLocalFilter(c.baseLeaf)
	info.hasLocalFilter = info.localFilter != nil
	pages, tuples, qualOps := baseSeqScanCostInputs(info, memberScanRoot(c.baseLeaf), c.Rows, c.Width)
	cp := s.cp
	cp.otherMemberRel = true
	workers := computeParallelWorkerForRel(cp, pages, tableParallelWorkersReloption(tbl))
	if workers <= 0 {
		return nil
	}
	p := newPrebuiltPath(c, ownScan(c.baseLeaf))
	p.Cost, p.Rows = costParallelSeqscan(cp, pages, tuples, c.Rows, qualOps, workers)
	p.DisabledNodes = prebuiltLeafDisabledNodes(cp, memberScanRoot(c.baseLeaf))
	p.ParallelSafe, p.ParallelWorkers = true, workers
	for _, i := range c.PartialPathlist {
		if i.DisabledNodes < p.DisabledNodes || i.DisabledNodes == p.DisabledNodes && i.Cost.Total < p.Cost.Total {
			p = i
		}
	}
	return p
}

// ownScan copies the scan leaf, as a plan has its own costs in the nodes.
func ownScan(leaf Node) Node {
	switch n := leaf.(type) {
	case *Filter:
		c := *n
		c.Child = ownScan(n.Child)
		return &c
	case *SeqScan:
		c := *n
		return &c
	}
	return leaf
}

// newPartialAppendPath is create_append_path for a partial path, priced as
// cost_append does it. Children without workers are run whole.
func newPartialAppendPath(rel *RelOptInfo, children []*Path, fills []map[int]Expr, numbers []int, cp costParams) *Path {
	workers := 0
	for _, c := range children {
		workers = max(workers, c.ParallelWorkers)
	}
	if cp.enableParallelAppend {
		workers = max(workers, bits.Len(uint(len(children))))
	}
	workers = min(workers, cp.maxParallelWorkersPerGather)
	order := make([]int, len(children))
	for i := range order {
		order[i] = i
	}
	if cp.enableParallelAppend {
		slices.SortStableFunc(order, func(a, b int) int {
			x, y := parallelAppendArm{path: children[a], nonPartial: children[a].ParallelWorkers == 0}, parallelAppendArm{path: children[b], nonPartial: children[b].ParallelWorkers == 0}
			switch {
			case parallelAppendArmLess(x, y):
				return -1
			case parallelAppendArmLess(y, x):
				return 1
			}
			return 0
		})
	}
	p := &Path{Kind: PathPartitionwiseAppend, Rel: rel, ParallelSafe: true, ParallelWorkers: workers, ParallelAware: cp.enableParallelAppend}
	divisor := getParallelDivisor(workers, cp.parallelLeaderParticipation)
	var whole []float64
	for at, i := range order {
		c := children[i]
		p.Children = append(p.Children, c)
		if i < len(fills) {
			p.pwFills = append(p.pwFills, fills[i])
		}
		if i < len(numbers) {
			p.pwNumbers = append(p.pwNumbers, numbers[i])
		}
		if at == 0 || p.ParallelAware && at < workers && c.Cost.Startup < p.Cost.Startup {
			p.Cost.Startup = c.Cost.Startup
		}
		if c.ParallelWorkers == 0 {
			whole = append(whole, c.Cost.Total)
			p.Rows += c.Rows / divisor
		} else {
			p.Rows += c.Rows * (getParallelDivisor(c.ParallelWorkers, cp.parallelLeaderParticipation) / divisor)
			p.Cost.Total += c.Cost.Total
		}
		p.DisabledNodes += c.DisabledNodes
	}
	p.Rows = clampRowEst(p.Rows)
	p.Cost.Total += appendNonPartialCost(whole, workers) + cp.cpuTupleCost*appendCPUCostMultiplier*p.Rows
	rel.joinNarrow.applyTo(p)
	return p
}

// appendRelConsiderParallel is set_append_rel_size's part of consider_parallel: each
// member has to allow it.
func appendRelConsiderParallel(so *SetOp, cat catalog.Catalog) bool {
	if !isInheritanceAppendRel(so) {
		return false
	}
	members, _ := childMembers(so)
	for _, m := range members {
		tbl := memberTable(m)
		if tbl == nil || !relConsiderParallel(memberScanRoot(m), tbl, cat) {
			return false
		}
	}
	return len(members) > 0
}
