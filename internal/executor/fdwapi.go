package executor

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser/sqlkeywords"
	"github.com/goopg/goopg/internal/storage"
)

// FdwExecRoutine holds the execution callbacks of an FdwRoutine (fdwapi.h). It
// is implemented by the object that implements optimizer.FdwPlanRoutine.
type FdwExecRoutine interface {
	// BeginForeignScan prepares a scan and must not wait for the remote
	// server: the inputs of one statement are all opened before the first row
	// is asked for. It runs after the permission check and with the table
	// locked. EXPLAIN without ANALYZE does not call it.
	BeginForeignScan(ctx *Context, scan *optimizer.ForeignScan) (ForeignScanState, error)
	// ExplainForeignScan adds the wrapper's own lines to EXPLAIN. It sees the
	// plan only.
	ExplainForeignScan(scan *optimizer.ForeignScan, es *ForeignExplain) error
}

// ForeignScanContinuer is a state that can take over from the ended one of the
// same scan what a rescan in PostgreSQL keeps.
type ForeignScanContinuer interface {
	Continue(ended ForeignScanState)
}

// RowReusingScan is a ForeignScanState that can return each row in the memory of
// the one before. After ReuseRow the row of Next is the caller's only until the
// next call; its values stay.
type RowReusingScan interface {
	ReuseRow()
}

// ForeignScanState is a running foreign scan.
type ForeignScanState interface {
	// Next is IterateForeignScan: the next row, or EOF. The row has a value for
	// each column of the table (ForeignScan.Table), NULL where ForeignScan.Needed is false, and
	// belongs to the caller. For a join, the rows of ForeignScan.RowCopies follow, as
	// text of a composite value, or NULL for a row that an outer join did not find. tid matters only if ForeignScan.NeedCtid is set.
	// Values that FdwExprs supplies are to be read at the first Next after
	// Begin or ReScan (EvalForeignExprs). ctx.Ctx can be another one at every
	// call, since a portal outlives a statement.
	Next() (row Row, tid storage.ItemPointer, err error)
	// ReScan starts again. Unlike upstream it is not told whether a parameter
	// changed; the scan compares the values itself.
	ReScan() error
	// End is EndForeignScan. It is called once, after an error too, and must
	// not wait for a server that has failed.
	// An error of End is that of the statement, if it has no other.
	End() error
}

// ForeignExplain is the part of ExplainState that wrappers use.
type ForeignExplain struct {
	Verbose bool
	props   []explainProperty
	names   *explainNames
}

// RelationName is how a list of the relations of a foreign join names rel.
func (es *ForeignExplain) RelationName(rel *optimizer.ForeignScan) string {
	name := foreignRelationName(rel, es.Verbose)
	ref := es.names.disambiguatedName(rel)
	if ref == "" {
		ref, _ = explainRelBaseName(rel)
	}
	if ref != rel.Table.Name {
		name += " " + pgQuoteIdent(ref)
	}
	return name
}

func foreignRelationName(rel *optimizer.ForeignScan, verbose bool) string {
	name := explainRelName(rel.Table, verbose)
	if verbose {
		name = schemaQualify(name)
	}
	return name
}

type explainProperty struct {
	label string
	value any
}

// Text is ExplainPropertyText.
func (es *ForeignExplain) Text(label, value string) {
	es.props = append(es.props, explainProperty{label, value})
}

// Integer is ExplainPropertyInteger without a unit.
func (es *ForeignExplain) Integer(label string, value int64) {
	es.props = append(es.props, explainProperty{label, value})
}

// foreignExplainProperties is show_foreignscan_info.
func foreignExplainProperties(scan *optimizer.ForeignScan, verbose bool, nm *explainNames) []explainProperty {
	r, ok := scan.Routine.(FdwExecRoutine)
	if !ok || !scan.Planned {
		return nil
	}
	es := &ForeignExplain{Verbose: verbose, names: nm}
	if err := r.ExplainForeignScan(scan, es); err != nil {
		es.Text("Error", err.Error())
	}
	return es.props
}

// foreignModifyLabel completes the first line of an INSERT, UPDATE or DELETE.
func foreignModifyLabel(t *optimizer.ForeignTarget, label string) string {
	if t == nil || t.Alias == "" || t.Alias == t.Table.Name {
		return label
	}
	return label + " " + sqlkeywords.QuoteIdentifier(t.Alias)
}

// modifyTargetLabel adds the alias of the target to label.
func modifyTargetLabel(label string, t *catalog.Table, alias string) string {
	if alias == "" || alias == t.Name {
		return label
	}
	return label + " " + sqlkeywords.QuoteIdentifier(alias)
}

// foreignTargetOf is the target of a data-modifying node, if it is foreign.
func foreignTargetOf(n optimizer.Node) *optimizer.ForeignTarget {
	switch p := n.(type) {
	case *optimizer.Insert:
		return p.Foreign
	case *optimizer.Update:
		return p.Foreign
	case *optimizer.Delete:
		return p.Foreign
	}
	return nil
}

// foreignModifyProperties is the part of show_modifytable_info for wrappers.
func foreignModifyProperties(t *optimizer.ForeignTarget, verbose bool) []explainProperty {
	r, ok := t.Routine.(FdwModifyRoutine)
	if !ok || t.Direct {
		return nil
	}
	es := &ForeignExplain{Verbose: verbose}
	if err := r.ExplainForeignModify(t, es); err != nil {
		es.Text("Error", err.Error())
	}
	return es.props
}

// foreignScanLabel is the first line of a foreign scan.
func foreignScanLabel(p *optimizer.ForeignScan, verbose bool, nm *explainNames) string {
	if p.Rels != nil {
		return foreignScanName(p)
	}
	node := foreignScanName(p) + " on "
	rel := foreignRelationName(p, verbose)
	if dname := nm.disambiguatedName(p); dname != "" {
		return node + scanTargetRef(rel, dname)
	}
	if p.Alias != "" && p.Alias != p.Table.Name {
		return node + rel + " " + explainIdent(p.Alias)
	}
	return node + rel
}

// foreignScanName is the node's name in EXPLAIN.
func foreignScanName(p *optimizer.ForeignScan) string {
	switch p.Operation {
	case optimizer.ForeignUpdate:
		return "Foreign Update"
	case optimizer.ForeignDelete:
		return "Foreign Delete"
	}
	if p.Async {
		return "Async Foreign Scan"
	}
	return "Foreign Scan"
}

func foreignExplainLines(n optimizer.Node, indent string, verbose bool, rows *[]Row, nm *explainNames) {
	addProps := func(indent string, props []explainProperty) {
		for _, p := range props {
			v, isText := p.value.(string)
			if !isText {
				v = strconv.FormatInt(p.value.(int64), 10)
			}
			*rows = append(*rows, Row{NewStringDatum(indent + p.label + ": " + v)})
		}
	}
	var props []explainProperty
	if scan, ok := n.(*optimizer.ForeignScan); ok {
		props = foreignExplainProperties(scan, verbose, nm)
	} else if t := foreignTargetOf(n); t != nil {
		props = foreignModifyProperties(t, verbose)
	} else if t := treeOf(n); t != nil && t.Expanded {
		op := "Update"
		switch n.(type) {
		case *optimizer.Delete:
			op = "Delete"
		case *optimizer.Merge:
			op = "Merge"
		}
		for _, m := range t.List {
			line := indent
			if m.Foreign != nil {
				line += "Foreign "
			}
			rel := explainRelName(m.Table, verbose)
			if verbose {
				rel = schemaQualify(rel)
			}
			*rows = append(*rows, Row{NewStringDatum(line + op + " on " + scanTargetRef(rel, treeMemberName(m, nm)))})
			if m.Foreign != nil {
				addProps(indent+"  ", foreignModifyProperties(m.Foreign, verbose))
			}
		}
	}
	addProps(indent, props)
}

// modifyTargetRef is the name of a target with its alias.
func modifyTargetRef(rel string, t *optimizer.ModifyTree) string {
	if t == nil {
		return rel
	}
	return scanTargetRef(rel, t.Alias)
}

// treeMemberName is the name of the member's scan.
func treeMemberName(m optimizer.ModifyMember, nm *explainNames) string {
	if name := nm.disambiguatedName(m.Scan); name != "" {
		return name
	}
	if name, ok := explainRelBaseName(m.Scan); ok {
		return name
	}
	return m.Table.Name
}

// EvalForeignExprs evaluates the expressions a wrapper left in its scan, for
// the outer row that is current now.
func EvalForeignExprs(ctx *Context, scan *optimizer.ForeignScan) ([]Datum, error) {
	out := make([]Datum, len(scan.FdwExprs))
	for i, e := range scan.FdwExprs {
		d, err := evalExpr(e, nil, ctx)
		if err != nil {
			return nil, err
		}
		out[i] = d
	}
	return out, nil
}

// FdwSetting implements optimizer.FdwSession.
func (c *Context) FdwSetting(name string) (string, bool) {
	if c.GetSetting == nil {
		return "", false
	}
	return c.GetSetting(name)
}

// FdwUserOID implements optimizer.FdwSession.
func (c *Context) FdwUserOID(checkAsUser uint32, set bool) uint32 {
	im, ok := c.Catalog.(*catalog.InMemory)
	if !ok {
		return catalog.BootstrapSuperuserOID
	}
	if !set {
		return currentRoleOID(im, c)
	}
	return aclOwnerOrBootstrap(checkAsUser)
}

// foreignScanOp is nodeForeignscan.c.
type foreignScanOp struct {
	plan   *optimizer.ForeignScan
	ctx    *Context
	state  ForeignScanState
	ncols  int
	schema optimizer.Schema
	// target is what a scan with an Operation changes.
	target *optimizer.ForeignTarget
	// member is set if that is a member of a changeTree. The scan then does the
	// work when its first row is asked for, and returns none.
	member  *foreignChangeOp
	counted bool // by EXPLAIN ANALYZE
	// areq is set if an Append runs the scan asynchronously.
	areq *AsyncRequest
	// vanished is set for an inheritance child dropped before it was locked.
	vanished bool
	// ended is the last state in the statement endedIn. A subplan and the inner
	// side of a LATERAL join end their scans before they run them again.
	ended   ForeignScanState
	endedIn *Context
	// owner ends the scan, if it is set; Close does not.
	owner *foreignScanOwner

	// borrowRows is set by markScanBorrowChain: whoever reads the scan is done
	// with a row before it asks for the next one.
	borrowRows bool
	slot       MaterializedSlot
}

func newForeignScanOp(p *optimizer.ForeignScan) *foreignScanOp {
	return &foreignScanOp{plan: p, ncols: len(p.Table.Columns), schema: p.Output()}
}

func (o *foreignScanOp) Schema() optimizer.Schema { return o.plan.Output() }

// openForeignRels checks the privileges on the relations of a foreign scan and
// locks them.
func openForeignRels(ctx *Context, plan *optimizer.ForeignScan) error {
	for _, rel := range plan.BaseRels() {
		if !ctx.permsChecked && !rel.SkipPrivilegeCheck && !dmlPrivilegePermittedAs(ctx, rel.Table, "SELECT", selectPrivilegeCheckRole(ctx, rel.PrivilegeCheckRoleSet, rel.PrivilegeCheckRole)) {
			return &ExecError{Code: "42501", Message: fmt.Sprintf("permission denied for foreign table %s", rel.Table.Name)}
		}
	}
	for _, rel := range plan.BaseRels() {
		if err := ctx.acquireScanReadLockTxn(ctx.Catalog.RelFileNode(rel.Table)); err != nil {
			return err
		}
	}
	return nil
}

// BeginForeignScans begins the foreign scans of node, which is to be opened with
// ctx later: ExecutorStart does that when a cursor is declared, and with it the
// remote transactions begin. A scan that is left out here begins when it is
// opened.
func BeginForeignScans(ctx *Context, node optimizer.Node) error {
	scans := optimizer.ForeignScans(node)
	if len(scans) == 0 {
		return nil
	}
	// An error of an earlier scan comes before one of a later scan.
	begun := func() error {
		for _, scan := range scans {
			if err := foreignScanBegun(ctx.begunScans[scan]); err != nil {
				return err
			}
		}
		return nil
	}
	pruned := prunedPartitions(ctx, node)
	for _, scan := range scans {
		routine, ok := scan.Routine.(FdwExecRoutine)
		if !ok || !scan.Planned || scan.Operation != optimizer.ForeignSelect || vanished(ctx, scan) || ctx.begunScans[scan] != nil ||
			slices.ContainsFunc(scan.BaseRels(), func(r *optimizer.ForeignScan) bool { return pruned[r.Table.OID] }) {
			continue
		}
		if err := openForeignRels(ctx, scan); err != nil {
			return cmp.Or(begun(), err)
		}
		state, err := routine.BeginForeignScan(ctx, scan)
		if err != nil {
			return cmp.Or(begun(), err)
		}
		if ctx.begunScans == nil {
			ctx.begunScans = map[*optimizer.ForeignScan]ForeignScanState{}
		}
		ctx.begunScans[scan] = state
	}
	return begun()
}

func foreignScanBegun(state ForeignScanState) error {
	if s, ok := state.(ForeignAsyncScanState); ok {
		return s.Begun()
	}
	return nil
}

// vanished tells whether the child table of scan was dropped after the planning.
func vanished(ctx *Context, scan *optimizer.ForeignScan) bool {
	im, ok := ctx.Catalog.(*catalog.InMemory)
	if !ok || !scan.SkipIfVanished {
		return false
	}
	_, exists := im.LookupTableByOID(scan.Table.OID, catalog.NamespaceDBOid(scan.Table.DBOid))
	return !exists
}

// EndForeignScans ends those scans of BeginForeignScans that nothing has opened.
func (c *Context) EndForeignScans() {
	for _, state := range c.begunScans {
		_ = state.End()
	}
	c.begunScans = nil
}

// Open is ExecInitForeignScan, or ExecReScanForeignScan for an open scan.
func (o *foreignScanOp) Open(ctx *Context) error {
	if o.state != nil {
		if o.ctx == ctx {
			return o.state.ReScan()
		}
		if err := o.end(); err != nil {
			return err
		}
	}
	tbl := o.plan.Table
	if !o.plan.Planned {
		return &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: fmt.Sprintf("scan of foreign table \"%s\" was not planned", tbl.Name)}
	}
	routine, ok := o.plan.Routine.(FdwExecRoutine)
	if !ok {
		return &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: fmt.Sprintf("foreign-data wrapper of \"%s\" cannot scan", tbl.Name)}
	}
	if err := openForeignRels(ctx, o.plan); err != nil {
		return err
	}
	o.ctx = ctx
	if o.vanished = vanished(ctx, o.plan); o.vanished {
		return nil
	}
	if o.owner == nil {
		o.owner = ctx.ownForeignScan(o)
	}
	if o.plan.Operation == optimizer.ForeignSelect {
		state := ctx.begunScans[o.plan]
		if state != nil {
			delete(ctx.begunScans, o.plan)
		} else {
			var err error
			if state, err = routine.BeginForeignScan(ctx, o.plan); err != nil {
				return err
			}
		}
		if s, ok := state.(ForeignScanContinuer); ok && o.ended != nil && o.endedIn == ctx {
			s.Continue(o.ended)
		}
		o.state = state
		if r, ok := state.(RowReusingScan); ok && o.borrowRows {
			r.ReuseRow()
		}
		if o.areq != nil {
			return o.areq.setState(state) // the Append calls Begun
		}
		return foreignScanBegun(state)
	}
	if o.member = ctx.directTargets[o.plan]; o.member != nil {
		o.target = o.member.target
	}
	if o.target == nil {
		return &ExecError{Code: "XX000", Message: "foreign scan changes a table outside of an UPDATE or DELETE"}
	}
	modify, err := foreignModifyRoutine(o.target)
	if err != nil {
		return err
	}
	state, err := modify.BeginDirectModify(ctx, o.plan, o.target)
	if err != nil {
		return err
	}
	o.state = state
	return nil
}

func (o *foreignScanOp) Next() (TupleSlot, error) {
	if o.member == nil {
		return o.next()
	}
	if m := o.member; !m.done {
		m.done, m.child, m.direct = true, directScan{o}, o
		if err := m.runDirect(); err != nil {
			return nil, err
		}
	}
	return nil, EOF
}

// directScan is the scan below the work that foreignScanOp.Next does.
type directScan struct{ *foreignScanOp }

func (o directScan) Next() (TupleSlot, error) { return o.next() }

func (o *foreignScanOp) next() (TupleSlot, error) {
	if o.vanished {
		return nil, EOF
	}
	if o.state == nil {
		return nil, &ExecError{Code: "XX000", Message: "foreign scan is not open"}
	}
	if o.ctx.Ctx != nil {
		if err := o.ctx.Ctx.Err(); err != nil {
			return nil, statementCanceled(err)
		}
	}
	row, tid, err := o.state.Next()
	if err != nil {
		return nil, err
	}
	if len(row) != o.ncols+len(o.plan.RowCopies()) {
		return nil, &ExecError{Code: "XX000", Message: fmt.Sprintf("foreign-data wrapper returned %d columns for \"%s\", which has %d", len(row), o.plan.Table.Name, o.ncols)}
	}
	copies := row[o.ncols:]
	row = row[:o.ncols:o.ncols]
	if o.plan.CtidColumn || o.member != nil {
		row = append(row[:o.ncols:o.ncols], NewStringDatum(fmt.Sprintf("(%d,%d)", tid.Block, tid.Offset)))
	}
	for _, k := range o.plan.Known {
		row[k.Column] = Datum{Kind: KindInt, Int: int64(k.OID)}
	}
	if o.plan.TableoidColumn {
		row = append(row[:len(row):len(row)], Datum{Kind: KindInt, Int: int64(o.plan.Table.OID)})
	}
	if o.plan.Operation == optimizer.ForeignSelect {
		if err := computeVirtual(o.ctx, o.plan.Virtual, row); err != nil {
			return nil, err
		}
	}
	if identified, copied := o.plan.Identified(); identified && o.plan.Operation == optimizer.ForeignSelect {
		row = append(row, rowMarkDatum(tid))
		if copied {
			text, err := foreignRowText(o.ctx, o.plan.Table.Columns, row)
			if err != nil {
				return nil, err
			}
			row = append(row, NewStringDatum(text))
		}
	} else if o.plan.Marked() && !identified {
		if o.plan.Rels == nil {
			text, err := foreignRowText(o.ctx, o.plan.Table.Columns, row)
			if err != nil {
				return nil, err
			}
			copies = Row{NewStringDatum(text)}
		}
		row = append(row, copies...)
	}
	slot := &o.slot
	if !o.borrowRows {
		slot = new(MaterializedSlot)
	}
	*slot = MaterializedSlot{schema: o.schema, row: row}
	if o.plan.NeedCtid {
		slot.ctidBlock, slot.ctidOff, slot.hasCTID = uint32(tid.Block), tid.Offset, true
	}
	return slot, nil
}

// computeVirtual sets virtual generated columns.
func computeVirtual(ctx *Context, cols []optimizer.VirtualColumn, row Row) error {
	for _, c := range cols {
		d, err := evalExpr(c.Expr, row, ctx)
		if err != nil {
			return err
		}
		row[c.Index] = d
	}
	return nil
}

func (o *foreignScanOp) end() error {
	if o.state == nil {
		return nil
	}
	err := o.state.End()
	o.ctx.noteEndError(err)
	o.ended, o.endedIn, o.state = o.state, o.ctx, nil
	if o.areq != nil {
		o.areq.state = nil
	}
	return err
}

func (o *foreignScanOp) Close() error {
	if o.owner != nil {
		return nil
	}
	return o.end()
}

// scansForeignTable reports a foreign scan with at most a filter above it.
func scansForeignTable(n optimizer.Node) bool {
	if f, ok := n.(*optimizer.Filter); ok {
		n = f.Child
	}
	_, ok := n.(*optimizer.ForeignScan)
	return ok
}

// foreignFilterIsTrue reports the filter that planning leaves above a foreign
// scan whose wrapper took every condition.
func foreignFilterIsTrue(f *optimizer.Filter) bool {
	if _, ok := f.Child.(*optimizer.ForeignScan); !ok {
		return false
	}
	b, ok := f.Predicate.(*optimizer.BooleanConst)
	return ok && b.Value
}

// foreignJoinRels are the relations of a foreign join.
func foreignJoinRels(p *optimizer.ForeignScan) []optimizer.Node {
	out := make([]optimizer.Node, len(p.Rels))
	for i, r := range p.Rels {
		out[i] = r
	}
	return out
}

// nameChildren is planChildren for finding the relations below a node.
func nameChildren(n optimizer.Node) []optimizer.Node {
	if fs, ok := n.(*optimizer.ForeignScan); ok {
		return foreignJoinRels(fs)
	}
	return planChildren(n)
}

// NullExtendedDatum is the NULL for a column of a row that an outer join did
// not find.
func NullExtendedDatum() Datum { return nullExtendedDatum }
