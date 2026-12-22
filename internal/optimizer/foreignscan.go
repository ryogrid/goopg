package optimizer

import (
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// ForeignScan reads a foreign table through its wrapper. It is a node of its
// own and not a kind of SeqScan: a pass that does not know it leaves it alone
// instead of reading a heap that does not exist.
//
// The planner makes it at every place where it would make a SeqScan. It is then
// only the relation; the wrapper's plan is added by the join search
// (foreignsearch.go) or, for the shapes that has no part in, by
// planForeignLeaves at the end of planning. Conditions left for goopg to check
// are a leaf-local Filter above the node.
type ForeignScan struct {
	InitPlanCharge
	PlanCost
	searchedTree
	pos    int
	Table  *catalog.Table
	Alias  string
	schema Schema
	Server *catalog.ForeignServer
	// Routine is nil in a plan made for its row type only.
	Routine FdwPlanRoutine
	// RTIndex names the relation while planning (varno). RTID is renumbered at
	// the end, for EXPLAIN.
	RTIndex int
	RTID    int32
	// EstRelRows is the number of rows the node returns.
	EstRelRows int64

	// CtidColumn says that the output has a column ctid after those of the
	// table. NeedCtid without it asks for the row's identity on the slot, which
	// an expression directly above the scan reads.
	CtidColumn bool
	NeedCtid   bool
	// RowMark is the strongest FOR UPDATE/SHARE clause on the table, or zero.
	RowMark LockStrength

	// Same as in SeqScan.
	LockParentOID         uint32
	SkipIfVanished        bool
	InheritParentOID      uint32
	PrivilegeCheckRole    string
	PrivilegeCheckRoleSet bool

	// Set by the wrapper's plan. Needed says which output columns are used;
	// the wrapper returns NULL for the others if it does not fetch them.
	Planned    bool
	Needed     []bool
	FdwExprs   []Expr
	FdwPrivate any

	// need is what the query reads from its FROM list; nil means every column.
	need *foreignNeed
	// member marks a member of an appendrel: the query names its columns
	// through the parent, unless renamed says that an alias list intervenes.
	member, renamed bool
}

func (n *ForeignScan) Pos() int       { return n.pos }
func (n *ForeignScan) Output() Schema { return n.schema }

// newForeignLeaf returns the ForeignScan of tbl. The caller sets what the
// place of the scan in the query decides.
func newForeignLeaf(cat catalog.Catalog, tbl *catalog.Table, pos int, alias string, schema Schema, rtid int32) (*ForeignScan, error) {
	n := &ForeignScan{pos: pos, Table: tbl, Alias: alias, schema: schema, RTID: rtid, RTIndex: int(rtid),
		EstRelRows: foreignRowsGuess(tbl)}
	st := planStateOf(cat)
	if st != nil {
		n.PrivilegeCheckRole, n.PrivilegeCheckRoleSet = st.viewOwner, st.viewOwnerSet
		if alias == "" {
			alias = tbl.Name
		}
		n.RowMark = st.lock.on(alias)
	}
	if st.schemaOnlyPlan() {
		return n, nil
	}
	srv, routine, err := foreignRoutine(cat, tbl)
	if err != nil {
		return nil, err
	}
	if fdwSessionOf(cat) == nil {
		return nil, ErrFdwSessionRequired
	}
	n.Server, n.Routine = srv, routine
	if st != nil {
		st.foreignLeaves = true
	}
	return n, nil
}

// tableLeaf is the leaf for one table of a FROM item: scan, or a ForeignScan
// with scan's identity if the table is foreign.
func tableLeaf(cat catalog.Catalog, scan *SeqScan) (Node, error) {
	if scan.Table.ForeignServerName == "" {
		return scan, nil
	}
	n, err := newForeignLeaf(cat, scan.Table, scan.pos, scan.Alias, scan.schema, scan.RTID)
	if err != nil {
		return nil, err
	}
	n.LockParentOID, n.SkipIfVanished, n.InheritParentOID = scan.LockParentOID, scan.SkipIfVanished, scan.InheritParentOID
	return n, nil
}

// addCtidColumn makes the scan return ctid as its last column.
func (n *ForeignScan) addCtidColumn(sourceIdx int16) {
	n.CtidColumn, n.NeedCtid = true, true
	n.schema = append(n.schema[:len(n.schema):len(n.schema)],
		SchemaColumn{Name: "ctid", Type: catalog.Type{Name: "tid"}, SourceTableIdx: sourceIdx})
}

// HasForeignScan reports whether a plan reads a foreign table anywhere.
func HasForeignScan(root Node) bool {
	found := false
	forEachPlanNodeDeep(root, func(n Node) {
		if _, ok := n.(*ForeignScan); ok {
			found = true
		}
	})
	return found
}

// memberLeaf is tableLeaf for a member of an appendrel. Its output has to match
// the other members', so ctid is not a column but stays with the row.
func memberLeaf(cat catalog.Catalog, scan *SeqScan, rv parser.RangeVar, scope *rtableScope) (Node, error) {
	n, err := tableLeaf(cat, scan)
	if fs, ok := n.(*ForeignScan); ok {
		fs.NeedCtid = scope.foreignCtidWants(rv.Alias, rv.Name)
		fs.member, fs.renamed = true, len(rv.Columns) > 0
		if st := planStateOf(cat); st != nil && len(st.lock.clauses) > 0 {
			name := rv.Alias
			if name == "" {
				name = rv.Name
			}
			fs.RowMark = st.lock.on(name)
		}
	}
	return n, err
}

// setViewOwner makes the owner of view the role that reads the tables of its
// body, until the returned function is called.
func setViewOwner(cat catalog.Catalog, view *catalog.Table) func() {
	st := planStateOf(cat)
	if st == nil {
		return func() {}
	}
	owner, set := st.viewOwner, st.viewOwnerSet
	if view.SecurityInvokerSet && view.SecurityInvoker {
		st.viewOwner, st.viewOwnerSet = "", false
	} else {
		st.viewOwner, st.viewOwnerSet = view.Owner, true
	}
	return func() { st.viewOwner, st.viewOwnerSet = owner, set }
}

// HasForeignCtid reports whether rows under root can carry the identity of a
// row of a foreign table, which must not be taken for one of a local heap.
func HasForeignCtid(root Node) bool {
	found := false
	forEachPlanNodeDeep(root, func(n Node) {
		if fs, ok := n.(*ForeignScan); ok && fs.NeedCtid {
			found = true
		}
	})
	return found
}

// storedColumn is column i of the binding if the binding is a table.
func (b *rangeBinding) storedColumn(i int) *catalog.Column {
	if b.table == nil || b.table.OID == 0 || b.table.View != nil {
		return nil
	}
	return &b.table.Columns[i]
}
