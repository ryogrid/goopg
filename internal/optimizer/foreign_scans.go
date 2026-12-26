package optimizer

// ForeignScans lists the foreign scans under root, sublinks included.
func ForeignScans(root Node) []*ForeignScan {
	var scans []*ForeignScan
	forEachPlanNodeDeep(root, func(n Node) {
		if s, ok := n.(*ForeignScan); ok {
			scans = append(scans, s)
		}
	})
	return scans
}
