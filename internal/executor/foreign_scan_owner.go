package executor

import (
	"slices"

	"github.com/goopg/goopg/internal/optimizer"
)

// foreignScanOwner ends the foreign scans of plans that run again and again: those
// of a SubPlan and of the inner side of a LATERAL join. Between two runs their
// operators are closed, but as in PostgreSQL that is no end of the scan: the next
// Open is ExecReScanForeignScan, which can keep the rows or the cursor.
type foreignScanOwner struct {
	ctx   *Context
	plans []*optimizer.ForeignScan
	scans []*foreignScanOp // those that have begun
}

// begin makes w the owner of the foreign scans in plans, unless a plan around them
// that also runs again owns them already.
func (w *foreignScanOwner) begin(ctx *Context, plans []*optimizer.ForeignScan) {
	if len(plans) == 0 {
		return
	}
	w.ctx, w.plans = ctx, plans
	n := len(ctx.scanOwners)
	ctx.scanOwners = append(ctx.scanOwners[:n:n], w)
}

// end ends the scans. It returns the first error.
func (w *foreignScanOwner) end() error {
	if w.ctx == nil {
		return nil
	}
	var first error
	w.ctx.scanOwners = slices.DeleteFunc(slices.Clone(w.ctx.scanOwners), func(o *foreignScanOwner) bool { return o == w })
	for _, scan := range w.scans {
		scan.owner = nil
		if err := scan.end(); first == nil {
			first = err
		}
	}
	w.ctx, w.scans = nil, nil
	return first
}

// ownForeignScan returns the owner of o, or nil if its operator ends it. It is the
// outermost one, but of this context: a function that calls itself has the same plans.
func (c *Context) ownForeignScan(o *foreignScanOp) *foreignScanOwner {
	for _, w := range c.scanOwners {
		if w.ctx == c && slices.Contains(w.plans, o.plan) {
			w.scans = append(w.scans, o)
			return w
		}
	}
	return nil
}

func appendForeignScans(scans []*optimizer.ForeignScan, n optimizer.Node) []*optimizer.ForeignScan {
	if scan, ok := n.(*optimizer.ForeignScan); ok && scan.Operation == optimizer.ForeignSelect {
		return append(scans, scan)
	}
	for _, c := range optimizer.PlanChildren(n) {
		scans = appendForeignScans(scans, c)
	}
	return scans
}
