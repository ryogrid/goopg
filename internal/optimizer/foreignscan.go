package optimizer

import (
	"reflect"
	"slices"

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
	// relIndex is that of its relation: a partition has a number of its own.
	relIndex int
	// rtableLen is the length of the query's range table.
	rtableLen int
	// EstRelRows is the number of rows the node returns.
	EstRelRows int64

	// CtidColumn says that the output has a column ctid after those of the
	// table. NeedCtid without it asks for the row's identity on the slot, which
	// an expression directly above the scan reads.
	CtidColumn bool
	NeedCtid   bool
	// MarkCtid asks the server for the ctid too, which nothing reads: the row mark
	// of an inheritance parent has it for all members if one is a local table.
	MarkCtid bool
	// foreignRoot says that the root of its inheritance tree is a foreign table.
	foreignRoot bool
	// localMembers says that the tree also has tables of this server.
	localMembers bool
	// TableoidColumn says that the output has a column tableoid, the last one.
	TableoidColumn bool
	// marker says that tableoid is only read to see whether there is a row, and Known
	// has such columns of a join that has a row of the table in each of its own.
	marker bool
	Known  []KnownColumn
	// RowMark is the strongest FOR UPDATE/SHARE clause on the table, or zero.
	RowMark LockStrength
	// Operation is what the scan does instead of reading if the wrapper runs an
	// UPDATE or DELETE of its table as one remote statement.
	Operation ForeignOp

	// Same as in SeqScan.
	LockParentOID         uint32
	SkipIfVanished        bool
	InheritParentOID      uint32
	PrivilegeCheckRole    uint32
	PrivilegeCheckRoleSet bool
	// SkipPrivilegeCheck is for the target of an UPDATE or DELETE that reads
	// none of its columns.
	SkipPrivilegeCheck bool

	// Set by the wrapper's plan. Needed says which output columns are used;
	// the wrapper returns NULL for the others if it does not fetch them.
	Planned bool
	Needed  []bool
	// InRow are the columns that the wrapper takes from a whole row it fetches
	// for a reference to it. Needed does not have them.
	InRow      []bool
	Above      []bool          // the columns used above the scan and its filter
	Virtual    []VirtualColumn // to compute, of the needed ones
	FdwExprs   []Expr
	FdwPrivate any
	// AsyncCapable says that the wrapper can run the scan asynchronously, and
	// Async that the Append above it does (async_capable of the plan node).
	AsyncCapable bool
	Async        bool

	// Rels are the tables of a join or an upper relation (scanrelid 0). Table
	// then has the output columns only, and relCols says what they show.
	Rels    []*ForeignScan
	relCols []foreignRelCol
	// ctx and path are what the scan was planned from. limited says that the
	// server applies the query's LIMIT too, and grouping is the node whose work it
	// does in an upper relation.
	ctx      *FdwRelContext
	// sized is the base relation as its wrapper sized it.
	sized *FdwRelContext
	path     *Path
	limited  bool
	grouping *Aggregate

	// For EvalPlanQual, of a scan in a statement that locks rows. rowCopies are
	// the relations of a join whose rows the wrapper returns whole, after the
	// output columns, and marked says that the scan's last output columns are
	// copies of rows. recheck are the conditions the server checked.
	rowCopies []*ForeignScan
	marked    bool
	recheck   []Expr
	// localJoin computes the join here (fdw_outerplan). Column i of the scan is
	// its column localCols[i].
	localJoin Node
	localCols []int

	// need is what the query reads from its FROM list; nil means every column.
	need *foreignNeed
	// needKey is the relationKey its columns have in need. The relation can get
	// another number later, when its query is pulled up.
	needKey string
	// outputs is set in a simple subquery until the query around it is known.
	outputs *subqueryOutputs
	// target marks the table that an UPDATE or DELETE changes. Its row mark is
	// for the server and does not make it return whole rows.
	target bool
	// tree is set if it is a member of the target, and ownNeed is what the
	// statement reads of the members before it changes them.
	tree    *ModifyTree
	ownNeed *foreignNeed
	// member marks a member of an appendrel: the query names its columns
	// through the parent, unless renamed says that an alias list intervenes.
	member, renamed bool
	// alone marks the only member that is left of a UNION ALL (isMember).
	alone bool
	// onlyMember says so of a simple member, which is_safe_append_member accepts.
	onlyMember bool
	// parentName is the name of that parent in the query.
	parentName string
	// ownColumns are the columns that the parent does not have: its star does not
	// name them.
	ownColumns []bool
	// barrier keeps the conditions of a query apart from those of the view the
	// scan is in (security_barrier).
	barrier bool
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
		n.PrivilegeCheckRole, n.PrivilegeCheckRoleSet, n.barrier = st.viewOwner, st.viewOwnerSet, st.viewBarrier
		if alias == "" {
			alias = tbl.Name
		}
		n.RowMark = st.lock.on(alias)
	}
	if st.withoutWrappers() {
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

// KnownColumn is an output column of a join that is always OID, and that the remote
// query leaves out.
type KnownColumn struct {
	Column int
	OID    uint32
}

func (n *ForeignScan) addTableoidColumn(sourceIdx int16) {
	n.TableoidColumn = true
	n.schema = append(n.schema[:len(n.schema):len(n.schema)],
		SchemaColumn{Name: "tableoid", Type: catalog.Type{Name: "oid"}, SourceTableIdx: sourceIdx})
}

// HasForeignScan reports whether a plan reads or modifies a foreign table
// anywhere.
func HasForeignScan(root Node) bool {
	found := false
	forEachPlanNodeDeep(root, func(n Node) {
		if _, ok := n.(*ForeignScan); ok || hasForeignTarget(n) {
			found = true
		}
	})
	return found
}

// memberLeaf is tableLeaf for a member of an appendrel. Its output has to match
// the other members', so ctid is not a column but stays with the row.
func memberLeaf(cat catalog.Catalog, scan *SeqScan, parent *catalog.Table, rv parser.RangeVar, scope *rtableScope) (Node, error) {
	n, err := tableLeaf(cat, scan)
	if fs, ok := n.(*ForeignScan); ok {
		fs.NeedCtid = scope.foreignCtidWants(rv.Alias, rv.Name)
		fs.member, fs.renamed = true, len(rv.Columns) > 0
		for _, c := range scan.Table.Columns {
			fs.ownColumns = append(fs.ownColumns, !slices.ContainsFunc(parent.Columns, func(p catalog.Column) bool { return p.Name == c.Name && !p.Dropped }))
		}
		if fs.parentName = rv.Alias; fs.parentName == "" {
			fs.parentName = rv.Name
		}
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
	owner, set, barrier := st.viewOwner, st.viewOwnerSet, st.viewBarrier
	inView := st.inView
	restoreScope := hideStatementScope(cat)
	restoreUsage, restoreWatch := ignoreSchemaUsage(cat), pauseWatch(cat)
	st.inView = true
	st.viewBarrier = barrier || view.SecurityBarrier
	if view.SecurityInvokerSet && view.SecurityInvoker {
		st.viewOwner, st.viewOwnerSet = 0, false
	} else {
		st.viewOwner, st.viewOwnerSet = view.Owner, true
	}
	return func() {
		st.viewOwner, st.viewOwnerSet, st.viewBarrier = owner, set, barrier
		st.inView = inView
		restoreScope()
		restoreUsage()
		restoreWatch()
	}
}

// hideStatementScope hides the CTEs and columns of the statement until the
// returned function is called. The query of a view was parsed alone, and a name
// in it never means one of the statement that uses the view.
func hideStatementScope(cat catalog.Catalog) func() {
	st := planStateOf(cat)
	if st == nil {
		return func() {}
	}
	ctes, parent, analyzerScope, named := st.ctes, st.parent, st.analyzerOuterScope, st.named
	st.ctes, st.parent, st.analyzerOuterScope, st.named = nil, nil, nil, nil
	// Each reference to a view has WITH queries of its own; the parsed query is shared.
	declarations := st.declarations
	st.declarations = nil
	return func() {
		st.ctes, st.parent, st.analyzerOuterScope, st.named = ctes, parent, analyzerScope, named
		st.declarations = declarations
	}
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

// viewAsDerivedItem returns `it` as the subquery the rewriter makes of a view
// reference, if the view can be pulled up. The statement's conditions then reach
// the scans, the partitions and the remote queries of its tables, and a foreign
// scan fetches only the columns that are used.
func viewAsDerivedItem(it parser.FromExpr, cat catalog.Catalog) (parser.FromExpr, *catalog.Table, bool) {
	rv := it.Base
	if cat == nil || !pullupPlainRelation(parser.RangeVar{Name: rv.Name, Subquery: rv.Subquery, TableFunc: rv.TableFunc,
		TableSample: rv.TableSample, Lateral: rv.Lateral, GroupedJoinUnaliased: rv.GroupedJoinUnaliased}) || len(it.Joins) > 0 {
		return it, nil, false
	}
	if rv.Schema == "" && plannedCTEsOf(cat)[rv.Name] != nil {
		return it, nil, false
	}
	view, ok := cat.LookupTable(parser.ObjectName{Schema: rv.Schema, Name: rv.Name})
	// The conditions of a security barrier come first, whatever their cost.
	if !ok || view == nil || view.View == nil || view.IsMatView || view.SecurityBarrier ||
		len(rv.Columns) > len(view.Columns) || planStateOf(cat).schemaOnlyPlan() && circularView(view, cat) {
		return it, nil, false
	}
	cat = ViewCatalog(cat, view)
	if st := planStateOf(cat); st != nil {
		st.prune.queries = true
	}
	known := func(b parser.RangeVar) bool {
		if !pullupPlainRelation(b) || b.Schema == "" && plannedCTEsOf(cat)[b.Name] != nil {
			return false
		}
		t, ok := cat.LookupTable(parser.ObjectName{Schema: b.Schema, Name: b.Name})
		return ok && t != nil && (!t.Virtual || t.View != nil) && t.UnreadableRule == ""
	}
	for _, f := range view.View.FromExprs {
		if !known(f.Base) {
			return it, nil, false
		}
		for _, j := range f.Joins {
			if !known(j.Right) {
				return it, nil, false
			}
		}
	}
	// A subquery would be planned after the owner of the view is forgotten.
	if parserExprHasNode(reflect.ValueOf(view.View.Where), 0, parserNodeIsSelect) {
		return it, nil, false
	}
	out := it
	query := view.View
	if rv.ViewBody != nil {
		query = rv.ViewBody // with conditions that left WHERE
	}
	out.Base = parser.RangeVar{Alias: rv.Alias, Subquery: query}
	if out.Base.Alias == "" {
		out.Base.Alias = view.Name
	}
	for i, c := range view.Columns {
		name := c.Name
		if i < len(rv.Columns) {
			name = rv.Columns[i]
		}
		out.Base.Columns = append(out.Base.Columns, name)
	}
	body, ok := simpleDerivedPullupBody(out, cat)
	if !ok || len(body.Targets) != len(view.Columns) {
		return it, nil, false
	}
	return out, view, true
}
