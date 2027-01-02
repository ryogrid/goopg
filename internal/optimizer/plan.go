// Package planner translates parser.Stmt trees into goopg plan
// nodes. Scope and growth path are documented in
// docs/design/0011-planner.md.
package optimizer

import (
	"slices"
	"strconv"
	"time"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/utils/misc"
)

// Node is implemented by every plan-tree node. Pos is the byte offset
// of the originating SQL token; Output is the row schema this node
// emits to its parent.
type Node interface {
	Pos() int
	Output() Schema
}

// Schema is the ordered set of columns a plan node produces. Each
// column has an output name and a typed source.
type Schema []SchemaColumn

// SchemaColumn is one entry in a plan node's output schema.
//
// SourceTableIdx (M0071-0009) identifies which FROM-clause range
// binding produced this column. The binder assigns 1..N (one per
// base-table FROM-binding within a single planning scope) when
// the column originates from a base-table scan. Zero (the Go
// zero-value) means "unknown / derived" — used for Project
// targets that aren't pure ColumnRef pass-throughs, aggregate
// outputs, computed expressions, and subquery-derived columns.
// Used by `findColumnIndexByNameAndSource` and `predRebind` to
// disambiguate self-joins (e.g. Q21's three lineitem aliases
// l1/l2/l3 sharing `l_suppkey`) when MHJ OID-sorts the schema
// and Name-only disambiguation fails.
type SchemaColumn struct {
	Name           string
	Type           catalog.Type
	SourceTableIdx int16
	// Alias is the name that the query gave the column of a table, if any
	// (FROM t AS x (a, b)); Name stays the table's. For EXPLAIN and messages only.
	Alias string
	// Resjunk marks a column that rides the row for an enclosing operator's
	// use but is not part of the user-visible output — PostgreSQL's resjunk
	// targetlist mark. Today only the rowmark ctid columns injected by
	// wireRowMarkCtidColumns carry it; LockRows strips resjunk positions from
	// its output and whole-row dedup (distinctOp) excludes them from the
	// dedup key. M0143-0009.
	Resjunk bool
	// Domain is set if the column is of a domain or an array of one; Type is the base type.
	Domain catalog.DomainOIDs
	// OrigTable / OrigCol are the target's origin when it is a plain
	// reference to a column of a table, view or other relation: PG's
	// resorigtbl / resorigcol (markTargetListOrigins, parse_target.c), sent in
	// RowDescription and read by libpq's PQftable / PQftablecol. 0 when the
	// column has no such origin. Set on a top-level SELECT's output only.
	// M0149-0001h1a40.
	OrigTable uint32
	OrigCol   int16
	// WireTypeOID overrides the type RowDescription reports when Type is the
	// planner's base representation of a more specific PG type (0 = none):
	//   - a plain reference to a `d[]` column of a domain d is the domain's
	//     array type (Type stays the base array);
	//   - a whole-row reference to a relation is the relation's rowtype
	//     (Type stays record).
	// Set by stampTargetOrigins. M0149-0001h1a41.
	WireTypeOID uint32
}

// Expr is implemented by every planner expression. The planner
// resolves parser.ColumnRef into an indexed reference into the
// child's output, so executor evaluation is a flat slice lookup
// rather than a name-based one.
type Expr interface {
	Pos() int
	exprNode()
}

// IntegerConst — int64 literal.
type IntegerConst struct {
	pos   int
	Value int64
	// Wide types the constant int8 even though Value fits in 32 bits
	// (M0146-0062). make_const types a literal by its value, but a constant
	// FOLDED from int8 arithmetic keeps that type in PG:
	// `3000000000 - 2147483647` is a bigint 852516353. (A negated literal is
	// typed by its value: gram.y's doNegate makes `-2147483648` int4.)
	Wide bool
}

// IntegerConstIsInt8 reports whether an integer constant is typed int8 —
// a value outside int32 (make_const) or a Wide fold result — rather than
// int4.
func IntegerConstIsInt8(c *IntegerConst) bool {
	return c.Wide || c.Value < -2147483648 || c.Value > 2147483647
}

func (e *IntegerConst) Pos() int { return e.pos }
func (*IntegerConst) exprNode()  {}

// TableOidExpr is the per-binding `tableoid` system column for a
// non-partitioned base relation. resolveColumnRefAt synthesises this
// when the binding is bound to a single concrete table whose OID is
// known at plan time (i.e. the `tableoid::regclass` value is a
// constant). Partition-aware unions instead emit a real per-leaf
// `tableoid` column via the per-leaf Project wrapping (see
// planFromTable's partition arm + rangeBinding.tableOidColIdx) so the
// outer `tableoid` reference becomes an ordinary ColumnRef into the
// trailing slot. (M0100-0005y)
type TableOidExpr struct {
	pos      int
	TableOID uint32
	// SourceTableIdx is the relation, as in ColumnRef: 1 is the target of UPDATE
	// and DELETE.
	SourceTableIdx int16
	// OldNew is 1 for old.tableoid of RETURNING, that of a row's partition before it
	// moved, and 2 for new.tableoid. They are NULL if there is no such row.
	OldNew int
	// Level is that of an OuterColumnRef, and 0 for a relation of this query.
	Level int
	// Returned says that it is the changed row's in RETURNING, also in a sublink. Its
	// table is a partition or child of the target, which only the executor knows.
	Returned bool
}

func (e *TableOidExpr) Pos() int { return e.pos }
func (*TableOidExpr) exprNode()  {}

// MergeActionExpr evaluates to the action string ('INSERT','UPDATE','DELETE')
// within a MERGE RETURNING expression. The executor reads ctx.MergeAction.
// M0100-0007.
type MergeActionExpr struct{ pos int }

func (e *MergeActionExpr) Pos() int { return e.pos }
func (*MergeActionExpr) exprNode()  {}

// MergeWholeRowRef evaluates to the composite row value for the old or new
// target row in a MERGE RETURNING clause. Returns a NULL datum when the row
// is absent (old is absent for INSERT; new is absent for DELETE), rather than
// a non-null composite with all-null fields. M0100-0007.
type MergeWholeRowRef struct {
	pos   int
	IsOld bool // true = old (pre-action) row; false = new (post-action) row
	// Columns are those of the row, and star, if set, the order they are shown in.
	Columns []catalog.Column
	star    []int
	// Computed are fields that are not columns of the row: Ordinals has -1-i
	// for the i-th.
	Computed []Expr
}

// Ordinals lists the positions in the row of the composite's fields.
func (e *MergeWholeRowRef) Ordinals() []int {
	if e.star != nil {
		return e.star
	}
	out := make([]int, len(e.Columns))
	for i := range out {
		out[i] = i
	}
	return out
}

// ReturningExpr is an expression of a view's column in the old or new row of
// RETURNING. It is NULL if there is no such row.
type ReturningExpr struct {
	pos   int
	IsOld bool
	Arg   Expr
}

func (e *ReturningExpr) Pos() int { return e.pos }
func (*ReturningExpr) exprNode()  {}

func (e *MergeWholeRowRef) Pos() int { return e.pos }
func (*MergeWholeRowRef) exprNode()  {}

// CTIDExpr is the per-row `ctid` system column for a heap scan.
// The block/offset pair is injected at runtime by seqScanOp via
// MaterializedSlot.hasCTID. M0097-0038.
type CTIDExpr struct {
	pos int
}

func (e *CTIDExpr) Pos() int { return e.pos }
func (*CTIDExpr) exprNode()  {}

// StringConst — string literal.
type StringConst struct {
	pos   int
	Value string
	// BitString: a B'...' / X'...' literal, typed bit (M0149-0001h1a1).
	BitString bool
	// Type is the literal's resolved type. A quoted literal of the query is
	// "unknown" until coercion settles it; the constant text concatenation
	// folds to is "text". The difference decides comparisons: `bpchar_col =
	// 'ab '` compares as bpchar, `bpchar_col = 'ab'||' '` as text. A zero Type
	// means the node's maker recorded none; it is treated as a query literal.
	Type catalog.Type
}

func (e *StringConst) Pos() int { return e.pos }
func (*StringConst) exprNode()  {}

// IsUntyped reports whether e plays PG's unknown-type literal: the other
// operand's type decides how it is read.
func (e *StringConst) IsUntyped() bool {
	return e.Type.Name == "" || e.Type.Name == UnknownTypeName
}

// UnknownTypeName is pg_type's "unknown": the type of a quoted literal, a NULL
// or a parameter that parse analysis has not settled. It is distinct from an
// empty type name, which says that nobody recorded the type.
const UnknownTypeName = "unknown"

func unknownType() catalog.Type { return catalog.Type{Name: UnknownTypeName} }

// NumericConst carries a verbatim NUMERIC / decimal literal (e.g.
// `123.45`, `1e-5`). v0 treats the value as opaque text — the
// executor's NUMERIC codec stores it byte-for-byte. Real
// arithmetic on NUMERIC waits on the type system.
type NumericConst struct {
	pos   int
	Value string
}

func (e *NumericConst) Pos() int { return e.pos }
func (*NumericConst) exprNode()  {}

// TypedStringLit mirrors parser.TypedStringLit. The executor
// parses `Value` per `Type` at evaluation time so callers can
// compare against catalog-typed columns without an explicit
// cast operator.
//
// M0066-0002: `Cached*` fields hold a once-parsed result so
// repeated evaluations of the same literal in a hot loop (e.g.
// Q5's `o_orderdate >= date '1994-01-01'` evaluated per row)
// avoid the `time.Parse` cost — pprof showed `time.parse` at
// 10.5 % cumulative CPU on Q5 SF=1. Each plan tree is owned by
// one query so no cross-query sharing; the operator pipeline
// for a query is single-threaded so no intra-query race. The
// planner leaves these zero; the executor populates on first
// eval.
type TypedStringLit struct {
	pos   int
	Type  string
	Value string

	// Cached parsed values. CacheValid signals which fields are
	// populated (so the zero `time.Time` is distinguishable from
	// an unparsed value).
	CacheValid bool
	CachedTime time.Time
}

func (e *TypedStringLit) Pos() int { return e.pos }
func (*TypedStringLit) exprNode()  {}

// IntervalLit mirrors parser.IntervalLit.
//
// M0066-0002: `Cached*` fields hold the parsed integer count
// from `Value` so per-row evaluation doesn't repeat the
// `strconv.ParseInt` cost (Q5's `interval '1' year` evaluated
// per orders row pre-cache showed evalIntervalLit at ~2 % cum).
type IntervalLit struct {
	pos   int
	Value string
	Unit  string

	// Qualified marks the trailing-qualifier form `interval 'N' <unit>`
	// (an SQL interval typmod field that truncates below its granularity);
	// see internal/executor/expr.go evalIntervalLit / truncIntervalToUnit.
	Qualified bool

	// HasPrec/Prec carry an explicit fractional-seconds precision from a
	// SECOND(p) typmod field; the executor rounds the micros to 10^(6-p) after
	// the range truncation (see evalIntervalLit). unimplemented_feat #5(d-iv).
	HasPrec bool
	Prec    int
	Typmod  int64 // of the qualifier

	// PreComputed marks a multi-field / HH:MM:SS embedded body
	// (`interval '1 day 05:00:00'`, `interval '1 year 2 mons 3 days'`) that
	// the parser already decoded via parser.ParseIntervalBody
	// (unimplemented_feat #5(b)). When set, PreMonths/PreDays/PreMicros hold
	// the final components and Value/Unit/Qualified are unused.
	PreComputed bool
	PreMonths   int32
	PreDays     int32
	PreMicros   int64

	// Cached parsed interval components from `Value`+`Unit`.
	// CacheValid signals populated. Widened from a single int32 count
	// (M0066-0002) to the full months/days/micros triple so fractional
	// magnitudes (`interval '1.5 hours'`) — whose spill into smaller
	// units cannot be represented by one integer count — are also
	// cached (see internal/executor/expr.go evalIntervalLit).
	CacheValid   bool
	CachedMonths int32
	CachedDays   int32
	CachedMicros int64
}

func (e *IntervalLit) Pos() int { return e.pos }
func (*IntervalLit) exprNode()  {}

// ExtractExpr mirrors parser.ExtractExpr. Field is the
// lower-cased calendar component the executor switches on.
type ExtractExpr struct {
	pos    int
	Field  string
	Source Expr
	// SourceTypeName carries the declared type of Source (e.g. "time", "timestamp").
	// The executor uses it to reject fields that are invalid for time-only types. M0097-0004.
	SourceTypeName string
}

func (e *ExtractExpr) Pos() int { return e.pos }
func (*ExtractExpr) exprNode()  {}

// InExpr mirrors parser.InExpr after subquery / value-list
// resolution. Either Plan or List is non-nil. v0 supports the
// uncorrelated form only — the executor evaluates the inner
// once, builds a set, then probes per outer row.
//
// IsNonCorrelated is true when the inner Plan contains zero
// OuterColumnRef nodes; the executor uses a constant cache
// key in that case so the SubPlan executes only once across
// all outer rows. (M0058-0001.)
type InExpr struct {
	pos     int
	Operand Expr
	Negated bool
	// NotEqualAny marks `x != ANY(list)` semantics: true if operand is
	// not equal to at least one element in List (OR of != comparisons).
	// Distinct from Negated which means NOT IN (AND of != comparisons).
	// M0097-0067.
	NotEqualAny bool
	// AnyOp, when non-zero, indicates `left op ANY|SOME|ALL(...)` with the
	// given operator. Used for non-equality ANY/ALL predicates such as
	// `col ~ ANY(ARRAY[...])` or `col < ALL(SELECT ...)`.
	AnyOp parser.OpCode
	// Collation is that of a pattern match, as in BinaryOp.
	Collation string
	// AllOp selects ALL (AND) instead of ANY/SOME (OR) semantics when AnyOp
	// is set. M0122-0004.
	AllOp           bool
	Plan Node // populated when the source is a subquery
	// Subquery is the UNPLANNED parser body `Plan` was built from, when the
	// source is a subquery — see ExistsExpr.Subquery for why it is retained
	// and why nothing reads it yet (M0142-0008a-3i-route-a step 1).
	Subquery *parser.SelectStmt
	List     []Expr
	// Quantified marks the `op ANY|ALL (...)` spelling and SplicedArray its
	// direct `ANY (ARRAY[...])` form, whose elements are in List
	// (parser.InExpr). Both fix how List is typed: an IN list takes the common
	// type of the operand and its items (transformAExprIn), ARRAY[...] that of
	// its elements alone, and any other quantified operand is one array.
	Quantified      bool
	SplicedArray    bool
	IsNonCorrelated bool
	// UnknownEqFalse is subplan->unknownEqFalse (subselect.c
	// build_subplan): the ANY was produced from a two-valued EXISTS, so a
	// probe that cannot match may answer FALSE where a parser-written IN
	// would owe NULL. Set only by the EXISTS→ANY conversions, which fire
	// exclusively for exprs standing in qual positions — where NULL and
	// FALSE filter identically — and which never convert a negated or
	// operand-distinguishing site. It is what lets the row-operand probe
	// answer without PG's partial-match table (M0146-0015c slice 3).
	UnknownEqFalse bool
	// ParParam/Args: PARAM_EXEC lowering (D4.1, subplan_lower.go).
	// Args[i] is evaluated against the current outer row and written to
	// ParamExec slot ParParam[i] before Plan runs; Plan then reads the
	// slots via ExecParamRef instead of walking ctx.OuterRows. Empty =
	// non-correlated, or an unlowered shape still on the stack path.
	ParParam []int
	Args     []Expr
	// cp has the settings of the statement that decide whether the subquery is
	// hashed and, if it is not, whether its rows are kept. nil: the defaults.
	cp *costParams
}

func (e *InExpr) Pos() int { return e.pos }
func (*InExpr) exprNode()  {}

// ExistsExpr mirrors parser.ExistsExpr. The executor opens the
// inner plan, asks for one row, and reports the bool. NOT
// EXISTS is the same path with the result negated.
//
// IsNonCorrelated is true when Plan contains zero
// OuterColumnRef nodes — see InExpr for the cache implication.
type ExistsExpr struct {
	pos     int
	Negated bool
	Plan    Node
	// Subquery is the UNPLANNED parser body this ExistsExpr's `Plan` was
	// built from (M0142-0008a-3i-route-a step 1).
	//
	// `Plan` is produced eagerly, at expression-resolution time, by
	// `planExistsExpr` -> `planSelectWithParent` — a full recursive planner
	// run that happens before the
	// join search (planner.go:1499 vs :1539/:1540). That ordering is the
	// route defect `m0142-0008a-3i-lateral-route-recon.md` names: by the
	// time the unnest turns this sublink into a pinned Semi/Anti join, its
	// RHS is a finished plan carrying its own output `*Project` and
	// sometimes a `*Gather` with a worker count already chosen, so the
	// search downstream sees one opaque leaf where PG sees base relations.
	//
	// PG never plans a body it is about to pull up: `pull_up_sublinks`
	// (prepjointree.c:468) and `pull_up_subqueries` (:1083) run while the
	// body is still an unplanned `Query`, and `SS_process_sublinks`
	// (subselect.c:2026, reached at planner.c:1328) plans only what pull-up
	// refused. Retaining the parse tree here is what makes goopg's
	// equivalent possible at all — the field is the prerequisite, not the
	// fix.
	//
	// Nothing reads it yet: step 1 is deliberately inert (the same posture
	// `pathkeysCountContainedIn` and `costIncrementalSort` landed under).
	// Step 2 discards `Plan` for a body `sublinkBodyIsSimple` accepts and
	// splices its FROM items into the outer join list instead.
	Subquery        *parser.SelectStmt
	IsNonCorrelated bool
	// ParParam/Args: see InExpr — PARAM_EXEC lowering (D4.1).
	ParParam []int
	Args     []Expr
	// OuterRowPad is the FROM-cumulative offset of the leaf a correlated
	// sublink's host conjunct was localized to (M0146-0130). The inner
	// plan's references to this scope keep their FROM-cumulative indices,
	// so the sublink runs against the leaf row shifted right by this many
	// columns: the executor pushes the leaf row padded with OuterRowPad
	// leading NULLs, and PARAM_EXEC lowering subtracts it from the host
	// arguments it builds. 0 everywhere else.
	OuterRowPad int
	draft       bool // Plan was made with FdwEnv.Draft
	waits       bool // a condition of WHERE: planDraftsAgain makes hashed
	// hashed is the other plan of a correlated EXISTS (planHashedExists), and
	// HasHashedForm says that it was a choice: PostgreSQL has numbered both.
	hashed        *InExpr
	HasHashedForm bool
}

func (e *ExistsExpr) Pos() int { return e.pos }
func (*ExistsExpr) exprNode()  {}

// IsNullExpr mirrors parser.IsNullExpr after the operand has been planned.
// Negated=true for IS NOT NULL. Always returns a boolean (never NULL itself).
type IsNullExpr struct {
	pos     int
	Operand Expr
	Negated bool
}

func (e *IsNullExpr) Pos() int { return e.pos }
func (*IsNullExpr) exprNode()  {}

// IsBoolExpr mirrors parser.IsBoolExpr after the operand has been planned.
// IS [NOT] TRUE/FALSE/UNKNOWN. Always returns boolean. M0097-0003.
type IsBoolExpr struct {
	pos       int
	Operand   Expr
	TestTrue  bool
	TestFalse bool
	Negated   bool
}

func (e *IsBoolExpr) Pos() int { return e.pos }
func (*IsBoolExpr) exprNode()  {}

// IsDistinctFromExpr mirrors parser.IsDistinctFromExpr after both operands
// have been planned. Negated=true for IS NOT DISTINCT FROM.
type IsDistinctFromExpr struct {
	pos     int
	Left    Expr
	Right   Expr
	Negated bool
}

func (e *IsDistinctFromExpr) Pos() int { return e.pos }
func (*IsDistinctFromExpr) exprNode()  {}

// SubqueryExpr mirrors parser.SubqueryExpr after the inner
// SELECT has been planned. The executor opens / drains /
// closes Plan once at evaluation time and returns the single
// cell as the expression's value. Multi-row / multi-column
// subqueries trigger a runtime error.
//
// IsNonCorrelated is true when Plan contains zero
// OuterColumnRef nodes — see InExpr for the cache implication.
type SubqueryExpr struct {
	pos             int
	Plan            Node
	IsNonCorrelated bool
	// ParParam/Args: see InExpr — PARAM_EXEC lowering (D4.1).
	ParParam []int
	Args     []Expr
	// ParamInitPlan marks a sublink PG plans as an InitPlan whose params
	// come from an enclosing query level (M0146-0114): the min/max rewrite
	// of a correlated `(select min(c) … where c > outer.x)` builds its
	// `Limit -> Index Only Scan` as such an InitPlan, re-evaluated when the
	// param changes. goopg runs it as a correlated sublink; EXPLAIN labels
	// it `InitPlan N`.
	ParamInitPlan bool
	// OuterRowPad: see ExistsExpr.OuterRowPad (M0146-0130).
	OuterRowPad int
	// RowCompare marks the right operand of `(a, b) OP (SELECT x, y …)`,
	// PG's ROWCOMPARE_SUBLINK (transformAExprOp, parse_expr.c): its one
	// row is compared column by column with the row constructor on the
	// left, so it yields a row, never a scalar value (P0-E16).
	RowCompare bool
	valueLevel
}

// ArraySubqueryExpr represents ARRAY(SELECT ...) — collects all rows of the
// inner plan (must be single-column) into a PostgreSQL text-array. M0097-0127.
type ArraySubqueryExpr struct {
	pos             int
	Plan            Node
	IsNonCorrelated bool
	// ParParam/Args: see InExpr — PARAM_EXEC lowering (D4.1).
	ParParam []int
	Args     []Expr
	valueLevel
}

// CollateExpr wraps an expression with an explicit collation name for
// mismatch detection in WITHIN GROUP ORDER BY validation. M0097-0127.
type CollateExpr struct {
	pos           int
	Operand       Expr
	CollationName string
	Implicit      bool // as in the parse tree
}

func (e *CollateExpr) Pos() int { return e.pos }
func (*CollateExpr) exprNode()  {}

// SortUsing is the key of ORDER BY e USING op, where a user made op. It only
// occurs around a whole sort key and has the value of Operand; that it is an
// expression keeps the order from being taken for the type's own.
type SortUsing struct {
	pos     int
	Operand Expr
	// Op is the operator, Name its name as EXPLAIN shows it, and Family the
	// btree operator family that it belongs to.
	Op     uint32
	Name   string
	Family uint32
	// Greater: it is the family's ">", so the key sorts backwards.
	Greater bool
	// Compare calls the family's comparison function for the columns 0 and 1.
	Compare Expr
	// Equality is the family's "=". OwnEquality: it is not the default one of the type.
	Equality    uint32
	OwnEquality bool
}

func (e *SortUsing) Pos() int { return e.pos }
func (*SortUsing) exprNode()  {}

func (e *SortUsing) withOperand(o Expr) *SortUsing {
	out := *e
	out.Operand = o
	return &out
}

func (e *ArraySubqueryExpr) Pos() int { return e.pos }
func (*ArraySubqueryExpr) exprNode()  {}

func (e *SubqueryExpr) Pos() int { return e.pos }
func (*SubqueryExpr) exprNode()  {}

// MultiAssignSubqRow represents a multi-column sub-SELECT used on the RHS of
// a tuple SET assignment: SET (a, b) = (SELECT x, y FROM …).
// A single MultiAssignSubqRow is shared by all MultiAssignSubqElem expressions
// for the same assignment; the executor evaluates the subquery once per row and
// caches the result tuple in Context.MultiAssignSubqCache keyed by this pointer.
type MultiAssignSubqRow struct {
	pos             int
	Plan            Node
	NCols           int // expected number of output columns
	IsNonCorrelated bool
}

func (e *MultiAssignSubqRow) Pos() int { return e.pos }
func (*MultiAssignSubqRow) exprNode()  {}

// MultiAssignSubqElem extracts one column from a MultiAssignSubqRow result.
type MultiAssignSubqElem struct {
	pos    int
	Row    *MultiAssignSubqRow
	ColIdx int // 0-based index into the subquery result row
}

func (e *MultiAssignSubqElem) Pos() int { return e.pos }
func (*MultiAssignSubqElem) exprNode()  {}

// CaseWhen mirrors parser.CaseWhen with planner-resolved
// expressions in place of parser-AST nodes.
type CaseWhen struct {
	When Expr
	Then Expr
}

// CaseExpr is the planner mirror of parser.CaseExpr. The simple
// form sets Operand and the executor evaluates each When as
// `Operand = When`; the searched form has Operand=nil and treats
// each When as a boolean predicate.
type CaseExpr struct {
	pos     int
	Operand Expr // nil for searched form
	Whens   []CaseWhen
	Else    Expr // nil if absent
	// PlaceHolder marks the value of an output E of a pulled-up subquery above an
	// outer join that can replace it by NULL, a PlaceHolderVar. The one WHEN tells
	// whether the row of the subquery is there; THEN is E.
	PlaceHolder bool
	// Tests marks a CASE x WHEN whose operator = a user made for one of the values.
	// Each When is the whole condition then. In it and in the results a CaseTestExpr
	// is the value of Operand, which is evaluated once.
	Tests bool
	// Second stores that value for the CaseTestExpr that are Second. A CASE within
	// the results of another one can so read the operands of both.
	Second bool
}

func (e *CaseExpr) Pos() int { return e.pos }
func (*CaseExpr) exprNode()  {}

// NullConst — SQL NULL.
type NullConst struct {
	pos int
	// Type is the NULL's resolved type: "unknown" for the query's own NULL, the
	// operator's result type for one a strict operator folded to, and zero when
	// that type could not be determined.
	Type catalog.Type
}

func (e *NullConst) Pos() int { return e.pos }
func (*NullConst) exprNode()  {}

// BooleanConst — TRUE / FALSE.
type BooleanConst struct {
	pos   int
	Value bool
}

func (e *BooleanConst) Pos() int { return e.pos }
func (*BooleanConst) exprNode()  {}

// ColumnRef points at a column in the child operator's output.
// Index is 0-based into the input row.
//
// SourceTableIdx (M0071-0009) carries the source-table identity
// that the binder resolved this reference against, so downstream
// rewrites that rebuild the row layout (MHJ OID-sort, Join key
// rebind) can disambiguate by source when Name alone is
// ambiguous. Zero (the Go zero-value) means "unknown / derived";
// in that case rebind helpers fall back to Name-only resolution.
type ColumnRef struct {
	pos            int
	Index          int
	Name           string // resolved column name (for diagnostics)
	Type           catalog.Type
	SourceTableIdx int16
	// DomainTypeOID is the pg_type OID of the column's declared domain (the
	// domain's array type for a `d[]` column) when the reference names a
	// table column declared over a domain; 0 otherwise. Type stays the base
	// type, which is what every operator and function sees (PG coerces a
	// domain to its base at an operator or function argument), so only
	// callers that report the declared type read this: pg_typeof's fold.
	// M0149-0001h1a41.
	DomainTypeOID uint32
	// DomainElemOID is the domain itself when DomainTypeOID is a domain's
	// array type: the type of one element, `c[1]`. 0 otherwise.
	DomainElemOID uint32
}

func (e *ColumnRef) Pos() int { return e.pos }
func (*ColumnRef) exprNode()  {}

// OuterColumnRef refers to a column in an enclosing query's
// row, set by the executor's outer-row stack before opening a
// correlated subquery. Level is 1-based (1 = immediate parent
// scope) — matches upstream's Var.varlevelsup. Only emitted
// by the planner when a ColumnRef in a subquery resolves up
// the parent chain instead of locally.
//
// SourceTableIdx mirrors `ColumnRef.SourceTableIdx` for the
// outer-scope binding, to disambiguate self-join outer references when
// the Anti-join's residual `l3.l_suppkey <> l1.l_suppkey`
// otherwise falls back to the original (potentially stale) Index.
type OuterColumnRef struct {
	pos            int
	Level          int
	Index          int
	Name           string
	Type           catalog.Type
	SourceTableIdx int16
	// Column is the table column the reference names, or a stand-in for one of a
	// subquery (storedColumn); nil if its collation is not known. A foreign-data wrapper takes the
	// collation of the value from it.
	Column *catalog.Column
	// DomainTypeOID / DomainElemOID as on ColumnRef. M0149-0001h1a41.
	DomainTypeOID uint32
	DomainElemOID uint32
}

func (e *OuterColumnRef) Pos() int { return e.pos }
func (*OuterColumnRef) exprNode()  {}

// ParamRef passes through a bind-parameter placeholder. The executor
// supplies values at execute time.
// IndexNullTest is the kind of a NullTest index qual (IndexScan.LeadingNullTest).
type IndexNullTest uint8

const (
	// IndexNullTestNone: no NullTest index qual.
	IndexNullTestNone IndexNullTest = iota
	// IndexNullTestIsNull: `col IS NULL` (SK_SEARCHNULL).
	IndexNullTestIsNull
	// IndexNullTestIsNotNull: `col IS NOT NULL` (SK_SEARCHNOTNULL).
	IndexNullTestIsNotNull
)

// ExtraIndexNullTest is a further `col IS [NOT] NULL` index qual on the
// column a scan's LeadingNullTest is on, in restriction-list order. PG takes
// every NullTest on the column as an index clause (match_clause_to_indexcol)
// and prints each in Index Cond — `((a IS NULL) AND (a IS NULL))` — leaving
// _bt_preprocess_keys to merge duplicates and to find `IS NULL AND IS NOT
// NULL` contradictory, which makes the scan empty (M0148-0001c3a2).
// AfterBounds places it after the column's range bounds, as
// NullTestAfterBounds does the leading one.
type ExtraIndexNullTest struct {
	Kind        IndexNullTest
	AfterBounds bool
}

// IndexCondItem is one index clause on a scan's range column — its lower
// bound, its upper bound, or the next of its NullTests (LeadingNullTest, then
// ExtraNullTests). IndexCondOrder lists them in restriction-list order, the
// order PG keeps one index column's clauses in (match_clauses_to_index walks
// baserestrictinfo) and prints in Index Cond: `((a < 50) AND (a > 10))`
// (M0148-0001c3a2). Empty means the legacy order: NullTests not after the
// bounds, the lower bound, the upper bound, the rest.
type IndexCondItem uint8

const (
	IndexCondLow IndexCondItem = iota + 1
	IndexCondHigh
	IndexCondNullTest
	// IndexCondExtraBound is the next of the scan's ExtraBounds.
	IndexCondExtraBound
	// IndexCondRowCompare is the scan's RowCompare.
	IndexCondRowCompare
)

// ExtraIndexBound is a further bound on a range scan's column that the
// probe's LowKey/HighKey already implies — PG prints every bound in Index
// Cond (`((unique1 < 3) AND (unique1 < '-1'::bigint))`) and
// _bt_preprocess_keys keeps the tightest (M0148-0001c3a6 (i)). Display only.
type ExtraIndexBound struct {
	Op  parser.OpCode
	Key Expr
}

// NullTestsContradict reports whether a scan's NullTest index quals ask for
// both a NULL and a non-NULL key on their column — the qual
// _bt_preprocess_keys proves unsatisfiable, so the probe matches nothing.
func NullTestsContradict(lead IndexNullTest, extras []ExtraIndexNullTest) bool {
	for _, x := range extras {
		if x.Kind != lead {
			return true
		}
	}
	return false
}

type ParamRef struct {
	pos    int
	Number int
	// Type is the parameter's declared type (PREPARE's list, the Parse
	// message's OIDs, a SQL function's argument), else "unknown".
	Type catalog.Type
}

func (e *ParamRef) Pos() int { return e.pos }
func (*ParamRef) exprNode()  {}

// ExecParamRef reads a PARAM_EXEC-style parameter slot
// (Context.ParamExec[ID]) filled by an enclosing SubPlan eval site just
// before the inner plan runs. It is the plan-internal correlation
// parameter of D4.1 (design bundle correlated-subquery-planning), the
// analog of upstream's PARAM_EXEC Params produced by
// SS_replace_correlation_vars — and deliberately a separate node from
// ParamRef, which is the PARAM_EXTERN client bind-parameter side of the
// same paramkind split PG makes.
//
// IDs come from one flat per-statement slot space (subplan_lower.go), so
// nesting levels cannot collide and evaluation is position-independent:
// unlike OuterColumnRef there is no lexical-scope stack walk.
type ExecParamRef struct {
	pos  int
	ID   int
	Type catalog.Type
}

func (e *ExecParamRef) Pos() int { return e.pos }
func (*ExecParamRef) exprNode()  {}

// BinaryOp — Left Op Right.
//
// M0073-0003: Op is now parser.OpCode (int8 enum), was
// string. Mirror of parser.BinaryOp's field type.
// ResultType is non-empty for arithmetic with typed result (e.g., "int2").
// M0097-0003.
type BinaryOp struct {
	pos        int
	Op         parser.OpCode
	Left       Expr
	Right      Expr
	ResultType string // non-empty for arithmetic with typed result (e.g., "int2")
	// Nested marks an AND / OR the planner built after PG's flattening, as
	// group_similar_or_args builds a sub-OR of similar arms (indxpath.c):
	// it stays ONE argument of the enclosing same-kind clause, so EXPLAIN
	// prints `((a = 1) OR ((b = 3) OR (b = 7)))` (M0148-0001c3a2).
	Nested bool
	// NoMerge and NoHash are set for a user-defined "=" that is not
	// mergejoinable or not hashjoinable (joinableEqualities).
	NoMerge, NoHash bool
	// Collation is the input collation of a pattern match (inputCollation), "" for
	// the default one.
	Collation string
	Concat    ConcatFunction // of a `||`
	of        *patternQual // the match with a pattern that this follows from
	// counted: the histogram of the column is not in the order of the operator.
	counted bool
}

// LikeEscapePattern is the optimizer-side mirror of parser.LikeEscapePattern.
// It appears ONLY as the Right operand of a BinaryOp{Op: OpLike/OpNotLike/
// OpILike/OpNotILike} when the source had a LIKE...ESCAPE clause; the
// executor evaluates Pattern and Escape and rewrites the pattern into
// PostgreSQL's standard backslash-escape convention before the normal LIKE
// match runs (PG oracle: postgres/src/backend/utils/adt/like_match.c:392-486
// do_like_escape). M0134-0070.
type LikeEscapePattern struct {
	pos     int
	Pattern Expr
	Escape  Expr
}

func (e *LikeEscapePattern) Pos() int { return e.pos }
func (*LikeEscapePattern) exprNode()  {}

func (e *BinaryOp) Pos() int { return e.pos }
func (*BinaryOp) exprNode()  {}

// CastExpr preserves the cast target type for type inference and runtime coercion.
// v0's planner previously discarded cast targets (no-op); CastExpr retains the
// TargetType so exprType() can return the declared type and the executor can
// coerce values at runtime (e.g., string→bool, string→int2 with range check).
// M0097-0003.
type CastExpr struct {
	pos        int
	Operand    Expr
	TargetType string // normalized lowercase type name (e.g., "int2", "bool")
	SourceType string // operand's declared type — used by executor to pick rounding mode. M0097-0003.
	Typmod     int64  // optional precision/scale modifier (e.g., 4 for ::timetz(4)); 0 means no typmod.
	// Explicit marks a cast written in the query (`x::t`, `CAST(x AS t)`),
	// as opposed to one the planner inserted (set-operation column
	// coercion, index-key alignment). EXPLAIN shows only explicit casts
	// (ruleutils' COERCE_EXPLICIT_CAST) — M0146-0005cw.
	Explicit bool
	// Assigned is the column that the value is assigned to, else nil. The cast
	// takes the length and the precision from it, and refuses a longer string.
	Assigned *catalog.Column
	// Elem converts one element of an array, which is a CaseTestExpr in it, where a
	// user's cast does that (ArrayCoerceExpr).
	Elem Expr
	// Compared marks a cast of an operand to the type in which it is compared.
	// A date or timestamp beyond the range of that type is no error then, but
	// infinitely late or early (timestamp2timestamptz_opt_overflow).
	Compared bool
	// Subtracted marks a date or timestamp cast for `-` (subtractedAs), which EXPLAIN shows.
	Subtracted bool
	// DomainBase is goopg's name of the base type when TargetType is a domain, else
	// ""; DomainTypmod is the domain's typtypmod (-1 for none). A function over the
	// cast consumes the base type, as getBaseType makes func_select_candidate see
	// it: `length('a'::d)` for a domain over char(3) is bpcharlen. M0149-0001h1a47.
	DomainBase   string
	DomainTypmod int32
}

// CaseTestExpr stands for the element that CastExpr.Elem converts, or for the operand of
// a CaseExpr with Tests.
type CaseTestExpr struct {
	Type catalog.Type
	// TypeOID is the type where Type does not tell it, a domain, else 0.
	TypeOID uint32
	Second  bool
}

func (*CaseTestExpr) Pos() int  { return 0 }
func (*CaseTestExpr) exprNode() {}

func (e *CastExpr) withOperand(operand Expr) *CastExpr {
	out := *e
	out.Operand = operand
	return &out
}

func (e *CastExpr) Pos() int { return e.pos }
func (*CastExpr) exprNode()  {}

// NewCastExpr is a cast that the executor makes itself.
func NewCastExpr(pos int, operand Expr, targetType string, explicit bool) *CastExpr {
	return &CastExpr{pos: pos, Operand: operand, TargetType: targetType, Explicit: explicit}
}

// NewCastExprFromParser builds the resolved CastExpr for a parser-level cast
// whose operand has already been lowered by a caller OUTSIDE this package —
// today PL/pgSQL expression lowering in executor/plpgsql_runtime.go, which
// cannot reach exprType/encodeTypmod. review/260831-2 ES-7: that lowerer used
// to return the bare operand for `*parser.CastExpr`, silently DROPPING every
// cast written inside a PL/pgSQL expression (`i::text`, `n::numeric`), so the
// expression evaluated at the operand's own type.
// The types of cat give the fields of a row constructor theirs.
func NewCastExprFromParser(cat catalog.Catalog, x *parser.CastExpr, operand Expr) (Expr, error) {
	typeName := x.Type.Name
	c := &CastExpr{
		pos:        x.Pos(),
		Operand:    operand,
		TargetType: typeName,
		SourceType: exprType(operand).Name,
		Typmod:     encodeTypmod(typeName, x.Typmods),
		Explicit:   !x.Assignment,
	}
	if cat != nil && c.Explicit && !HasUserCasts(cat) {
		if err := builtinCastError(cat, c); err != nil {
			return nil, err
		}
	}
	return castRecord(cat, c)
}

// RowExpr is a resolved row constructor `(a, b, c)`. At evaluation time it
// produces a text composite representation `(v1,v2,...,vN)`. Used for
// whole-row variable refs and row-constructor IN comparisons. M0097-0020.
type RowExpr struct {
	pos   int
	Elems []Expr
	Types []catalog.Type
	// NotNullElem marks a whole-row reference to a relation (M0146-0047):
	// 1 + the index of an element that reads one of the relation's NOT NULL
	// columns, 0 when there is none, -1 for a row that is never NULL. A NULL there can
	// only come from an outer join's null extension, where PG's whole-row Var is NULL itself
	// rather than a composite of NULL fields — `count(b)` over a LEFT
	// JOIN's unmatched rows counts none of them. A real row whose fields are
	// all NULL keeps its non-NULL composite, so the witness is a NOT NULL
	// column, never "every field is NULL". An element position rather than
	// a separate expression, so rewriters that remap the elements keep it
	// valid by copying the field.
	NotNullElem int
	// RowTypeOID is the relation's composite rowtype (pg_class.reltype) when
	// the row is a whole-row reference to a relation — PG's whole-row Var
	// has vartype reltype, so pg_typeof(t) is the relation's type, not
	// record. 0 for a row constructor. M0149-0001h1a36.
	RowTypeOID uint32
	// Constructor marks `(a, b)` and ROW(a, b): two of them compare column by
	// column, and NULL is unknown (make_row_comparison_op). Any other row is
	// one value, compared with record_eq, where NULLs are equal.
	Constructor bool
	// ImplicitCast marks a constructor that is cast to its type only as a field of
	// another row; EXPLAIN does not show that cast.
	ImplicitCast bool
	// Aliases are the names of the elements of a whole-row reference to a table
	// whose columns the query named.
	Aliases []string
	// FieldNames are the names of the fields of a whole-row reference, for jsonRow.
	FieldNames []string
	// RowTypeName names that type (rowTypeName).
	RowTypeName string
	// Pulled marks the row of a subquery or view that was pulled up, or of a join
	// with an alias: it is not that of the relation that its columns come from.
	Pulled bool
}

// RowConstructor returns e if it is a row constructor `(a, b)`.
func RowConstructor(e Expr) (*RowExpr, bool) {
	r, ok := e.(*RowExpr)
	return r, ok && r.Constructor
}

func (e *RowExpr) Pos() int { return e.pos }
func (*RowExpr) exprNode()  {}

// UnaryOp — Op Operand.
//
// M0073-0003: Op is parser.OpCode (int8 enum), was string.
type UnaryOp struct {
	pos     int
	Op      parser.OpCode
	Operand Expr
}

func (e *UnaryOp) Pos() int { return e.pos }
func (*UnaryOp) exprNode()  {}

// FuncCall — identified by its planner-resolved name. Argument
// expressions live under Args; v0 doesn't yet resolve overloads.
type FuncCall struct {
	pos        int
	Name       string
	Args       []Expr
	Star       bool
	// Distinct marks a renderer-synthesised DISTINCT aggregate call
	// (R66 Arm Distinct: `count(DISTINCT x)` expanded from an
	// AggregateCall). Never set by the planner; the executor's FuncCall
	// evaluation ignores it, and synthesised objects never reach the
	// executor — they are built inside the EXPLAIN renderer and handed
	// only to formatExprQual.
	Distinct   bool
	Variadic   bool   // true when args were expanded from VARIADIC array syntax
	ReturnType string // return type for user-defined functions; empty for unknown
	// ReturnArgs is the type modifier of a field (FieldSelectFuncName).
	ReturnArgs []int64
	// Operator is the SQL operator symbol when the call implements one
	// (moneyArithCall rewrites `m * 2` to cash_mul_int4): the target-list
	// column is then "?column?" and EXPLAIN renders the infix form, as PG's
	// OpExpr would. Empty for an ordinary function call. M0149-0001k1.
	Operator string
	// Op is set when Operator was made by CREATE OPERATOR.
	Op *OperatorCall
	// Math is the overload of a mathematical function (resolveMathCall).
	Math *MathFunction
	// ResultType is the declared type of a built-in function for which exprType has no
	// rule. ReturnType marks a user's function.
	ResultType string
	// SQLName is the function's SQL name when Name is the resolved variant
	// of an overloaded builtin (bit_length(bit) → bitlength): the column
	// label and EXPLAIN print it, as PG prints proname. M0149-0001h1a1.
	SQLName string
	// ArgWidth is the resolved overload width for width-sensitive builtins
	// such as to_hex; empty means default int4.
	ArgWidth string
	// RoutineOID is the function of the user that parse analysis chose; 0 for
	// what the executor dispatches by name. ResultOID is its result type, and
	// Types its types in this call if it is polymorphic.
	RoutineOID uint32
	ResultOID  uint32
	// Volatile is the provolatile of that function, 0 if it returns a set.
	Volatile byte
	Types      *RoutineTypes
	// Record are the fields of the record that a function with OUT parameters returns.
	Record *catalog.RecordFields
	// Cost is the procost of the function of the user.
	Cost float64
	// Recursive says that the call is in the inlined body of the same function.
	Recursive bool
	// Identity marks nextval for an identity column, a NextValueExpr.
	Identity bool
	// Cast is set for the call of a cast's function (funcformat).
	Cast *CastForm
	// Collation is the input collation of a function that maps case or matches a
	// regular expression, "" for the default one.
	Collation string
}

// CastForm is how a cast that calls a function is written.
type CastForm struct {
	TargetType string
	Explicit   bool // else it is not shown
}

// withArgs returns the same call of other arguments.
func (x *FuncCall) withArgs(args []Expr) *FuncCall {
	out := *x
	out.Args = args
	return &out
}

func (e *FuncCall) Pos() int { return e.pos }
func (*FuncCall) exprNode()  {}

// SeqScan — full heap scan of a single relation.
// TableSampleSpec is the planner-side form of a TABLESAMPLE clause: the
// parser's RangeTableSample with its argument expressions RESOLVED against the
// scan's scope, so the executor can evaluate them with the ordinary evalExpr
// rather than reaching back into the parser AST. M0134-0175.
//
// Method is NOT validated here. Upstream validates it in the parser
// (parse_tablesample_method, parse_clause.c:929) and goopg validates it in the
// executor; either way the message is 42704 "tablesample method X does not
// exist" rather than a syntax error, which is what the oracle's caret under
// the method name requires.
type TableSampleSpec struct {
	pos        int // the method name's offset, for the error caret
	Method     string
	Args       []Expr
	Repeatable Expr
}

// Pos returns the method name's byte offset — the position upstream stamps
// (gram.y:14001 `n->location = @2`) and the one the oracle's caret points at.
func (t *TableSampleSpec) Pos() int { return t.pos }

// rewrite returns t with f applied to its expressions.
func (t *TableSampleSpec) rewrite(f func(Expr) (Expr, error)) (*TableSampleSpec, error) {
	if t == nil {
		return nil, nil
	}
	out := *t
	out.Args = make([]Expr, len(t.Args))
	var err error
	for i, e := range t.Args {
		if out.Args[i], err = f(e); err != nil {
			return nil, err
		}
	}
	if t.Repeatable != nil {
		out.Repeatable, err = f(t.Repeatable)
	}
	return &out, err
}

type SeqScan struct {
	// M0146-0005dr: this node's query-level initPlan cost.
	InitPlanCharge

	// PlanCost carries the search's cost for this node (plancost.go).
	PlanCost
	// searchedTree: a one-relation search root is a bare scan (searchedtree.go).
	searchedTree
	pos    int
	Table  *catalog.Table
	Alias  string // FROM-clause alias; empty when not specified
	schema Schema
	// TableSample carries the FROM item's TABLESAMPLE clause (M0134-0175),
	// nil for an ordinary scan. Upstream builds a distinct SampleScan plan
	// node (nodeSamplescan.c) whose only structural difference from SeqScan
	// is the sampler callback pair; goopg keeps one scan node and switches on
	// this field, so every existing SeqScan consumer (cost, EXPLAIN naming,
	// parallel-scan claiming) keeps working unchanged. EXPLAIN renders
	// "Sample Scan on t" instead of "Seq Scan on t" when it is set.
	TableSample *TableSampleSpec
	// CurrentOf is Update.CurrentOf, for EXPLAIN: the scan reads one row.
	CurrentOf string
	// EstRelRows is the relation-size fallback's row estimate for Table,
	// stamped once at plan-build time and 0 when it did not apply (the
	// relation is ANALYZEd, or no live block count was available).
	// EstimateRows reads it only when
	// TableStats.RowCount is absent.
	//
	// Stamped rather than computed on demand for two reasons. It mirrors
	// PostgreSQL, which resolves relation size ONCE in get_relation_info and
	// stores it in RelOptInfo.pages/.tuples rather than re-reading the smgr
	// per cost call. And EstimateRows takes only a Node — it is called from
	// the executor's EXPLAIN as well as from the planner — so there is no
	// catalog in scope at the point of use, and threading one through a
	// package-level variable would leak between concurrently planning
	// sessions the way planParent already can.
	//
	// Consequence worth knowing: a cached plan carries the block count that
	// was live when it was planned. PostgreSQL has the same exposure and
	// answers it with plan invalidation, which goopg does not have yet — see
	// the deferral ledger row for M0125-0003.
	EstRelRows int64
	// SmallDim is the small-dimension property of Table, derived from its size
	// by `smallDimensionTag` and stamped here at plan-build time for the same
	// reason EstRelRows is (see above: the consumers take a Node and have no
	// catalog in scope). Before M0125-0043 this was a name lookup living on
	// `catalog.Table.SmallDimension`; see
	// docs/design/0125-0043-smalldimension-name-tag-extinction.md.
	SmallDim bool
	// UniqueKeys is Table's uniqueness evidence: the column-name list of every
	// UNIQUE index on the relation, stamped at plan-build time by
	// `uniqueKeyColumnSets` (joinkeyproof.go).
	//
	// It exists for the same reason EstRelRows and SmallDim do, and the reason
	// is sharper here. `estimateJoin` is the only place goopg can reproduce
	// `get_foreign_key_join_selectivity` (costsize.c:5651) on the legacy
	// planner, and it takes a bare `Node` — no catalog — because EXPLAIN in
	// the executor calls it too. The index LIST is the one piece of the
	// evidence that is not already reachable from the node: raw tuple counts
	// come from `Table.Stats.RowCount` and declared FKs from
	// `Table.ForeignKeys`, but a table's indexes live only in the catalog, and
	// resolving them there per estimate call would additionally reintroduce
	// the dbOid hazard (a bare `InMemory` answers for `DefaultDBOid` whatever
	// database is active, so a uniqueness proof could fire off another
	// database's index — cost-model/14 §2). Stamping through the planner's own
	// `cat`, once, at the site that already stamps SmallDim, settles both.
	//
	// Same cached-plan exposure as EstRelRows: a plan carries the index set
	// that was live when it was planned. M0127-P5.6-f.
	UniqueKeys [][]string
	// exprKeys are the expressions that are keys of its indexes (exprkeystats.go).
	exprKeys []exprKey
	// LockParentOID, when non-zero, is the OID of a partitioned parent that was
	// expanded into this leaf scan. Scanning a partitioned table THROUGH the
	// parent takes AccessShare on the parent relation too (PostgreSQL locks the
	// whole hierarchy from the queried root), so a concurrent AccessExclusive
	// holder on the parent (e.g. DROP of a partition pending detach, which grabs
	// the parent lock) blocks the scan. Zero for a leaf scanned directly.
	// M0118-0008 (detach-partition-concurrently-3).
	LockParentOID uint32
	// SkipIfVanished is set on a SeqScan produced by expanding an inheritance
	// parent into its children. Such a child is identified at plan time but
	// locked only when the scan opens; if a concurrent transaction committed a
	// DROP of that child while this scan waited on its lock, the child relation
	// is gone and must be skipped (zero rows) rather than erroring — mirroring
	// PostgreSQL's try_table_open → NULL during inheritance expansion. A
	// directly-scanned relation never sets this (a plain SELECT on a dropped
	// table still errors "does not exist"). M0118-0008 (alter-table-4 perm 3:
	// `DROP TABLE c1` concurrent with `SELECT SUM(a) FROM p`).
	SkipIfVanished bool
	// InheritParentOID, when non-zero, is the OID of the inheritance parent this
	// child scan was expanded from. After the scan acquires the child's lock
	// (i.e. once any concurrent ALTER on the child has committed), the child's
	// column types are re-validated against the parent's — a column whose type no
	// longer matches the parent's raises "attribute %s of relation %s does not
	// match parent's type", mirroring PostgreSQL's make_inh_translation_list
	// (optimizer/util/appendinfo.c). Set together with SkipIfVanished on every
	// inheritance-child scan. M0118-0008 (alter-table-4 perm 4: concurrent
	// `ALTER TABLE c1 ALTER COLUMN a TYPE float`).
	InheritParentOID uint32
	// RTID is the statement-unique range-table identity (A-01(ii)):
	// this scan's FROM-clause entry allocation from the statement's
	// rtableScope, stamped in planScanRangeVar (each partition /
	// inheritance fan-out leaf consumes its own — F7). 0 means "no
	// identity" (a scan built outside a threaded planning path) and
	// keeps today's rendering. Only explain_names.go
	// will read this field (a later cut); value, cost, and executor
	// paths never do.
	RTID int32
	// PrivilegeCheckRole / PrivilegeCheckRoleSet override which role's SELECT
	// grant the executor checks against Table: set by tagViewOwnerScans when
	// this scan sits inside an inlined, non-security_invoker view (PostgreSQL
	// runs a view's underlying-table reads as the view owner, not the
	// querying role). Unset (PrivilegeCheckRoleSet == false) means "use the
	// querying session's own role", the direct-table-scan default. M0122-0008
	// (view-owner privilege gap).
	PrivilegeCheckRole    uint32
	PrivilegeCheckRoleSet bool
	// Parallel mirrors PostgreSQL's Plan.parallel_aware: true when this scan
	// was chosen as the worker-read driving scan under a Gather/GatherMerge
	// (PG sets it in create_seqscan_path, pathnode.c:996, gated on
	// parallel_workers > 0). Stamped once, at Gather-construction time, by
	// parallel.go's stampParallelScan — NOT inferred at render time (see
	// that function's comment for why). Only affects the "Parallel " EXPLAIN
	// text prefix (operators_explain.go describePlan).
	Parallel bool
}

func (n *SeqScan) Pos() int       { return n.pos }
func (n *SeqScan) Output() Schema { return n.schema }

// SeqScanWithSchemaForTest builds a SeqScan whose Output() is the given
// schema, for tests in other packages that need a node of known width (the
// executor's EXPLAIN placement tests, M0146-0005aj).
func SeqScanWithSchemaForTest(t *catalog.Table, schema Schema) *SeqScan {
	return &SeqScan{Table: t, schema: schema}
}

// WithSchemaForTest stamps n's output schema, for executor-package tests
// that need a probe's output columns to carry source ids.
func (n *IndexScan) WithSchemaForTest(schema Schema) *IndexScan {
	n.schema = schema
	return n
}

// IndexScan probes a single-column B-tree index with an equality key
// or a range of keys.
//
// Equality scan (col = key): Key is non-nil; LowKey and HighKey are nil.
// Range scan (lo ≤ col ≤ hi): Key is nil; LowKey and/or HighKey are set.
//   - LowKey non-nil means inclusive lower bound (col >= LowKey).
//   - HighKey non-nil means inclusive upper bound (col <= HighKey).
//   - Either bound may be nil for an open-ended range.
type IndexScan struct {
	// M0146-0005dr: this node's query-level initPlan cost.
	InitPlanCharge

	// LockParentOID is as in SeqScan.
	LockParentOID uint32

	// PlanCost carries the search's cost for this node (plancost.go).
	PlanCost
	// searchedTree: see *SeqScan above (searchedtree.go).
	searchedTree
	pos   int
	Table *catalog.Table
	Alias string // FROM-clause alias; empty when not specified. M0062-0002
	// preserves the alias when an `IndexScan` is substituted for a
	// `SeqScan` (e.g. by `mhj_input_rewrite`); without it,
	// `buildBindingsPosMap` cannot disambiguate self-joins like Q8's
	// `nation n1, nation n2` after one side flips to IndexScan.
	Index *catalog.Index
	Key   Expr   // non-nil for single-column equality scan (LowKey==HighKey implied)
	Keys  []Expr // M0054-0006-followup-Q9-composite: multi-column equality probe.
	// Keys[i] binds Index.Columns[i] in declared order. When non-empty, takes
	// priority over Key. len(Keys) == len(Index.Columns) means a full equality
	// probe (no suffix padding); a shorter prefix is rejected by the planner
	// to keep the executor probe path purely equality-shaped.
	// SkipPrefix, when non-zero, re-bases Keys: Keys[i] binds
	// Index.Columns[SkipPrefix+i], and the first SkipPrefix key columns are
	// NOT bound by any clause. The executor then runs PG18's btree skip-scan
	// (M0146-0005v, the `_bt_skiparray` mechanism of nbtpreprocesskeys.c):
	// it enumerates the distinct values the index stores in the skipped
	// prefix and performs one bounded descent per value, so a qual on a
	// non-leading column can drive the index rather than filter after it.
	// Legal only with Keys set — equality skips are the whole scope of the
	// slice; combining it with Key/SAOPKeys/LowKey/HighKey/RangePrefix is a
	// planner bug the executor reports rather than interprets. 0 keeps the
	// positional binding every existing caller relies on.
	SkipPrefix int
	// SAOPKeys holds one probe expression per element of a ScalarArrayOp
	// (`col = ANY (consts)`, i.e. `col IN (consts)`) over the index's LEADING
	// column — PG's `match_saopclause_to_indexcol` shape
	// (postgres/src/backend/optimizer/path/indxpath.c:3136): useOr-only
	// (ANY, never ALL/NOT IN), bare index column on the left, all-constant
	// array on the right, equality in the index opfamily. The executor
	// performs one point descent per element and unions the tids
	// (B-14/P2-09a). Exactly one probe shape is ever set on a node
	// (Key, Keys, LowKey/HighKey, or SAOPKeys); the executor checks SAOPKeys
	// first. With RangePrefix set the array binds Columns[len(RangePrefix)]
	// behind that equality prefix, and LowKey/HighKey (if any) bound the
	// column after the array (M0148-0001c3a4 (b)/(c)); the elements descend
	// sorted and de-duplicated in index order. A node carrying SAOPKeys is never promoted to IndexOnlyScan
	// (tryPromoteIndexOnlyScan declines: the IOS operator has no
	// multi-descent). DML of a target without a ModifyTree reads the
	// table with the qual that indexScanPredicate rebuilds.
	SAOPKeys []Expr
	// SAOPOp is the array's operator: OpUnknown for `= ANY`, or an
	// inequality (`col < ANY (…)`) — one range up to the extreme element
	// (_bt_find_extreme_element, M0148-0001c3a4 (a)); LowKey/HighKey are
	// then unset.
	SAOPOp parser.OpCode
	// SAOPColQuals are further constant quals on the array's own column
	// (M0148-0001c3a4 (i)), which _bt_preprocess_keys merges into the array:
	// another `= ANY` keeps the intersection, a bound keeps the elements it
	// admits.
	SAOPColQuals []SAOPColQual
	// SAOPTail are the conditions on the columns behind the array's, one for each
	// column, up to the one of LowKey and HighKey.
	SAOPTail []SAOPTailKey
	// TrailingSAOP mirrors IndexOnlyScan.TrailingSAOP (M0148-0001c3a4 (i)):
	// an `= ANY` array on the second index column behind a leading-column
	// range (LowKey/HighKey), checked against each entry's key before its
	// heap fetch.
	TrailingSAOP *TrailingSAOP

	LowKey  Expr // inclusive lower bound for range scan; nil = no lower bound
	HighKey Expr // inclusive upper bound for range scan; nil = no upper bound
	// RangePrefix, when non-empty, is an EQUALITY prefix for index columns
	// [0, len(RangePrefix)) and moves LowKey/HighKey onto column
	// len(RangePrefix) — PG's `a = 1 AND b > 5` probe on `(a, b)`
	// (build_index_paths binds a range behind an equality prefix). Set
	// together with LowKey and/or HighKey, or with SAOPKeys (the array then
	// binds column len(RangePrefix), M0148-0001c3a4 (b)); never with
	// Key/Keys. A consumer that reinterprets LowKey/HighKey or SAOPKeys as
	// leading-column quals must refuse a node with it set.
	RangePrefix []Expr
	// LowOp / HighOp preserve the ORIGINAL comparison operator in its canonical
	// col-op-key form (see tryRangeIndexScan / flipRangeOp) for the low/high
	// bound. The zero value (OpUnknown) means INCLUSIVE — the historical
	// behavior, and what every caller that does not set the fields gets.
	// OpGt on LowOp / OpLt on HighOp make the executor stop at an EXCLUSIVE
	// bound (M0134-0001 S4 class 8) so the redundant Filter can be dropped.
	LowOp  parser.OpCode
	HighOp parser.OpCode
	// LeadingNullTest is a `col IS [NOT] NULL` index qual on the range column
	// — the leading key column, or Columns[len(RangePrefix)] behind an
	// equality prefix (M0148-0001c3a) — PG's match_clause_to_indexcol takes a NullTest
	// as an index clause when the AM has amsearchnulls (btree), and
	// _bt_preprocess_keys turns it into an SK_SEARCHNULL / SK_SEARCHNOTNULL
	// scan key that bounds the descent at the column's NULL group. It
	// combines with LowKey/HighKey on the same column (`x IS NOT NULL AND
	// x < 5`) and RangePrefix, never with Key/Keys/SAOPKeys/SkipPrefix.
	LeadingNullTest IndexNullTest
	// NullTestAfterBounds: the NullTest followed the range bounds in the
	// relation's restriction list, so `Index Cond` prints it after them
	// (PG lists one column's index clauses in baserestrictinfo order).
	NullTestAfterBounds bool
	// ExtraNullTests are the column's further NullTest index quals
	// (ExtraIndexNullTest, M0148-0001c3a2).
	ExtraNullTests []ExtraIndexNullTest
	// ExtraBounds are the range column's further bounds, implied by
	// LowKey/HighKey and printed in Index Cond (ExtraIndexBound).
	ExtraBounds []ExtraIndexBound
	// RowCompare is a row comparison over the index's leading columns
	// (M0148-0001c3a12): LowKey (RowCompareLow) or HighKey holds its lossy
	// bound on the leading column, the scan checks the comparison on each
	// entry, and Index Cond prints it whole.
	RowCompare    *BinaryOp
	RowCompareLow bool
	// IndexCondOrder is the range column's clauses in restriction-list
	// order (IndexCondItem).
	IndexCondOrder []IndexCondItem
	// Backward walks the index from its high end down — PG's
	// BackwardScanDirection IndexScan (`Index Scan Backward`), the rows in
	// the reverse of the index order (M0148-0001c3a3). The probe's bounds
	// are the forward scan's; nbtree.ReverseScanCursor walks them right to
	// left. Never set together with SAOPKeys or SkipPrefix, nor on a
	// parallel-aware scan (not yet supported; the executor refuses them).
	Backward bool
	// Cond is a residual filter evaluated per HEAP TUPLE the probe returns —
	// PostgreSQL's `Filter:` line on an Index Scan node, which sits alongside
	// `Index Cond:` rather than in a separate node. Its ColumnRefs are in the
	// scan's OWN output coordinates (leaf-local), the same space
	// `IndexOnlyScan.Cond` uses. Nil means no residual filtering.
	//
	// It exists so a relation's local quals have somewhere to live INSIDE the
	// node when the scan is a `NestedLoopIndexJoin.Inner` — that field is typed
	// `*IndexScan` and cannot carry the `*Filter` wrappers the quals otherwise
	// sit in, which is what used to make `addParameterizedIndexPaths` decline
	// every filtered leaf (`scanLeafIsBare`). The alternative it replaces is the
	// D6.3b Q9 blowup: hoisting the quals onto the join residual re-evaluates,
	// once per probed PAIR, a clause the path was costed as applying once per
	// inner row. Here it is applied once per index match, which is the costed
	// semantics.
	//
	// Only the NLI arm sets it. On a plain (unparameterised) index path the
	// leaf's `*Filter` wrappers are rebuilt above the scan by `scanLeafFor`'s
	// rewrapper as before, and Cond stays nil — one predicate evaluated in one
	// place either way, never both.
	Cond Expr
	// Parallel mirrors PostgreSQL's Plan.parallel_aware — see SeqScan's field
	// of the same name. Stamped once by parallel.go's stampParallelScan,
	// never inferred at render time. When set, each worker's scan collects
	// only the TIDs from the index LEAF BLOCKS it claims from the shared
	// parallelIndexScanState (C-19c, the plain-scan sibling of
	// IndexOnlyScan.Parallel / M0134-0189), so the union over workers is the
	// whole scan exactly once.
	Parallel bool
	schema   Schema
	// PrivilegeCheckRole / PrivilegeCheckRoleSet — see SeqScan's field of the
	// same name. M0122-0008 (view-owner privilege gap).
	PrivilegeCheckRole    uint32
	PrivilegeCheckRoleSet bool
	// SmallDim — see SeqScan's field of the same name (M0125-0043). An
	// IndexScan substituted for a SeqScan by a later pass copies it from the
	// scan it replaces, so promoting a leaf to an index probe never changes
	// the relation's small-dimension answer.
	SmallDim bool
	// UniqueKeys — see SeqScan's field of the same name (M0127-P5.6-f).
	// Copied, like SmallDim, by every pass that substitutes an IndexScan for
	// a SeqScan: the relation's uniqueness evidence is a property of the
	// relation, not of how this plan chose to read it.
	UniqueKeys [][]string
	// exprKeys are the expressions that are keys of its indexes (exprkeystats.go).
	exprKeys []exprKey
	// RTID is the statement-unique range-table identity (A-01(ii) cut 1).
	// Field exists for the §4 minimal set; stamping of IndexScan nodes is
	// a later cut, so this stays 0 (today's rendering) throughout cut 1.
	// Only explain_names.go will read it; value, cost, and executor
	// paths never do.
	RTID int32
	// OrderRelied marks a scan whose index order delivers the statement's
	// ORDER BY (markIndexOrderRelied, M0146-0034). Planning-only: the
	// parallel post-pass reads it to merge workers' streams (Gather Merge)
	// instead of interleaving them.
	OrderRelied bool
}

func (n *IndexScan) Pos() int       { return n.pos }
func (n *IndexScan) Output() Schema { return n.schema }

// NestedLoopIndexJoin (M0054-0006) joins Outer (any plan node) with
// Inner (an `*IndexScan`) by re-probing the index for each outer row.
// The inner's `Key` / `LowKey` / `HighKey` `Expr` may reference outer-
// row columns via `*ColumnRef` whose `Index` is offset by the outer
// schema width — the executor binds the outer row before each
// `Rescan` so `evalExpr` resolves correctly. Predicate carries any
// non-equi residual conjuncts that the IndexScan probe alone does
// not enforce.
//
// Supported `JoinType` set is INNER and LEFT. For LEFT, when the
// inner probe yields no rows, the operator emits `outer ++
// nullRow(innerWidth)` to preserve outer rows.
type NestedLoopIndexJoin struct {
	// M0146-0005dr: this node's query-level initPlan cost.
	InitPlanCharge

	// PlanCost carries the search's cost for this node (plancost.go).
	PlanCost
	// searchedTree: the parameterised arm of createNestLoopPlan (searchedtree.go).
	searchedTree
	joinOrder joinOrder // noteJoinOrder
	pos       int
	Type      JoinType
	Outer     Node
	// Inner is the parameterised probe this join re-executes per outer row.
	//
	// Typed `Node` rather than `*IndexScan` so an `*IndexOnlyScan` can sit here
	// too — PG's Q13/Q16/Q22 all put one on the inner side, and for a SEMI or
	// ANTI join it is provably safe to narrow because the join's schema is the
	// OUTER's alone (see the schema construction in nl_index_join.go: "the inner
	// side is consumed only for matching, never projected").
	//
	// The set of concrete types is CLOSED and is enumerated by
	// `nliInnerProbe` — everything that needs the probe's index or keys goes
	// through it rather than type-asserting locally, so adding a third inner
	// kind is one edit and not a hunt.
	Inner     Node
	Predicate Expr // residual filter applied per joined row
	schema    Schema

	// InnerMemo, when non-nil, interposes a Memoize cache between the
	// join driver and the inner index probe (bundle phase S7 / D5.1).
	// Its Child field ALIASES the same *IndexScan as Inner, so every
	// pass that rewrites Inner in place (remaps, re-resolution) keeps
	// working unmodified; the Memoize node exists for EXPLAIN fidelity
	// and executor construction. Nil = no cache (the common case; the
	// insertion gate requires ANALYZE stats, which are in-memory and
	// restart-lost).
	InnerMemo *Memoize
	// InnerUnique is that of a Join.
	InnerUnique bool
	NoMatch     bool  // that of a Join
	marks       []int // as those of a Join
	constJoins  []constJoin
}

// nliInnerProbe reads the probe fields shared by every legal
// `NestedLoopIndexJoin.Inner`. ok=false means the node is not a probe shape at
// all, which every caller treats as "decline", never as an error.
//
// This exists so the Inner field can be widened without scattering type
// assertions: the switch below is the ONE place that enumerates which node
// kinds may be an inner.
func nliInnerProbe(n Node) (idx *catalog.Index, key Expr, keys []Expr, ok bool) {
	switch x := n.(type) {
	case *IndexScan:
		return x.Index, x.Key, x.Keys, true
	case *IndexOnlyScan:
		return x.Index, x.Key, x.Keys, true
	case *BitmapHeapScan:
		// A keyed bitmap probe is a legal NLI inner: `bitmapHeapScanOp`
		// implements the full `nliInner` interface (BindOuter forwards to the
		// producer, Rescan drops the stale TID set). The probe keys live one
		// node down, on the single `*BitmapIndexScan` producer — an And/Or
		// tree carries several probes and is not a single-key inner, so it
		// stays illegal. Without this arm, `clonePlanReplacingOuter`'s NLI
		// guard declined any subplan whose probe planned as a bitmap and the
		// scalar silently stayed a per-row SubPlan (M0134-0186; TPC-H q02's
		// decorrelation, 588 calls at ~150k rows each).
		if bis, ok := x.Outer.(*BitmapIndexScan); ok {
			return bis.Index, bis.Key, bis.Keys, true
		}
	}
	return nil, nil, nil, false
}

func (n *NestedLoopIndexJoin) Pos() int       { return n.pos }
func (n *NestedLoopIndexJoin) Output() Schema { return n.schema }

// Memoize is a parameterized result cache on the inner side of a
// NestedLoopIndexJoin (bundle phase S7; PG oracle:
// postgres/src/backend/executor/nodeMemoize.c, inserted where
// get_memoize_path fires in optimizer/path/joinpath.c). It caches the
// inner index probe's result rows keyed by the probe parameter values,
// serving repeats without re-scanning.
//
// KeyExprs are the probe-key expressions (they reference OUTER columns
// and are evaluated against the bound outer slot — the same expressions
// the aliased Child probe — an *IndexScan or, since M0146-0005bq, an
// *IndexOnlyScan — consumes as Key/Keys). SingleRow marks
// the inner side of an InnerUnique join (entries complete after the first row, PG's
// `singlerow`). EstEntries is the planner's cache-population estimate
// for initial sizing (cost_memoize_rescan analog); the executor clamps
// by the runtime memory budget.
type Memoize struct {
	// M0146-0005dr: this node's query-level initPlan cost.
	InitPlanCharge

	// PlanCost carries the search's cost for this node (plancost.go).
	PlanCost
	pos        int
	Child      Node
	KeyExprs   []Expr
	SingleRow  bool
	EstEntries int64
	// Binary asks for keys that are the same and not only equal, because the child
	// may tell equal values apart. Only a Memoize below a lateral join has it, whose
	// keys are OuterColumnRefs of level 1.
	Binary bool
}

func (n *Memoize) Pos() int       { return n.pos }
func (n *Memoize) Output() Schema { return n.Child.Output() }

// Materialize is PG's `Material` node (createplan.c's make_material feeding
// nodeMaterial.c): a transparent single-child wrapper that buffers the
// child's output on first pull and replays it on every rescan. It is emitted
// only by createPlan's PathMaterial arm — the path PG's match_unsorted_outer
// files beside the bare inner (joinpath.c:1890-1901) when the cheapest inner
// does not already materialize its output (execAmi.c's
// ExecMaterializesOutput) and enable_material is on.
//
// Like PG's, the node carries no state of its own: same rows, same width,
// same pathkeys as its child — its only content is "rescanning me is cheap".
// The executor half is `materializeOp` (operators_material.go), which the
// nested-loop driver reaches for only when this node is present.
type Materialize struct {
	// M0146-0005dr: this node's query-level initPlan cost.
	InitPlanCharge

	// PlanCost carries the search's cost for this node (plancost.go).
	PlanCost
	pos   int
	Child Node
	// mergeJoinInner marks create_mergejoin_plan's make_material (planned
	// from a mergeJoinMaterial path): its child was planned under the join's
	// flags, so stripTrivialSubqueryScans keeps the join's physical-tlist
	// regime below it. A MaterialPath's create_material_plan adds
	// CP_SMALL_TLIST instead (createplan.c:1650).
	mergeJoinInner bool
}

func (n *Materialize) Pos() int       { return n.pos }
func (n *Materialize) Output() Schema { return n.Child.Output() }

// SAOPColQual is one further qual on a ScalarArrayOp probe's column: a
// comparison `col Op Key`, or (Array set) `col = ANY (Array)`. Keys and
// elements are planner constants only (restrictionKeyUsable over
// isConstExpr), so expression walkers need not visit them. BeforeArray
// prints it ahead of the probe's own array in Index Cond (restriction-list
// order).
type SAOPColQual struct {
	Op          parser.OpCode
	Key         Expr
	Array       []Expr
	BeforeArray bool
	// ArrayText is a cross-type array literal as EXPLAIN prints its Const
	// (`'{33,44}'::bigint[]` on an int4 column, M0148-0001c3a6 (i)); Array
	// then holds only the elements inside the column type's range, the
	// ones the scan can probe. "" for the column's own type.
	ArrayText string
}

// TrailingSAOP is IndexOnlyScan.TrailingSAOP: the array's elements and the
// further quals on its column (SAOPColQual). Elements and keys are planner
// constants only, so expression walkers need not visit them.
type TrailingSAOP struct {
	Elems    []Expr
	ColQuals []SAOPColQual
}

// IndexOnlyScan is a covered index scan (M0046-0004): all projected columns
// come from the B-tree index key, so no heap fetch is needed when the
// visibility map reports ALL_VISIBLE for the target page.
//
// The output schema contains ONLY the projected covered columns (a subset
// of the full table schema). When the VM bit is not set for a page the
// executor falls back to a regular heap fetch.
type IndexOnlyScan struct {
	// M0146-0005dr: this node's query-level initPlan cost.
	InitPlanCharge

	// LockParentOID is as in SeqScan.
	LockParentOID uint32

	// PlanCost carries the search's cost for this node (plancost.go).
	PlanCost
	// searchedTree: a one-relation search root is a bare scan, and an
	// index-only one needs no boundary Project when it covers the whole
	// output (M0145-0029 slice 3; searchedtree.go).
	searchedTree
	pos   int
	Table *catalog.Table
	// Alias is the FROM-clause alias; empty when not specified. Mirrors
	// IndexScan.Alias (M0062-0002): every IndexScan→IOS promotion site
	// carries it so EXPLAIN prints `Index Only Scan on customer c2`
	// instead of the bare catalog name. The two min/max-agg synthesis
	// sites leave it empty — they build a fresh inner scan with no alias
	// in scope, where the bare relation name is the truthful rendering.
	Alias string
	Index *catalog.Index
	Key   Expr
	// Keys mirrors IndexScan.Keys: a full multi-column equality probe
	// (one Expr per Index.Columns entry, in declared order). When set,
	// takes priority over Key. Carries the M0054-0006 composite probe
	// across IOS promotion so multi-column equality stays index-only.
	// LowKey, HighKey and LeadingNullTest are on the column behind Keys, as
	// IndexScan has them behind RangePrefix.
	Keys []Expr
	// SAOPKeys mirrors IndexScan.SAOPKeys: a ScalarArrayOp probe on the
	// LEADING column, one element per descent, with LowKey/HighKey (if set)
	// bounding the second column (M0148-0001c3a4 (h)). Never set with
	// Key/Keys/SkipPrefix. The elements descend sorted and de-duplicated
	// (saopWindows, shared with indexScanOp).
	SAOPKeys []Expr
	// SAOPOp / SAOPColQuals mirror IndexScan's fields of the same names.
	SAOPOp       parser.OpCode
	SAOPColQuals []SAOPColQual
	// SAOPTail is as in IndexScan.
	SAOPTail []SAOPTailKey
	// TrailingSAOP is an `= ANY` array on the index's second column behind
	// a leading-column range (LowKey/HighKey), M0148-0001c3a4 (i): PG's
	// `((thousand < 2) AND (tenthous = ANY (…)))`. The range scan checks
	// each entry against it before any heap fetch, as nbtree applies a
	// non-leading array key; the output stays in index order. Its column is
	// always one of Covered.
	TrailingSAOP *TrailingSAOP

	LowKey  Expr
	HighKey Expr
	// LowOp / HighOp mirror IndexScan's fields of the same name: the bound's
	// strictness. `OpGt` (low) / `OpLt` (high) make that end of the range
	// EXCLUSIVE; the zero value `OpUnknown` — what every producer other than
	// the IndexScan promotion leaves — means inclusive, which is the only
	// shape those producers build. Before M0134-0001's class-8 gap was closed
	// the executor could not express exclusivity at all, so the promotion
	// refused strict-bound scans outright.
	LowOp   parser.OpCode
	HighOp  parser.OpCode
	// Covered is the slice of catalog.Column entries that the output schema
	// contains (a subset of Index.Columns, in projection order).
	// SkipPrefix is IndexScan.SkipPrefix for the index-only probe
	// (M0146-0005bt): Keys[i] binds Index.Columns[SkipPrefix+i] and the
	// first SkipPrefix key columns are enumerated by the executor.
	SkipPrefix int
	Covered []catalog.Column
	// Unread says that nothing reads the column of Covered, as with count(*): the scan
	// returns NULL for it.
	Unread bool
	// LeadingNullTest / NullTestAfterBounds mirror IndexScan's fields of
	// the same name (M0148-0001c3a): a `col IS [NOT] NULL` index qual on the
	// leading key column, executed as SK_SEARCHNULL / SK_SEARCHNOTNULL bounds.
	LeadingNullTest     IndexNullTest
	NullTestAfterBounds bool
	ExtraNullTests      []ExtraIndexNullTest
	ExtraBounds         []ExtraIndexBound
	RowCompare          *BinaryOp
	RowCompareLow       bool
	IndexCondOrder      []IndexCondItem
	// Cond is an additional filter evaluated per index row (S6 min/max
	// rewrite: the `col IS NOT NULL` qual). IndexOnlyScan's primary probe
	// (Key/Keys/LowKey/HighKey) is equality/range-shaped; this general
	// expression cannot be pushed into the btree probe, so the executor
	// applies it as a residual predicate. When nil, no extra filtering.
	Cond Expr
	// Backward emits the materialised rows in reverse (S6 max rewrite: PG's
	// `Index Only Scan Backward` over an ASC index delivers DESC NULLS FIRST).
	Backward bool
	// Parallel mirrors PostgreSQL's Plan.parallel_aware — see SeqScan's field
	// of the same name. Stamped once by parallel.go's stampParallelScan, never
	// inferred at render time. When set, each worker's scan processes only the
	// index LEAF BLOCKS it claims from the shared parallelIndexScanState
	// (M0134-0189), so the union over workers is the whole scan exactly once.
	Parallel bool
	schema   Schema
	// PrivilegeCheckRole / PrivilegeCheckRoleSet — see SeqScan's field of the
	// same name. M0122-0008 (view-owner privilege gap).
	PrivilegeCheckRole    uint32
	PrivilegeCheckRoleSet bool
	// RTID is the statement-unique range-table identity (A-01(ii) cut 1).
	// Field exists for the §4 minimal set; stamping of IndexOnlyScan
	// nodes is a later cut, so this stays 0 (today's rendering)
	// throughout cut 1. Only explain_names.go will read it; value,
	// cost, and executor paths never do.
	RTID int32
	// OrderRelied marks a scan whose index order delivers the statement's
	// ORDER BY (markIndexOrderRelied, M0146-0034). Planning-only: the
	// parallel post-pass reads it to merge workers' streams (Gather Merge)
	// instead of interleaving them.
	OrderRelied bool
}

func (n *IndexOnlyScan) Pos() int       { return n.pos }
func (n *IndexOnlyScan) Output() Schema { return n.schema }

// JoinType is the physical join shape emitted by the planner.
type JoinType int

const (
	JoinTypeInner JoinType = iota
	JoinTypeLeft
	JoinTypeRight
	JoinTypeFull
	JoinTypeCross
	// JoinTypeSemi emits each left (probe) row exactly once if it
	// has at least one match on the right (build). Output schema is
	// the left side only. Produced by EXISTS-unnesting (M0061-0001).
	JoinTypeSemi
	// JoinTypeAnti emits each left (probe) row exactly once if it
	// has NO match on the right (build). Output schema is the left
	// side only. Produced by NOT-EXISTS-unnesting (M0061-0001).
	JoinTypeAnti
	// JoinTypeRightSemi is PG 18's JOIN_RIGHT_SEMI: a semi join with
	// its sides swapped for hashing — the semi join's PRESERVED rows
	// are the RIGHT (build, hashed) input, and each is emitted exactly
	// once, on its first match against a left (probe) row. Output
	// schema is the right side only. Hash join only, as upstream
	// (nodeHashjoin.c; M0146-0005dj).
	JoinTypeRightSemi
	// JoinTypeRightAnti is PG's JOIN_RIGHT_ANTI: each right (build)
	// row with NO match among the left (probe) rows is emitted once,
	// by the post-probe sweep of the hash table. Output schema is the
	// right side only. Hash join only (M0146-0005dj).
	JoinTypeRightAnti
)

// IsRightSemiAnti reports whether t emits only the right (build) side.
func (t JoinType) IsRightSemiAnti() bool {
	return t == JoinTypeRightSemi || t == JoinTypeRightAnti
}

// leftOutputWidth is the number of columns of the left side in the output of j.
func (j *Join) leftOutputWidth() int {
	if j.Left == nil || j.Type.IsRightSemiAnti() {
		return 0
	}
	return len(j.Left.Output())
}

// JoinAlgo is the physical algorithm the executor uses for a Join.
// v0 has three: nested-loop (the universal fallback), hash join
// (used for INNER/LEFT equality joins with disjoint-side keys),
// and merge join (used for RIGHT/FULL equality joins with
// disjoint-side keys).
type JoinAlgo int

const (
	JoinAlgoNestedLoop JoinAlgo = iota
	JoinAlgoHash
	JoinAlgoMerge
)

// MergeKeyOrder is the order in which a merge join compares one of its keys.
type MergeKeyOrder struct{ Desc, NullsFirst bool }

// Join combines two child relations with an optional predicate.
// Predicate is nil for CROSS JOIN and NATURAL/USING joins with no
// shared columns.
//
// When Algo == JoinAlgoHash or JoinAlgoMerge, LeftKey and
// RightKey carry the equality operands (`LeftKey = RightKey` is
// exactly Predicate). Hash join builds a hash table on one input
// and probes from the other. The default build side is the right
// input (matches the executor's historical convention); the
// planner sets BuildLeft=true when EstimateRows says the left
// side is smaller — building on the smaller relation cuts both
// memory and hash-table population time. Since M0127-P4.2 the
// executor fills EITHER side (07 §3), so BuildLeft is no longer
// INNER-only: RIGHT sets it deliberately (build the non-preserved
// left, probe the preserved right), and an outer join's
// preservation follows from Type plus BuildLeft rather than from
// the build side alone. Semi/Anti remain build-right by contract.
// Merge join sorts both sides on their keys and merges the two
// ordered streams.
type Join struct {
	// M0146-0005dr: this node's query-level initPlan cost.
	InitPlanCharge

	// PlanCost carries the search's cost for this node (plancost.go).
	PlanCost
	// searchedTree: the usual search root — every join arm but the
	// parameterised nested loop emits one (searchedtree.go).
	searchedTree
	pos       int
	Type      JoinType
	Algo      JoinAlgo
	Left      Node
	Right     Node
	Predicate Expr
	// InnerUnique is Join.inner_unique: at most one row of the inner side
	// satisfies Predicate for an outer row, so the executor reads no further
	// after the first.
	InnerUnique bool
	// NoMatch makes an anti join of a LEFT or RIGHT join: it returns only the rows
	// without a match, with NULLs for the other side. That is an outer join under
	// IS NULL (reduceOuterJoins), whose nullable side can be read above, where
	// JoinTypeAnti returns the outer side alone.
	NoMatch bool

	// ParallelAware is PG's `Plan.parallel_aware` for this node: the join
	// participates in parallelism itself rather than merely sitting under a
	// Gather. It exists so EXPLAIN can print PG's "Parallel " prefix
	// (explain.c:1630, a generic per-node rule goopg already applies to
	// SeqScan) — goopg really does build the hash cooperatively
	// (executor/parallel_hash_build.go), so the label states a fact.
	//
	// The EXECUTOR does not read this field: it derives parallel behaviour by
	// walking the built tree (`HasShareableHashJoin`, `attachParallelScan`).
	// That is why the field can be added without touching execution, and why
	// `assertParallelAwareJoinIsRunnable` must keep firing — it remains the
	// only boundary check between the planner's claim and the executor's own
	// predicate. R7 (plan-parity-fix-take2).
	ParallelAware bool
	LeftKey   Expr // populated when Algo == JoinAlgoHash
	RightKey  Expr
	// HashKeys holds EVERY usable equi-pair of this join, not just the
	// one (LeftKey, RightKey) the executor currently hashes on — PG's
	// `hashclauses` / `mergeclauses` list. HashKeys[0] IS
	// (LeftKey, RightKey), by pointer. Populated for JoinAlgoHash and
	// JoinAlgoMerge by fillJoinHashKeys, a single late pass at the tail
	// of Plan() (see join_hash_keys.go for why it is derived once at the
	// end rather than maintained at the nine construction sites). Empty
	// means "no list available" and every consumer must fall back to the
	// single pair. M0127-P2.1; design leftdeep-joins/05 §5.
	HashKeys  []JoinKeyPair
	// MergeKeyCount is the length of the merge path's mergeclauses list
	// (M0146-0005be), 0 when unknown. A merge path uses only the clauses its
	// inputs' ordering serves (find_mergeclauses_for_outer_pathkeys, and the
	// truncation search), leaving the other equalities in joinqual; the
	// predicate lists the merge pairs first, so fillJoinHashKeys keeps this
	// prefix and the rest stay residual — `Join Filter:` as in PG.
	MergeKeyCount int
	// MergeKeyOrders is the order of the merge keys (HashKeys[:MergeKeyCount]); nil
	// is all ascending, nulls last. PG's mergeReversals and mergeNullsFirst.
	MergeKeyOrders []MergeKeyOrder
	// InputsSorted says that a merge join gets both inputs in the order of its keys, so
	// it need not read them to the end before the first row.
	InputsSorted bool
	BuildLeft bool // hash join: build on left input instead of right
	// ParallelHash marks PG's `parallel_hash = true` hash join
	// (try_partial_hashjoin_path, joinpath.c:1290-1297): the build side is a
	// PARTIAL path, every participant under the Gather builds its share into
	// one shared table behind a build-completion barrier, and EXPLAIN renders
	// `Parallel Hash Join` / `Parallel Hash`. Legal only on a Gather's partial
	// path, for join types whose build side needs no after-probe sweep (INNER,
	// SEMI, ANTI, LEFT built on the right). The leader prebuild never builds
	// such a join (HasShareableHashJoin skips it). M0146-0002; design
	// docs/design/0100-0149/m0146-0002-parallel-hash-partial-inner.md.
	ParallelHash bool
	// Lateral marks the right child as referencing the left
	// child's columns through a FROM-clause LATERAL SRF (M0103-0008).
	// The executor must drive the right per-outer-row, binding the
	// left row as the lateral outer slot (BindLateralOuter contract)
	// instead of materialising both sides up front.
	Lateral bool
	// NullAware marks a JoinTypeAnti built from unnesting a
	// non-correlated `x NOT IN (subquery)` (M0122-0011). Plain Anti
	// join semantics (used for NOT EXISTS) keep a probe row whenever
	// no hash match is found, including when the probe key is NULL —
	// correct for NOT EXISTS, but not for NOT IN's three-valued
	// semantics: a NULL anywhere in the subquery's output poisons
	// the whole predicate to NULL/false for every outer row unless
	// the subquery is empty, and a NULL outer value never matches
	// (excluded) unless the subquery is empty. The executor's
	// nextLazy/openLazyHashJoin special-case this flag instead of
	// reusing the NOT-EXISTS-shaped default.
	NullAware bool
	// joinOrder is the order of the inputs in the FROM list (noteJoinOrder).
	joinOrder joinOrder
	// AvgVarBytes is the average total variable-width payload of a build-side
	// row, fed from the build relation's RelOptInfo.AvgVarBytes. Zero means
	// "unknown" (no ANALYZE stats, or a fixed-width relation) and the geometry
	// falls back to sizing by column count alone — which is what the hardcoded
	// zero did before M0128-P3.1.
	AvgVarBytes float64
	// OuterRows / InnerRows are the join search's row-count estimates for the
	// two sides, threaded from the paths' Rows (which are the post-qual
	// RelOptInfo.Rows values the planner costed). Zero means the plan was not
	// built through the PG-shaped search (legacy path), and geometry falls back
	// to EstimateRows on the child node.
	//
	// M0128-P3.2: buildGeometry reads these instead of calling EstimateRows
	// on the build-side child node, because EstimateRows dispatches to
	// seqScanRows — which ignores on-scan quals — while the search's
	// RelOptInfo.Rows has baserestrictinfo selectivity already applied (§3.23).
	OuterRows float64
	InnerRows float64
	// SJInfo is the placeholder SpecialJoinInfo of a SEMI or ANTI join that the
	// outer-join reduction made (demotedAntiSJInfo); nil for other joins.
	SJInfo *SpecialJoinInfo
	// marks are the junk columns of the inner side that a semi join returns
	// behind the outer row, by their position there (EvalPlanQual).
	marks  []int
	schema Schema
	// constJoins are for EXPLAIN.
	constJoins []constJoin
}

func (n *Join) Pos() int { return n.pos }

// WithSchemaForTest stamps n's merged output schema, for executor-package
// tests that need a join of known layout (M0122-0012 slice 66).
func (n *Join) WithSchemaForTest(schema Schema) *Join {
	n.schema = schema
	return n
}

// Output publishes the join's column layout.
//
// M0125-0008: Semi / Anti joins emit the OUTER (Left) row only, so
// their layout is by definition Left's *current* output. Every
// construction site already sets `schema` to a copy of
// `Left.Output()` — but `rewriteMultiWayChain` runs later and
// re-sorts the subtree below the pinned semi/anti spine IN PLACE,
// which leaves that copy a stale *permutation* of the real layout.
// A pass that re-resolved an ancestor's keys by name did so
// against the phantom layout, so the ancestor's key lands on the
// wrong column and its conjunct silently stops filtering: an
// `EXISTS … AND NOT EXISTS …` pair over one outer relation returned
// MORE rows than either conjunct alone (TPC-DS Q16 / Q94, and the
// non-subset signature that named this task).
//
// Deriving the layout here makes the invariant structural, so it
// cannot be re-broken by a future pass that rewrites Left in place
// and forgets to refresh the cache. `schema` is still the source of
// truth for every other join type, where it holds the merged layout.
func (n *Join) Output() Schema {
	if n.Type == JoinTypeSemi || n.Type == JoinTypeAnti {
		if n.Left != nil {
			return withInnerMarks(n.Left, n.Right, n.marks)
		}
	}
	if n.Type.IsRightSemiAnti() && n.Right != nil {
		return withInnerMarks(n.Right, n.Left, n.marks)
	}
	return n.schema
}

// InnerMarks are the columns of the inner side that a semi join returns behind
// the outer row.
func (n *Join) InnerMarks() []int { return n.marks }

// InnerMarks is that of a Join.
func (n *NestedLoopIndexJoin) InnerMarks() []int { return n.marks }

func withInnerMarks(outer, inner Node, marks []int) Schema {
	if len(marks) == 0 {
		return outer.Output()
	}
	from := inner.Output()
	out := slices.Clone(outer.Output())
	for _, at := range marks {
		out = append(out, from[at])
	}
	return out
}

// marksOf are the junk columns of the inner side of a semi join. An anti join
// has no row there, and an inner row is read again if it has none.
func marksOf(t JoinType, inner Node) []int {
	if t != JoinTypeSemi && t != JoinTypeRightSemi {
		return nil
	}
	var out []int
	for i, c := range inner.Output() {
		if c.Resjunk {
			out = append(out, i)
		}
	}
	return out
}

// AggregateCall is one aggregate function invocation in an Aggregate node.
type AggregateCall struct {
	pos  int
	Name string
	Arg  Expr // nil for count(*)
	Arg2 Expr // second arg for two-argument aggregates (regr_*, covar_*, corr)
	// ExtraArgs holds the 3rd and subsequent arguments for user-defined
	// multi-arg aggregates (e.g. aggfns(a, b, c) where Arg=a, Arg2=b, ExtraArgs=[c]).
	ExtraArgs []Expr
	// ExplicitArray says that the last argument of a variadic aggregate is the
	// array itself.
	ExplicitArray bool
	Star          bool
	Distinct      bool
	// constantArgs says which arguments of a DISTINCT aggregate have one value for
	// all rows, by aggregateArgExprs.
	constantArgs []bool
	Type      catalog.Type
	// InputType is the type of the primary argument expression, used for
	// precision-sensitive aggregates (e.g. float4 sum/variance use float32 semantics).
	InputType catalog.Type
	// WithinGroupKeyType is the type of the first ORDER BY column in WITHIN GROUP
	// ordered-set aggregates. Used for percentile_cont float32 precision rounding.
	WithinGroupKeyType catalog.Type
	// Filter is the resolved FILTER (WHERE ...) predicate. M0097-0007.
	Filter Expr
	// OrderBy is the ORDER BY clause inside the aggregate call, e.g.
	// array_agg(x ORDER BY y). Only used for ordering-sensitive aggregates.
	OrderBy []SortKey
	// WithinGroup is true when this is an ordered-set aggregate using
	// WITHIN GROUP (ORDER BY ...) syntax. M0097-0035.
	WithinGroup bool
	// WithinGroupOrderBy holds the sort keys from WITHIN GROUP (ORDER BY ...).
	// The executor accumulates these per-row values, sorts them, and then
	// applies the aggregate function (percentile_cont/disc, rank, etc.).
	WithinGroupOrderBy []SortKey
	// UserAgg is non-nil for user-defined aggregates registered via
	// CREATE AGGREGATE. The executor uses it to call sfunc/finalfunc.
	UserAgg *catalog.UserAggregate
	// userTransOps and userFinalOps are the procost of its functions; 0 if they
	// were not looked up.
	userTransOps, userFinalOps float64
	// SharedStateSlot is the index into aggregateOp.sharedUserStates for
	// user-defined aggregates that share transition state (same sfunc/stype/args/distinct/filter).
	// -1 means no sharing. When ≥ 0, applyAgg uses the shared slot instead of
	// the per-call aggRuntime.userState. M0097-0035.
	SharedStateSlot int
	// Presorted is PG's Aggref.aggpresorted (M0148-0001j): the aggregate's
	// input already arrives ordered by its DISTINCT / ORDER BY sort list
	// within each group, so the executor runs the transition function per
	// row, dropping a DISTINCT repeat, instead of buffering the group's
	// inputs and sorting them at finish (nodeAgg.c build_pertrans_for_aggref,
	// aggsortrequired = false). Set only by markPresortedAggs, once the
	// winning grouping path's input ordering is known to cover the sort list.
	// The zero value buffers, which is correct for any input order.
	Presorted bool
}

func (a AggregateCall) Pos() int { return a.pos }

// GroupItem is one item of GROUP BY: key Key of the Aggregate, or if that is -1
// its input column Input. Target is the entry of the select list that it stands
// for, or -1. Expr is the item over the input of the Aggregate as it was when the
// query was planned; later changes of the plan do not renumber it.
type GroupItem struct {
	Key, Input, Target int
	Expr               Expr
}

// Aggregate groups rows by GroupExprs and computes Aggs.
// Output columns are [group exprs..., aggregate calls..., passthrough cols...].
// Passthrough holds expressions for columns that are functionally determined
// by the GROUP BY key (e.g. non-key cols when GROUP BY covers a primary key).
// The executor evaluates them from the first row of each group. M0097-0003.
type Aggregate struct {
	// M0146-0005dr: this node's query-level initPlan cost.
	InitPlanCharge

	// PlanCost carries the chosen path's cost and rows (plancost.go,
	// M0146-0005bj), so EXPLAIN prints them instead of the legacy estimate.
	PlanCost
	pos         int
	Child       Node
	GroupExprs  []Expr
	Aggs        []AggregateCall
	Passthrough []Expr
	schema      Schema
	// read are the columns that are read above the grouping (columnsAboveGrouping);
	// nil: all.
	read []int

	// Mode splits an aggregate across a parallel boundary (P9). The zero
	// value is AggModeSimple, so every existing construction site keeps
	// today's semantics without being touched.
	Mode AggMode
	// PartialSource is set on a Finalize node and points at the Partial node
	// below the Gather whose per-group states it combines. Stated explicitly
	// rather than rediscovered by walking down through the Gather, because the
	// two nodes are created together and the link is what pairs them at
	// runtime.
	PartialSource *Aggregate

	// GroupingSets is non-nil for GROUP BY GROUPING SETS / ROLLUP / CUBE.
	// Each entry is one grouping set, listed as ASCENDING indices into
	// GroupExprs (which holds the deduplicated union of every set's
	// expressions — PostgreSQL's `parse->groupClause`). The executor makes
	// one pass over the child and keeps one hash table per set, the way
	// nodeAgg.c does for AGG_HASHED/AGG_MIXED; a GroupExprs column that is
	// not listed in the current set is emitted NULL, which is the SQL
	// standard's value for a dimension rolled up away at that level.
	//
	// nil (the common case) means the ordinary single-set aggregate, and
	// every construction site that does not set it keeps today's behaviour.
	// M0125-0048.
	GroupingSets [][]int
	// Rollups is GroupingSets as preprocess_grouping_sets arranges them
	// (ExtractGroupingRollups, M0146-0020b): chains of sets, each chain's
	// columns ordered so that every set is a prefix. A sorted strategy
	// computes one rollup per sorted pass, the first over the input's order
	// and each later one over its own sort; the hashed strategies take the
	// sets in this order. nil when there are no grouping sets.
	Rollups []GroupingRollup
	// HashedRollups, set on an AGG_MIXED aggregate (Strategy Sorted, labelled
	// MixedAggregate), are the grouping sets computed by hashing instead of
	// a sorted pass, one set per entry, in create_groupingsets_plan's order;
	// Rollups then holds only the sorted ones (M0146-0020b).
	HashedRollups []GroupingRollup
	// GroupingMasks carries one entry per distinct GROUPING(...) call in the
	// query, in the order the columns are appended to the output schema:
	// output column len(GroupExprs)+len(Aggs)+i holds
	// GroupingMasks[i][setIdx] for a row produced by grouping set setIdx.
	//
	// Materialising the bitmask as an output column (rather than as an
	// expression over a hidden set-id) is what lets the target list resolve
	// GROUPING(a,b) to a plain ColumnRef: the mask depends only on which set
	// produced the row, never on data (PostgreSQL evaluates GroupingFunc
	// from AggState->current_set for the same reason).
	//
	// Passthrough columns are appended AFTER these, so a functionally
	// determined column discovered during target resolution never displaces
	// a grouping column. M0125-0048.
	GroupingMasks [][]int64
	// GroupingMaskSlots holds, per GroupingMasks entry, the GroupExprs
	// index of each GROUPING(...) argument, in argument order. It exists
	// so EXPLAIN can deparse a mask column the way PG does,
	// `(GROUPING(a, b))`, instead of printing its output label `grouping`
	// (M0146-0005cf). Read by EXPLAIN only; nil where no producer set it.
	GroupingMaskSlots [][]int

	// Strategy selects hashed vs sorted aggregation. The zero value is
	// AggStrategyHashed, so every existing construction site and test
	// fixture keeps today's hash-only behavior without being touched.
	// M0141-S1 (2026-09-15): the paragraph that stood here — "the planner
	// does not set it yet ... sorted mode is reachable only via direct node
	// construction" — is stale. `groupingpaths.go:addGroupingPaths` runs a
	// genuine cost-based Hashed-vs-Sorted `PathAgg` contest via `addPath`,
	// and `createplansimple.go`'s `createAggPlan`/`createFinalizeAggPlan`
	// copy the winner's strategy onto this field (`out.Strategy =
	// p.AggStrategy`). See
	// docs/design/0100-0149/m0141-s1-serial-aggstrategy-audit.md for the
	// full trace; the open question is why the contest doesn't always pick
	// PG's shape, not whether it runs.
	Strategy AggStrategy

	// GroupKeyOrder is an EXPLAIN-only permutation: indices into GroupExprs,
	// in the order the GROUP_AGG producer's chosen index lays its key
	// columns out (C-15 index-driven sorted input). GroupExprs itself is NEVER
	// reordered — every output-column binding downstream of buildAggregateStage
	// (target list, HAVING, ORDER BY) is fixed to GroupExprs' written
	// position, and finalizeGroup's group-boundary test
	// (internal/executor/operators_join_agg.go) is order-independent, so a
	// permutation is needed only to print PG's reordered `Group Key:` line
	// (mirrors PG's group_keys_reorder_by_pathkeys, pathkeys.c:375-450, which
	// reorders the printed key list without touching the parse tree's
	// groupClause). nil means "written order" — the fallback every existing
	// construction site gets, so this field never displaces the
	// remapAggExprsWithBindings-style compensating permutation that would be
	// the alternative design (see docs/design/0134-0001-p2-explain-format.md
	// §"S8 Slice 2c").
	GroupKeyOrder []int
	// GroupInputKeys records, per processed group-clause position j, the
	// input expression the grouping step proved the input ordered by in
	// place of group key j: a member of the key's equivalence class, which
	// PG's canonical pathkeys make the same pathkey (make_ordered_path's
	// is_sorted test, M0146-0134). nil, or a nil entry, means the input is
	// ordered by the key itself. Read only by groupKeyOrderedBy, so the
	// aggregate's emitted ordering survives an EC-equivalent input
	// (M0146-0240: TPC-DS Q77's wr groups wp_web_page_sk over a merge join
	// ordered by wr_web_page_sk).
	GroupInputKeys []Expr

	// GroupClause is PG's processed_groupClause for a plain GROUP BY
	// (M0145-0008d): the order and direction sort-based grouping consumes
	// its input in, as positions into GroupExprs plus each key's DESC /
	// NULLS FIRST flags. PG builds it in two steps. Parse analysis gives a
	// GROUP BY item that ORDER BY also names ORDER BY's sort operator and
	// nulls ordering (transformGroupClauseExpr, parse_clause.c:2424-2438).
	// Then preprocess_groupclause (planner.c:2828) moves the GROUP BY items
	// that form a prefix of ORDER BY to the front, in ORDER BY's order.
	// `GROUP BY g ORDER BY g DESC` therefore sorts once, DESC, and the
	// GroupAggregate's output already satisfies the ORDER BY.
	//
	// Like GroupKeyOrder, it never reorders GroupExprs: every output binding
	// is fixed to the written position, so the permutation lives beside the
	// list. nil means written order, ASC NULLS LAST — the default every
	// construction site without an ORDER BY gets. Grouping sets never
	// carry it (PG forces the rollup order there).
	GroupClause []GroupClauseKey

	// Written is GROUP BY as written (parse->groupClause), which has the keys
	// that are left out of GroupExprs and those that are there twice. It is nil
	// for grouping sets.
	Written []GroupItem
	// PrunedGroupInputs are the input-column indices of the GROUP BY items
	// that remove_useless_groupby_columns and the redundant-pathkey filter
	// (groupkeyconst.go) dropped from GroupExprs, ascending. The aggregate
	// no longer groups on them, but PG's query_is_distinct_for still reads
	// the subquery's ORIGINAL groupClause, so a uniqueness proof over this
	// node needs them equated too (groupedLeafDistinctFor, M0146-0101). A
	// pruned column the query reads reaches the output as a Passthrough.
	PrunedGroupInputs []int

	// GroupedNoKeys marks a GROUP BY aggregate whose every key was pruned as
	// constant-pinned (groupkeyconst.go, M0146-0102). It has no GroupExprs,
	// like an ungrouped aggregate, but it is still grouped: PG's AGG_SORTED
	// with zero columns (parse->groupClause set, processed_groupClause
	// empty) returns NO row over empty input, where an ungrouped
	// aggregate (AGG_PLAIN) returns one. EXPLAIN labels it GroupAggregate
	// (Group without aggregates) with no Group Key line.
	GroupedNoKeys bool
	// DroppedAggs says that the query has aggregates, though none that is read
	// (dropUnusedAggregates): PostgreSQL's parse->hasAggs.
	DroppedAggs bool

	// InputTarget / InputTargetKnown is the aggregate's input-column keep list —
	// B-01c second cut (COMPUTE-ONLY group_input_target): the ascending
	// child-output positions of the group-input columns (group keys ∪
	// aggregate args ∪ internal ORDER BY / WITHIN GROUP ORDER BY args) plus
	// the columns needed above the Aggregate, derived from existing walkers
	// only (group inputs per walkPlanExprs' Aggregate arm, above-chain scopes
	// per enclosingNodeScopeOf).
	//
	// NEVER applied: no Project insertion, no schema change, no cost
	// change — behaviour-neutral by construction (one small slice header
	// per Aggregate). InputTargetKnown false means "unknown": a Filter or
	// Passthrough is present, or a group/above expression could not be
	// enumerated, and no narrowing may be attempted. It is NOT the same as
	// an empty list. Read by nothing except
	// assertAggregateInputTargetCoversKeys (group_input_target.go) and its
	// unit tests.
	//
	// Must-avoid list: cost readers (plancost.go reads GroupExprs/Child
	// only), EXPLAIN output, plan equality/goldens, copy/clone paths (a
	// clone that drops the stamp reads as unknown, the safe direction).
	InputTarget      []int
	InputTargetKnown bool

	// PartialGroup marks the per-worker dedup node of the parallel
	// `Group -> Gather Merge -> Group` shape (M0146-0025): an
	// aggregate-free GROUP BY split where each worker dedups its own
	// partition and the leader-side final Group re-dedups the merge —
	// PostgreSQL's `create_group_path` inside
	// `create_partial_grouping_paths` (planner.c:7570), which the
	// zero-row Partial/Finalize model cannot express (a group-only node
	// has no transition state to merge).
	//
	// The flag is what lets the driving-scan walks descend THROUGH this
	// node to the scan below: a marked node promises a leader-side
	// re-grouping consumes its output, so partitioning its input is the
	// intended semantics — not the `count(*) over (SELECT DISTINCT …)`
	// over-count an UNMARKED dedup would produce if the same walks
	// descended through it inside a candidate partial subtree. The
	// planner emits it only from addPartialAggSplitPath's group-only
	// arm; the executor runs it as the ordinary AggModeSimple sorted
	// dedup it is, and EXPLAIN prints `Group`.
	//
	// Read ONLY by drivingScan / stampParallelScan /
	// unstampParallelScan / drivingScanCrossesSort (parallel.go).
	PartialGroup bool

	// PartialEmit marks a row-transport partial/finalize pair
	// (M0146-0003b): on a Partial node it makes the aggregate emit
	// (group key values, passthrough values, one serialized transition
	// state per aggregate) as ordinary rows — PostgreSQL's
	// aggserialfn-shaped transport (nodeAgg.c's serialised
	// aggref->aggtranstype internal column) — instead of merging into
	// the zero-row shared accumulator PartialSource points at. On a
	// Finalize node it makes the node consume those rows: deserialise
	// each state column and combineAggRuntime it into the group, rather
	// than reading the accumulator after draining the Gather to EOF.
	// With Strategy == AggStrategySorted the finalize instead consumes a
	// merge-ordered stream — PG's `Finalize GroupAggregate` over `Gather
	// Merge -> Sort -> Partial HashAggregate` — folding same-key runs
	// into one live group with no group map (M0146-0003 S5); an
	// out-of-order key errors rather than emitting a group twice.
	// The flag must be set on BOTH nodes of a pair; a PartialEmit
	// partial under a plain finalize (or vice versa) is an
	// internal-error construction.
	//
	// Unlike PartialSource's side channel this shape survives any
	// row-moving node between the pair — a Sort (PG's
	// `Sort -> Partial HashAggregate` under `Gather Merge`), a
	// GatherMerge, or another pass-through — which is what the
	// `Finalize GroupAggregate -> Gather Merge -> Sort -> Partial
	// HashAggregate` stack (planner.c:7704-7724's
	// gather_grouping_paths) needs. Read ONLY by the executor
	// (operators_join_agg.go); no plan producer emits it yet, so a
	// node carrying it can appear only in directly-constructed plans.
	PartialEmit bool
}

// GroupingMaskColOffset is the index of the first GROUPING(...) output
// column: group expressions, then aggregates, then grouping masks, then
// passthrough columns.
func (n *Aggregate) GroupingMaskColOffset() int {
	return len(n.GroupExprs) + len(n.Aggs)
}

// AggStrategy is an aggregate node's grouping strategy. The zero value is
// AggStrategyHashed, mirroring the pre-S8 engine where every grouped
// aggregate was a hash aggregate (aggregateOp.Open builds a groups map).
type AggStrategy int

const (
	// AggStrategyHashed groups input rows by hashing the GROUP BY key.
	AggStrategyHashed AggStrategy = iota
	// AggStrategySorted (PostgreSQL's AGG_SORTED) groups a child that already
	// arrives in GROUP BY key order, collapsing runs of equal keys instead of
	// hashing (nodeAgg.c agg_retrieve_direct, postgres/src/backend/executor/
	// nodeAgg.c:2280-2619).
	AggStrategySorted
)

// AggMode is an aggregate node's role in a parallel split.
type AggMode int8

const (
	// AggModeSimple is an ordinary, whole-input aggregate.
	AggModeSimple AggMode = iota
	// AggModePartial aggregates one worker's share and publishes the per-group
	// transition states instead of finished values.
	AggModePartial
	// AggModeFinal combines the published states and produces the result.
	AggModeFinal
)

func (n *Aggregate) Pos() int       { return n.pos }
func (n *Aggregate) Output() Schema { return n.schema }

// WindowFunc is one supported window-function invocation in a
// WindowAgg node. Stage A supports row_number/rank (no args,
// int8 return); Stage B adds lag/lead (1-3 args, return type
// matches first arg); Stage C adds the frame-consuming aggregates
// sum/count/avg/min/max (0 or 1 args, evaluated over the default
// frame — RANGE UNBOUNDED PRECEDING when ORDER BY is present,
// otherwise the whole partition).
type WindowFunc struct {
	pos  int
	Name string
	Type catalog.Type
	Args []Expr // lag/lead: [value, offset?, default?]; agg: [value] or empty for count(*)
	// Star is true for count(*) OVER (...).
	Star bool
	// Filter is the resolved FILTER (WHERE ...) predicate, aggregate
	// window functions only (e.g. sum(x) FILTER (WHERE c) OVER (...)).
	Filter Expr
	// InputType is the type of Args[0], used by the executor to reuse
	// the ordinary-aggregate accumulator (precision-sensitive sum/avg
	// formatting for float4/float8 inputs).
	InputType catalog.Type
	// UserAgg is the aggregate that a user created, or nil; ExplicitArray as in
	// AggregateCall.
	UserAgg       *catalog.UserAggregate
	ExplicitArray bool
	domain        catalog.DomainOIDs // of the result
}

func (w WindowFunc) Pos() int { return w.pos }

// WindowAgg evaluates window functions over the child rows.
// Output columns are [child output..., window func outputs...].
// Stage A uses one shared PARTITION BY / ORDER BY spec for all
// funcs in the node.
type WindowAgg struct {
	PlanCost
	// M0146-0005dr: this node's query-level initPlan cost.
	InitPlanCharge

	pos         int
	Child       Node
	// RunCondition is PG's WindowAgg runCondition (find_window_run_conditions,
	// allpaths.c): a qual over this node's own output — a monotonic window
	// function compared to a constant — that, once false, stays false for
	// the rest of the partition. The executor then skips the partition's
	// remaining rows, or ends the scan without PARTITION BY (nodeWindowAgg.c
	// WINDOWAGG_PASSTHROUGH_STRICT / WINDOWAGG_DONE). Set only on the
	// top-level WindowAgg of a query level, by pushWindowRunConditions
	// (M0146-0005dn); nil otherwise.
	RunCondition Expr
	PartitionBy []Expr
	OrderBy     []SortKey
	// partition is PARTITION BY as written, with the constant items that
	// PartitionBy is without. For EXPLAIN only: later changes of the plan do not
	// renumber it.
	partition   []Expr
	Funcs       []WindowFunc
	// Presorted says the plan has ALREADY ordered this node's input by
	// PartitionBy ++ OrderBy, so `windowOp` must not sort again.
	//
	// R6 (plan-parity-fix-take2): PG's `nodeWindowAgg` assumes sorted input
	// and `create_one_window_path` (planner.c:4620) stacks the Sort above
	// it; goopg's executor sorted privately instead, which hid the ordering
	// requirement from the planner entirely (K12) and materialised the whole
	// input. `createWindowPlan` now emits the Sort as a real plan node and
	// sets this flag.
	//
	// FAIL-CLOSED: the zero value is false, so any WindowAgg built by a path
	// that did NOT stack a Sort — a hand-built node, an older producer —
	// still sorts internally and stays correct.
	Presorted bool
	// Frame is the resolved window frame clause shared by every
	// func in this node (nil when no explicit frame clause was
	// written — the executor's default frame applies). The analyzer
	// already validated bound ordering and restricted RANGE to
	// UNBOUNDED/CURRENT ROW bounds (RANGE value offsets rejected), so
	// by the time a Frame reaches the planner it is a well-formed
	// ROWS/GROUPS/RANGE frame (M0122-0004 frame-clause slice).
	Frame  *WindowFrame
	// Name is the window's EXPLAIN name — the WINDOW clause's own name, or
	// the "wN" planner.c's name_active_windows makes up for an unnamed
	// one (numbered per query level, bottom-up). EXPLAIN-only.
	Name   string
	schema Schema

	// InputTarget / InputTargetKnown is the window's input-column keep list —
	// B-01c third cut (COMPUTE-ONLY window_input_target): the ascending
	// child-output positions of the window-input columns (PartitionBy ∪
	// OrderBy key columns ∪ func args ∪ func Filters ∪ frame offsets) plus
	// the columns needed above the WindowAgg, derived from existing walkers
	// only (window inputs per walkPlanExprs' WindowAgg arm, above-chain
	// scopes per enclosingNodeScopeOf).
	//
	// NEVER applied: no Project insertion, no schema change, no cost
	// change — behaviour-neutral by construction (one small slice header
	// per WindowAgg). InputTargetKnown false means "unknown": a window or
	// above-chain expression could not be enumerated, and no narrowing may
	// be attempted. It is NOT the same as an empty list. Read by nothing
	// except assertWindowInputTargetCoversKeys (window_input_target.go) and
	// its unit tests.
	//
	// Must-avoid list: cost readers (plancost.go descends to Child only),
	// EXPLAIN output, plan equality/goldens, copy/clone paths (a clone
	// that drops the stamp reads as unknown, the safe direction).
	InputTarget      []int
	InputTargetKnown bool
}

// WindowFrame is the planner-resolved form of parser.WindowFrame:
// StartOffset/EndOffset are planner Exprs (resolved against the
// window's input schema, mirroring how Limit.Limit/Offset are
// resolved) instead of raw parser.Expr. StartKind/EndKind/Exclusion
// reuse the parser package's small bound-kind enums directly rather
// than duplicating them, matching the existing convention of BinaryOp/
// UnaryOp.Op reusing parser.OpCode.
type WindowFrame struct {
	Mode        parser.FrameMode // FrameModeRows/Groups, or Range with UNBOUNDED/CURRENT ROW bounds only (RANGE value offsets rejected by the analyzer)
	StartKind   parser.FrameBoundKind
	StartOffset Expr // non-nil only for FrameBoundOffsetPreceding/Following
	EndKind     parser.FrameBoundKind
	EndOffset   Expr // non-nil only for FrameBoundOffsetPreceding/Following
	Exclusion   parser.FrameExclusion
	// HasBetween is FRAMEOPTION_BETWEEN: EXPLAIN's Window line spells the
	// frame the way it was written (`ROWS BETWEEN … AND …` vs `ROWS …`).
	HasBetween bool
}

func (n *WindowAgg) Pos() int       { return n.pos }
func (n *WindowAgg) Output() Schema { return n.schema }

// Filter — applies a predicate to its child's rows.
type Filter struct {
	// M0146-0005dr: this node's query-level initPlan cost.
	InitPlanCharge

	// PlanCost carries the search's cost for this node (plancost.go). Without
	// this embed, stampPlanCost's `n.(planCostSetter)` assertion silently
	// fails on a base-local-filtered leaf (buildInitialRels wraps it in
	// Filter{Child: SeqScan} and prices the WHOLE wrapper), so the correct
	// cost was discarded and neither this node nor its child ever carried it
	// — EXPLAIN then fell back to DeriveLegacyDisplayCost's cruder formula for
	// every such scan (M0137-0011/M0137-0015).
	PlanCost
	// searchedTree: the scan arms' leaf rewrapper can restore the leaf's
	// original *Filter around a rebuilt scan, so a one-relation search root
	// can be a Filter (searchedtree.go).
	searchedTree
	pos       int
	Child     Node
	Predicate Expr
	// LeafLocal marks Filter wrappers attached by Slice A
	// (M0077-0001 / attachRelationLocalFilters) directly above
	// a leaf scan. The Predicate's ColumnRef.Index values are
	// in LEAF-LOCAL coordinates, NOT FROM-cumulative — they
	// must NOT be touched by the post-rewrite posMap passes
	// (applyJoinTreePosMap, remapPosMapAfterRewrite), which
	// assume cumulative coordinates.
	LeafLocal bool
	// onQual marks the ON conditions of an outer join that planFromItem has put on
	// the scan of the nullable relation.
	onQual bool
	// PushedBelow lists the conjuncts of Predicate that a qual-placement
	// pass DUPLICATED onto a descendant node — `pushInnerJoinInputQuals`
	// and `pushResidualQualsIntoMHJTables` both copy a single-relation
	// restriction down to the relation it references and deliberately
	// leave `Predicate` untouched (their "property 2"), so the executor
	// evaluates it twice and the ESTIMATOR charged it twice.
	//
	// Upstream has no such list because it has no such duplicate:
	// `distribute_restrictinfo_to_rels` (initsplan.c) MOVES a
	// single-relation clause into that baserel's `baserestrictinfo`, so
	// `set_baserel_size_estimates` prices it once and the joinrel above
	// never sees it again — which is the invariant
	// `calc_joinrel_size_estimate`'s opening comment asserts ("we are not
	// double-counting them because they were not considered in estimating
	// the sizes of the component rels").
	//
	// goopg moves the clause only on the C-02c/d proof (full-path delay
	// proof, side containment, no sibling derivation) — otherwise the
	// copy left above the join is what keeps the join's own residual
	// evaluation correct — so copies (not moves) are recorded here and
	// `filterSelectivity` skips those conjuncts. M0127-P5.6-f-vi.
	PushedBelow []Expr
}

func (n *Filter) Pos() int       { return n.pos }
func (n *Filter) Output() Schema { return n.Child.Output() }

// Project — evaluates the target list against its child's rows.
// Result is the goopg analog of PostgreSQL's T_Result (nodeResult.c). In its
// childless shape it emits exactly ONE row by evaluating Targets against an
// empty input — the S6 min/max rewrite top node above an InitPlan carrying the
// rewritten scalar aggregate. With a Child it emits one projected row per child
// row, exactly PG's `outerPlan(plan)` variant (nodeResult.c ExecResult).
//
// OneTimeFilter is the optional resconstantqual: evaluated ONCE at Open, and a
// NULL/false result short-circuits the node to emit no rows at all (PG's
// rs_checkqual latch). Both Child and OneTimeFilter are nil for the plain
// childless Result (the min/max InitPlan hangs off a SubqueryExpr target, not a
// child scan — see minmaxGrouping); the const-arg rewrite
// (`SELECT max(100) FROM t`) sets both.
type Result struct {
	// M0146-0005dr: this node's query-level initPlan cost.
	InitPlanCharge

	searchedTree
	pos int
	// Targets: evaluated once per emitted row (childless) or once per child
	// row (child). The S6 InitPlan SubqueryExpr target hangs here.
	Targets []Expr
	// OneTimeFilter: PG's resconstantqual, evaluated once at Open (nil = none).
	OneTimeFilter Expr
	// Child: nil = childless single-emit Result; set = one row per child row.
	Child  Node
	schema Schema
	// minmaxCharged marks the min/max rewrite's Result (M0148-0001c1): its
	// InitPlanCharge already holds the InitPlans' path costs, as
	// create_minmaxagg_path (pathnode.c) sums mminfo->pathcost into the
	// MinMaxAggPath itself. PG builds those InitPlans at createplan time,
	// after SS_charge_for_initplans ran, so they are charged exactly once;
	// the tail charge walk therefore does not count them again for an
	// enclosing level top (a DISTINCT / ORDER BY above the Result).
	minmaxCharged bool
}

func (n *Result) Pos() int       { return n.pos }
func (n *Result) Output() Schema { return n.schema }

type Project struct {
	// M0146-0005dr: this node's query-level initPlan cost.
	InitPlanCharge

	// searchedTree: the boundary node P5.5-f-i emits is a *Project, and it is
	// the node the legacy posmap family must most carefully not walk into
	// (searchedtree.go).
	searchedTree
	pos     int
	Child   Node
	Targets []Expr
	schema  Schema
	// IsolatedScope is set on Projects that wrap an isolated
	// subquery scope (e.g. M0063-0001's view-rename wrapping).
	// applyJoinTreePosMap / remapPosMapAfterRewrite skip the
	// Child when this is true; only the Targets are
	// outer-scope (and even then their ColumnRefs are inner-
	// indexed-then-outer-relabeled, so they should not be
	// remapped by the outer FROM-bindings posMap).
	IsolatedScope bool
	// place is set on the projection of a select list until evalPlace has put
	// it where PostgreSQL evaluates it.
	place *evalPlace
	// late says that this is the select list and computes something.
	late bool
	// ownTarget is what the projection itself computes, for the costs.
	ownTarget targetCost
	// orderBy are the keys of the level's ORDER BY as they were over Child when
	// the select list was made, also those that no Sort has since they are
	// Constant. For EXPLAIN only: later changes of the plan do not renumber them.
	orderBy []SortKey
	// virtual is set on the projection of a child table until dropUnusedVirtual
	// has seen it.
	virtual *virtualMember
	// moved marks a projection that placeTargets made or moved, leaderOnly one
	// of them that is not parallel safe.
	moved, leaderOnly bool
	// ownNames is set on a leaf that is a search root as it stands: its names are
	// those of a derived table, not of the search's coordinate map.
	ownNames bool
	// rowCopy: the junk columns are a copy of the row (copyRows).
	rowCopy bool
	// OwnNulls marks the select list of a derived table that shows NULLs of an
	// outer join inside it, or of the query around it. To a whole-row reference
	// (RowExpr.NotNullElem) these are values, not a missing row.
	OwnNulls bool
}

func (n *Project) Pos() int       { return n.pos }
func (n *Project) Output() Schema { return n.schema }

// CTEScan wraps a cloned CTE body so EXPLAIN can label the
// inlined subtree with the CTE's name and alias. Stage A
// inlining clones the body per consumer (M0016-0002); this node
// sits between the consumer's FROM-clause reference and the
// cloned plan, carrying enough metadata for operator-level
// triage. The executor's Build switch unwraps it to Child — no
// new operator type is needed; the wrap is purely a labeling
// artifact.
//
// See docs/design/0016-0004-cte-observability-and-compat-tests.md.
type CTEScan struct {
	PlanCost
	// M0146-0005dr: this node's query-level initPlan cost.
	InitPlanCharge

	pos    int
	Name   string // CTE name from the WITH list
	Alias  string // alias used at this consumer site (defaults to Name)
	Child  Node
	schema Schema
	// cte points back at the planner-side WITH-list entry this scan
	// consumes. pushQualsThroughSingleRefCTEs reads its statement-wide
	// reference count to decide whether Child is private to this one
	// reference (PG 12+ `cte_inline` refcount==1 criterion) — both the
	// plan Node and the executor's CTERowCache entry (keyed by DeclKey)
	// are shared between references, so a per-reference qual may cross
	// into the body only when no second reference exists. nil for scans built
	// outside preplanWithClause (tests). M0125-0035 CTE-body arm.
	cte *plannedCTE
	// RTID is the statement-unique range-table identity (A-01(ii) cut 1):
	// this consumer's FROM-clause entry allocation, stamped in
	// planScanRangeVar. 0 means "no identity" (nested scope not yet
	// threaded) and keeps today's rendering. Only explain_names.go will
	// read this field (a later cut); value and executor paths never do.
	RTID int32
	// SourceIdx is the consumer binding's per-level SourceTableIdx — the
	// value the query's ColumnRefs over this reference carry. The output
	// schema is the CTE body's and holds the body's own indexes (or none,
	// after a column-alias rename), so EXPLAIN reads this field to name the
	// reference's columns by its alias, as PG does (`t_s_firstyear.customer_id`,
	// M0146-0021). 0 = unknown.
	SourceIdx int16
}

// SubqueryScan labels a derived-table leaf whose subquery PG could not
// pull up (is_simple_subquery, prepjointree.c): set operations, grouping
// or aggregation, window functions, target SRFs, ORDER BY / DISTINCT /
// LIMIT, WITH, or row locking keep the subquery an RTE_SUBQUERY, which
// PG's planner renders as `Subquery Scan on <alias>`. goopg used to hand
// the inner subtree to the join leaf set directly, so a set-operation
// arm read as its innermost relations (TPC-DS Q8's `customer` /
// `customer_address` pair) instead of the one scan leaf PG reports.
//
// Like CTEScan, the wrap is purely a labelling artifact: the executor's
// Build switch unwraps it to Child, so no new operator type exists and
// no runtime semantics change. The schema is the binding's (alias-
// renamed) output — same column positions as the child's, so every
// single-child plan walk treats it as a transparent pass-through and
// only scope-aware readers (execParamOwnerChildren) stop at it, exactly as they already stop at a separately
// planned scope. M0146-0005w.
type SubqueryScan struct {
	// M0146-0005dr: this node's query-level initPlan cost.
	InitPlanCharge

	pos    int
	Alias  string
	Child  Node
	schema Schema
	// src is the leaf binding's per-FROM-clause sourceIdx — the
	// coordinate the enclosing scope's ColumnRefs use to name this
	// leaf's columns. The setrefs-style triviality pass
	// (stripTrivialSubqueryScans) reads it to compute which output
	// positions the consumer actually references. M0146-0005w.
	src int16
	// trivial is set if the query reads the columns of Child as they are, which
	// costs nothing; ownTarget is what it computes on the way.
	trivial   bool
	ownTarget targetCost
	// resjunk records that PG's subquery target list carries a resjunk
	// entry (a GROUP BY / ORDER BY / DISTINCT ON / window key the select
	// list does not name): its subplan tlist is longer than any
	// pathtarget-regime scan tlist, so setrefs keeps the node there.
	// M0146-0092.
	resjunk bool
	// kept is set if it is known that setrefs keeps the node.
	kept bool
	// appendRel marks a "*SELECT* n" wrapper over a UNION ALL member PG
	// keeps as a subquery RTE under the appendrel; the label names the
	// appendrel binding the parent references it by. M0146-0093.
	appendRel *appendRelLabel
	// anyLink marks the subquery RTE a pulled-up ANY sublink becomes
	// (`ANY_subquery`, pullUpAnyDerivedBody). Its one output column is read
	// only by the link equality, which is synthesised in the body's
	// numbering rather than bound through the enclosing scope, so the
	// triviality pass cannot count its consumption by SourceTableIdx.
	// M0146-0201.
	anyLink bool
}

func (n *SubqueryScan) Pos() int       { return n.pos }

// IsAppendRelMember reports whether n is a UNION ALL member PG keeps as a
// subquery RTE (`Subquery Scan on "*SELECT* n"`, M0146-0093). A Var above the
// Append deparses at this scan with its alias (ruleutils.c get_variable), not
// through it into the member's own relations.
func (n *SubqueryScan) IsAppendRelMember() bool { return n.appendRel != nil || n.loneMember }
func (n *SubqueryScan) Output() Schema { return n.schema }

// CTEDMLPrefix runs Body, the plan of a statement, and the data-modifying CTEs
// (INSERT/UPDATE/DELETE/MERGE) of its WITH clause: as far as a
// MaterializedCTEScan asks for their rows, and the rest of them at the end.
type CTEDMLPrefix struct {
	planPermissions
	pos      int
	Names    []string // CTE name for each DML plan
	DMls     []Node
	declSeqs []int // like plannedCTE.declSeq
	Body     Node
}

// DeclSeq is CTEScan.DeclSeq for the CTE of plan i.
func (n *CTEDMLPrefix) DeclSeq(i int) int {
	if i < len(n.declSeqs) {
		return n.declSeqs[i]
	}
	return 0
}

func (n *CTEDMLPrefix) Pos() int       { return n.pos }
func (n *CTEDMLPrefix) nodeTag()       {}
func (n *CTEDMLPrefix) Output() Schema { return n.Body.Output() }

// MaterializedCTEScan is the CteScan of a data-modifying CTE. Its rows are what the
// RETURNING list of the CTE gives; the CTEDMLPrefix above makes them on demand.
type MaterializedCTEScan struct {
	// M0146-0005dr: this node's query-level initPlan cost.
	InitPlanCharge

	pos    int
	Name   string // CTE name
	Alias  string
	schema Schema
	// RTID is the statement-unique range-table identity (A-01(ii) cut 1):
	// this consumer's FROM-clause entry allocation, stamped in
	// planScanRangeVar. 0 means "no identity" (nested scope not yet
	// threaded) and keeps today's rendering. Only explain_names.go will
	// read this field (a later cut); value and executor paths never do.
	RTID int32
	// SourceIdx is the consumer binding's per-level SourceTableIdx — the
	// value the query's ColumnRefs over this reference carry. The output
	// schema is the CTE body's and holds the body's own indexes (or none,
	// after a column-alias rename), so EXPLAIN reads this field to name the
	// reference's columns by its alias, as PG does (`t_s_firstyear.customer_id`,
	// M0146-0021). 0 = unknown.
	SourceIdx int16
	rows      int64 // of the body, as the planner estimates them
}

func (n *MaterializedCTEScan) Pos() int       { return n.pos }
func (n *MaterializedCTEScan) nodeTag()       {}
func (n *MaterializedCTEScan) Output() Schema { return n.schema }

// Inlined reports whether PG would have inlined this reference's CTE into
// an ordinary subquery (plannedCTE.inlinable). The executor then streams
// the body instead of materialising it, and EXPLAIN renders it in place of
// a `CTE <name>` section. Meaningful once planning has finished.
func (n *CTEScan) Inlined() bool { return n != nil && n.cte.inlinable() }

func (n *CTEScan) Pos() int       { return n.pos }
func (n *CTEScan) Output() Schema { return n.schema }

// DeclSeq exposes the WITH-list declaration order of the CTE this scan
// consumes, so EXPLAIN can print its `CTE <name>` section in PG's order
// (`SS_process_ctes` walks the WITH list left to right). 0 when the scan was
// built outside preplanWithClause (tests), which sorts it first — harmless,
// since such a plan has at most one CTE. M0125-0049.
func (n *CTEScan) DeclSeq() int {
	if n.cte == nil {
		return 0
	}
	return n.cte.declSeq
}

// DeclKey identifies the DECLARATION this scan consumes, and is the key the
// executor materializes under (ctx.CTERowCache) and EXPLAIN hoists `CTE <name>`
// sections by. It is goopg's analogue of PG's `CteScan.ctePlanId`
// (postgres/src/backend/executor/nodeCtescan.c), which is per-declaration by
// construction because `SS_process_ctes` makes one subplan per WITH entry.
//
// Name alone is NOT the identity, which is what M0125-0050 fixed: `WITH x` in
// two disjoint scopes is two declarations, and keying by "x" made the second
// replay the first's rows (goopg answered 1,1 where PG answers 1,2).
//
// Nor is the source offset of the declaration, which it was after that: a view and an
// inlined function have texts of their own, so `WITH r` in a view and `WITH r` in the
// query around it could both be at the same offset and share rows. The key is the number
// of the declaration within the statement (planState.declaration), which stays when a
// declaration is planned twice.
//
// Falls back to the bare name for a CTEScan built outside preplanWithClause (tests).
func (n *CTEScan) DeclKey() string {
	name := n.Name
	if n.cte == nil {
		return name
	}
	return strconv.Itoa(n.cte.decl) + ":" + name
}

// Sort — orders the child's rows by the given keys.
// GroupClauseKey is one entry of Aggregate.GroupClause: the GroupExprs
// position it sorts and the direction it sorts that key in.
type GroupClauseKey struct {
	Pos        int
	Desc       bool
	NullsFirst bool
}

type SortKey struct {
	Expr       Expr
	Desc       bool
	NullsFirst bool // true = NULLs sort before non-NULLs; false = after (PostgreSQL default: ASC→last, DESC→first)
	// TargetRef is set in the Sort of a query level's ORDER BY: the number of
	// the select-list entry that is the key, PostgreSQL's ressortgroupref, or
	// -1 for a key that is none (evalplace.go).
	TargetRef int
	// Input is the input column that has the key's value already. Expr still
	// says what the key is, for the comparison and for EXPLAIN.
	Input *ColumnRef
	// Constant is set for a key that has one value for all rows
	// (pathkey_is_redundant), in the ORDER BY of an aggregate: its input need not
	// be sorted by it.
	Constant bool
}

// Source is the expression whose value is the key.
func (k *SortKey) Source() Expr {
	if k.Input != nil {
		return k.Input
	}
	return k.Expr
}

type Sort struct {
	// M0146-0005dr: this node's query-level initPlan cost.
	InitPlanCharge

	// PlanCost carries the search's cost for this node (plancost.go).
	PlanCost
	// searchedTree: the PathSort arm's root (searchedtree.go).
	searchedTree
	pos   int
	Child Node
	Keys  []SortKey

	// InputTarget / InputTargetKnown is the sort's input-column keep list —
	// B-01c Slice 1 (COMPUTE-ONLY sort_input_target): the ascending
	// child-output positions of the sort-key columns plus the columns
	// needed above the Sort, derived at Sort-construction time from
	// existing walkers only (sort keys per walkPlanExprs' Sort arm,
	// above-chain scopes per enclosingNodeScopeOf).
	//
	// NEVER applied: no Project insertion, no schema change, no cost
	// change — behaviour-neutral by construction (one small slice header
	// per Sort). InputTargetKnown false means "unknown": a key or an
	// above-chain expression could not be enumerated, and no narrowing
	// may be attempted. It is NOT the same as an empty list. Read by
	// nothing except assertSortInputTargetCoversKeys (sort_input_target.go)
	// and its unit tests.
	//
	// Must-avoid list: cost readers (plancost.go reads Keys only),
	// EXPLAIN output, plan equality/goldens, copy/clone paths (a clone
	// that drops the stamp reads as unknown, the safe direction).
	InputTarget      []int
	InputTargetKnown bool
}

func (n *Sort) Pos() int       { return n.pos }
func (n *Sort) Output() Schema { return n.Child.Output() }

// `MultiHashKey`/`MultiHashJoin` lived here until M0127-P6.2 deleted them
// (leftdeep-joins 08 §4). The N-way packed node had no PG counterpart: PG
// expresses the same shape as a left-deep cascade of binary `HashJoin`s, and
// once the PG-shaped search became the only search (P5.9) nothing constructed
// an MHJ any more — `mhjPackingEnabled` had been default-off since M0126-0005
// and `generateMultiHashJoinPath` never had a production caller. Historical
// design: docs/design/0038-0001-multi-way-hash-join.md (superseded).

// Limit — caps the number of rows; both fields are optional.
type Limit struct {
	// M0146-0005dr: this node's query-level initPlan cost.
	InitPlanCharge

	pos    int
	Child  Node
	Limit  Expr // nil when no limit
	Offset Expr // nil when no offset
	// WithTies is true when FETCH FIRST n ROWS WITH TIES was used. M0097-0042.
	WithTies bool
	// TiesKeys holds the ORDER BY expressions for WITH TIES comparison.
	// When WithTies=true, after emitting LimitCount rows the executor continues
	// emitting rows until the ORDER BY key changes from the last emitted row.
	TiesKeys []Expr
}

func (n *Limit) Pos() int       { return n.pos }
func (n *Limit) Output() Schema { return n.Child.Output() }

// Values — produces literal rows for INSERT, or rematerialises a
// virtual catalog table's current row set at execute time when
// VirtualSource is non-nil. The Rows slice is the snapshot captured
// at plan time; when VirtualSource is set, the executor refreshes it
// by calling VirtualSource.VirtualRows() on Open so the cross-session
// plan cache cannot serve a stale snapshot of a dynamic view
// (M0094-0005).
//
// A virtual catalog's Values carries no plan-time Rows, only their count
// (VirtualRowCount, for estimation): the executor never reads plan-time
// cells of a VirtualSource, and building one constant expression per
// catalog cell — then walking every one of them in each plan walker —
// made re-planning a catalog query cost O(catalog size) after every DDL
// (M-NIGHTLY regress/suite-wedge, `inherit`'s \d after DDL).
type Values struct {
	PlanCost
	// M0146-0005dr: this node's query-level initPlan cost.
	InitPlanCharge

	pos             int
	Rows            [][]Expr
	schema          Schema
	VirtualSource   *catalog.Table
	VirtualRowCount int
	// defaultsFrom is the first column that the VALUES of an INSERT do not
	// have: from there on the rows have defaults. 0 if this is not such a list.
	defaultsFrom int
	// Alias and RTID are of the range table entry of a VirtualSource.
	Alias string
	RTID  int32
	// CTID is set when the statement reads the ctid of this VirtualSource:
	// the executor then gives each row its catalog heap tuple's TID.
	// M0150-0146.
	CTID bool
}

// plain reports rows without anything below a cast, as those of a bulk INSERT.
func (n *Values) plain() bool {
	for _, row := range n.Rows {
		for _, e := range row {
			if c, ok := e.(*CastExpr); ok && c.Elem == nil {
				e = c.Operand
			}
			if slots, ok := exprChildSlots(nil, e); !ok || len(slots) > 0 {
				return false
			}
		}
	}
	return true
}

// IsCatalogScan reports a scan of a catalog that is a table in PostgreSQL, not a
// system view: the OIDs of the views come from initdb.
func (n *Values) IsCatalogScan() bool {
	return n.VirtualSource != nil && n.RTID != 0 && n.VirtualSource.Schema == "pg_catalog" &&
		n.VirtualSource.OID > 0 && n.VirtualSource.OID < firstGenbkiObjectID
}

const firstGenbkiObjectID = 10000

// RowCount is the number of rows the node produces as planned: the literal
// rows, or a virtual catalog's row count at plan time.
func (n *Values) RowCount() int {
	if n.VirtualSource != nil && len(n.Rows) == 0 {
		return n.VirtualRowCount
	}
	return len(n.Rows)
}

func (n *Values) Pos() int       { return n.pos }
func (n *Values) Output() Schema { return n.schema }

// GenerateSeries produces a sequence of integer rows for
// generate_series(start, stop[, step]) in the FROM clause.
// M0096-0006.
type GenerateSeries struct {
	PlanCost
	// M0146-0005dr: this node's query-level initPlan cost.
	InitPlanCharge

	pos    int
	Start  Expr
	Stop   Expr
	Step   Expr // nil means step=1
	Zone   Expr // generate_series(timestamptz, timestamptz, interval, text); else nil
	// Alias is the FROM-clause alias; defaults to the function name when
	// not specified. Consumed by the EXPLAIN Function Scan label.
	Alias  string
	schema Schema
	// RTID is the function RTE's statement-unique range-table identity, so
	// EXPLAIN names its columns (`s2.s2`) and counts it like any relation
	// (set_rtable_names covers function RTEs too). M0148-0001f.
	RTID int32
}

// UserSrfScan executes a user-defined SETOF SQL/plpgsql function in the FROM
// clause and emits each returned value as one output row. M0097-0153.
//
// RecordColumns are the columns of a function that returns record, from the
// column definition list. Such a function need not return a set; json_to_record
// and the like have a routine without a body.
type UserSrfScan struct {
	PlanCost
	RecordColumns []catalog.Column
	RTID          int32 // as in GenerateSeries

	pos     int
	Routine *catalog.Routine
	Args    []Expr
	// Alias is the FROM-clause alias; defaults to the lowercased function
	// name when not specified. Consumed by the EXPLAIN Function Scan label.
	Alias   string
	schema  Schema
	Row     bool // as in ScalarFuncScan
}

func (n *UserSrfScan) Pos() int       { return n.pos }
func (n *UserSrfScan) Output() Schema { return n.schema }

func (n *GenerateSeries) Pos() int       { return n.pos }
func (n *GenerateSeries) Output() Schema { return n.schema }

// GenerateSubscripts produces subscript integers 1..array_length for
// generate_subscripts(anyarray, dim[, reverse]) in the FROM clause. M0097-0117.
type GenerateSubscripts struct {
	pos      int
	ArrExpr  Expr
	Dim      Expr
	Reversed Expr // optional; nil = false
	// Alias is the FROM-clause alias; defaults to the function name when
	// not specified. Consumed by the EXPLAIN Function Scan label.
	Alias    string
	schema   Schema
}

func (n *GenerateSubscripts) Pos() int       { return n.pos }
func (n *GenerateSubscripts) Output() Schema { return n.schema }

// PgInputErrorInfo implements pg_input_error_info(value, type) as a
// set-returning function in the FROM clause. Returns 0 rows if the
// input is valid, or 1 row with (message, detail, hint, sql_error_code)
// if it is invalid. M0097-0003.
// FromUnnest expands an array expression into one row per element in the
// FROM clause: `FROM unnest(arr_expr) alias(col)`. M0097-0035.
// For multi-arg unnest: `FROM unnest(arr1, arr2, ...)`, ArrExprs holds each
// array and the schema has one column per array (NULL-padded ZIP semantics).
type FromUnnest struct {
	PlanCost
	// M0146-0005dr: this node's query-level initPlan cost.
	InitPlanCharge

	pos      int
	ArrExpr  Expr   // single-arg form (len(ArrExprs)==0)
	ArrExprs []Expr // multi-arg form (len>=2)
	// Alias is the FROM-clause alias; defaults to "unnest" when not
	// specified. Consumed by the EXPLAIN Function Scan label.
	Alias    string
	schema   Schema
	// FuncName and FuncArgs name the SQL function when the scan stands in for
	// one: FROM string_to_table(s, d) is unnest(string_to_array(s, d)) — the
	// same rows from text_to_table — and EXPLAIN prints `Function Scan on
	// string_to_table` with its own arguments. Empty for a plain unnest.
	// M0149-0001h1a78f.
	FuncName string
	FuncArgs []Expr
}

func (n *FromUnnest) Pos() int       { return n.pos }
func (n *FromUnnest) Output() Schema { return n.schema }

// OrdinalityWrap wraps a child FROM-clause SRF and appends a bigint ordinal
// column (1-based, named by OrdColName). Used by WITH ORDINALITY.
type OrdinalityWrap struct {
	pos        int
	Child      Node
	OrdColName string
	schema     Schema // child schema + ordinality column
}

func (n *OrdinalityWrap) Pos() int       { return n.pos }
func (n *OrdinalityWrap) Output() Schema { return n.schema }

// RowsFrom zips multiple FROM-clause SRFs side-by-side, NULL-padding the
// shorter ones. Used by `ROWS FROM(f1, f2, ...)`. Each entry in Funcs is a
// planned SRF node; the combined schema is the concatenation of all schemas.
type RowsFrom struct {
	pos    int
	Funcs  []Node // one per ROWS FROM entry
	schema Schema
}

func (n *RowsFrom) Pos() int       { return n.pos }
func (n *RowsFrom) Output() Schema { return n.schema }

type PgInputErrorInfo struct {
	pos    int
	Value  Expr
	Type   Expr
	schema Schema
}

// PgGetPublicationTables implements pg_get_publication_tables(VARIADIC text[])
// as a FROM-clause SRF. It walks the PubSub registry, filtering by the supplied
// publication-name list, and returns one row per (publication, table) pair.
// Used by libpqrcv's CREATE SUBSCRIPTION fetch_table_list probe (M0103-0008
// probe-survival). Composite-expansion of `(srf()).*` in scalar position is
// out of scope for this loop; callers must invoke this function from the FROM
// clause. The output schema mirrors upstream's return type as closely as
// possible without composite-type support: `(relid oid, attrs text, qual text)`.
type PgGetPublicationTables struct {
	pos    int
	Args   []Expr // raw VARIADIC argument list (text[] or text values)
	schema Schema
}

// ProjectSet evaluates a single set-returning function call per Child row
// and emits each row of its composite result as one output row.
//
// Currently implemented only for `pg_get_publication_tables`; SrfArgs are
// resolved Exprs whose ColumnRefs index into Child.Output(), so an
// `Aggregate → ProjectSet(srf(<agg-output-col>))` plan can spread the
// SRF's expansion of an aggregated text[] back over multiple rows.
//
// The output schema is the SRF's expanded composite (relid, attrs, qual
// for pg_get_publication_tables). M0103-0008 final sub-step.
// SrfCol describes one generate_series call in the SELECT target list
// for the SELECT-list SRF expansion mode of ProjectSet. M0097-0045.
type SrfCol struct {
	ColIdx int  // which output column this SRF fills
	Start  Expr // generate_series start arg
	Stop   Expr // generate_series stop arg
	Step   Expr // generate_series step arg (nil → step 1)
	Zone   Expr // generate_series time zone arg, or nil
	// Type is the series' type, from generateSeriesType.
	Type string
	// Wrapped marks an SRF that feeds an enclosing scalar expression (e.g.
	// `generate_series(1,n) % 4`). When true the executor writes the raw
	// per-step SRF value into the eval row at ColIdx (a temp slot beyond the
	// child width, NOT a visible output column) so the matching ProjectSet
	// wrapper expression can reference it via a ColumnRef. M0118-0008.
	Wrapped bool
}

// UnnestCol represents an unnest(array) SRF column in a SELECT list. M0097-0106.
type UnnestCol struct {
	ColIdx   int    // which output column this SRF fills
	ArrExpr  Expr   // the array argument
	CastType string // cast each element to this type (e.g. "int4"), empty=no cast. M0097-0035.
	// Wrapped: see SrfCol.Wrapped. M0118-0008.
	Wrapped bool
	// FuncName is the SQL function the unnest stands in for (splitTableFunc):
	// string_to_table is unnest(string_to_array(...)), and EXPLAIN prints it under its own
	// name with ArrExpr's arguments. "" for a plain unnest. M0149-0001h1a78f.
	FuncName string
	// ExplicitCast marks a CastType the SQL wrote over the unnest that
	// changes the element type (`unnest(a)::integer` over text[]) — PG
	// evaluates it in a Result above the ProjectSet. A CastType inferred
	// from the array's element type is not (M0148-0001i3).
	ExplicitCast bool
}

// RegexpMatchesCol describes one regexp_matches(string, pattern[, flags])
// call in the SELECT target list. Unlike UnnestCol (which flattens one
// array's elements one-per-row), each row's value here is a WHOLE match's
// capture-group array: one row per match when flags contains 'g', otherwise
// at most one row — mirroring regexp_matches' own SRF semantics (PG's
// setup_regexp_matches). The FROM-clause form (`FROM regexp_matches(...)`)
// is not covered by this — target-list only. M0122-0002 (regexp_matches-srf).
type RegexpMatchesCol struct {
	ColIdx      int  // which output column this SRF fills
	StringExpr  Expr // the subject string argument
	PatternExpr Expr // the regex pattern argument
	FlagsExpr   Expr // optional flags argument; nil when not given
	Collation   string // as in FuncCall
	// Wrapped: see SrfCol.Wrapped. M0149-0001h1a78.
	Wrapped bool
}

// SrfWrapper applies an enclosing scalar expression to a set-returning function
// nested inside a SELECT-list target (e.g. `generate_series(1,n) % 4`). Expr is
// the resolved target expression with the SRF call replaced by a ColumnRef that
// reads the SRF's expanded per-step value from the eval row; the result is
// written to output column OutCol. Without this, a SELECT-list SRF buried in an
// expression collapsed to a single scalar (the SRF's start value), silently
// dropping rows. M0118-0008.
type SrfWrapper struct {
	OutCol int  // visible output column to write
	Expr   Expr // wrapper expression referencing the SRF value via a ColumnRef
}

// UserSrfCol describes one user-defined SETOF SQL function call in the SELECT
// target list. The executor calls the function body and collects all rows.
// M0097-0020.
type UserSrfCol struct {
	ColIdx  int    // which output column this SRF fills
	FuncPos int    // source position for error reporting
	Args    []Expr // resolved argument expressions
	Routine *catalog.Routine
	// Wrapped: see SrfCol.Wrapped. M0149-0001h1a78.
	Wrapped bool
}

type ProjectSet struct {
	// M0146-0005dr: this node's query-level initPlan cost.
	InitPlanCharge

	pos     int
	Child   Node
	SrfName string
	SrfArgs []Expr
	schema  Schema
	// SELECT-list SRF mode (generate_series in target list). M0097-0045.
	// When non-empty, the operator expands the SRFs and zips them
	// together, repeating OtherExprs for each step. The output schema
	// covers both SRF and non-SRF columns.
	SrfCols           []SrfCol           // one per generate_series call in target list
	UnnestCols        []UnnestCol        // one per unnest(array) call in target list. M0097-0106.
	RegexpMatchesCols []RegexpMatchesCol // one per regexp_matches call in target list. M0122-0002.
	UserSrfCols       []UserSrfCol       // one per user-defined SETOF function call. M0097-0020.
	OtherExprs        []Expr             // non-SRF target expressions; nil slot = SRF slot
	// Wrappers hold enclosing scalar expressions over a nested SRF (e.g.
	// `generate_series(1,n) % 4`). When non-empty the executor builds a
	// per-step eval row of width EvalRowWidth (child row in [0:ChildWidth),
	// wrapped-SRF raw values in temp slots above) and evaluates each wrapper
	// against it. M0118-0008.
	Wrappers     []SrfWrapper
	ChildWidth   int // width of the child schema; base index of wrapped-SRF temp slots
	EvalRowWidth int // ChildWidth + number of wrapped SRFs (eval-row size)
	place        *evalPlace // as Project.place, for OtherExprs
	presorted    bool       // the rows are in the order of ORDER BY
	overSet      bool       // Child has the sets in the arguments of these (selectListSets)
}

func (n *ProjectSet) Pos() int       { return n.pos }
func (n *ProjectSet) Output() Schema { return n.schema }

func (n *PgGetPublicationTables) Pos() int       { return n.pos }
func (n *PgGetPublicationTables) Output() Schema { return n.schema }

func (n *PgInputErrorInfo) Pos() int       { return n.pos }
func (n *PgInputErrorInfo) Output() Schema { return n.schema }

// PgWalSummaryContents implements pg_wal_summary_contents(tli int8, start_lsn
// pg_lsn, end_lsn pg_lsn) as a FROM-clause SRF: one row per modified block of
// the named WAL summary file, plus one is_limit_block row per relation fork
// with a limit block (walsummaryfuncs.c). Args may be correlated against a
// FROM sibling (`FROM pg_available_wal_summaries() s,
// pg_wal_summary_contents(s.tli, s.start_lsn, s.end_lsn)`), bound per outer
// row like PgGetSequenceData. M0122-0009 S4a.
type PgWalSummaryContents struct {
	pos    int
	Args   []Expr
	schema Schema
}

func (n *PgWalSummaryContents) Pos() int       { return n.pos }
func (n *PgWalSummaryContents) Output() Schema { return n.schema }

// PgGetSequenceData implements pg_get_sequence_data(regclass) as a FROM-clause
// SRF. pg_dump's getSequences comma-joins it with pg_catalog.pg_sequence
// (`FROM pg_sequence, pg_get_sequence_data(seqrelid)`) to read each sequence's
// runtime (last_value int8, is_called bool). goopg's pg_sequence virtual view
// is empty (sequences are not surfaced in pg_class, so pg_dump never discovers
// one to dump), so this SRF is only ever planned, never executed over a
// non-empty left side — it always returns 0 rows. The correlated seqrelid
// argument is resolved against the lateral outer context so the comma-join
// binds as a LATERAL join (mirrors PgGetPublicationTables). M0110-0001
// (DU-002 slice 32).
type PgGetSequenceData struct {
	pos    int
	Args   []Expr
	schema Schema
}

func (n *PgGetSequenceData) Pos() int       { return n.pos }
func (n *PgGetSequenceData) Output() Schema { return n.schema }

// TSTokenType implements ts_token_type(parser_oid) as a FROM-clause SRF:
// (tokid int4, alias text, description text). pg_dump's dumpTSConfig issues
// `FROM pg_catalog.ts_token_type('%u'::oid) AS t` (a literal argument, not
// lateral) to resolve a pg_ts_config_map row's maptokentype back to its
// alias. goopg models only the one built-in "default" parser
// (catalog.DefaultTSParserOID), so the operator returns
// catalog.DefaultParserTokenTypes when Args[0] evaluates to that parser's
// OID, and 0 rows for any other input (including a user-defined parser,
// which cannot exist — CREATE TEXT SEARCH PARSER is unimplemented). DU-002
// slice 446 (M0119-0004).
type TSTokenType struct {
	pos    int
	Arg    Expr
	schema Schema
}

func (n *TSTokenType) Pos() int       { return n.pos }
func (n *TSTokenType) Output() Schema { return n.schema }

// PgAvailableWalSummaries implements pg_available_wal_summaries() as a
// FROM-clause SRF. Returns (tli int8, start_lsn pg_lsn, end_lsn pg_lsn)
// for each WAL summary file under pg_wal/summaries (GetWalSummaries).
// M0095-0002; real since M0122-0009 S4a.
//
// The same zero-argument node also carries pg_get_wal_summarizer_state()
// (Func set to that name): one row (summarized_tli int8, summarized_lsn
// pg_lsn, pending_lsn pg_lsn, summarizer_pid int4) from the running
// summarizer (walsummaryfuncs.c). M0122-0009 S4b.
type PgAvailableWalSummaries struct {
	pos    int
	Func   string // "" or "pg_available_wal_summaries", or "pg_get_wal_summarizer_state"
	schema Schema
}

func (n *PgAvailableWalSummaries) Pos() int       { return n.pos }
func (n *PgAvailableWalSummaries) Output() Schema { return n.schema }

// PgGetCatalogForeignKeys implements pg_get_catalog_foreign_keys() as a
// FROM-clause SRF. Returns one row per compiled-in system-catalog FK
// relationship (fktable regclass, fkcols text[], pktable regclass, pkcols
// text[], is_array bool, is_opt bool) — a static table mirroring PG's
// genbki-generated sys_fk_relationships[] (postgres/src/include/catalog/
// system_fk_info.h). Used by oidjoins.sql to self-check catalog FK
// integrity. M0134-0146.
type PgGetCatalogForeignKeys struct {
	pos    int
	schema Schema
}

func (n *PgGetCatalogForeignKeys) Pos() int       { return n.pos }
func (n *PgGetCatalogForeignKeys) Output() Schema { return n.schema }

// ScalarFuncScan returns a single row from a scalar function call used in
// the FROM clause (e.g. `FROM parse_ident(...) AS a`). The function result
// is returned as a single column named ColName with type ColType. M0097-0003.
type ScalarFuncScan struct {
	PlanCost
	pos    int
	Func   Expr
	schema Schema
	// Row says that the value is a row of the schema's columns.
	Row bool
}

func (n *ScalarFuncScan) Pos() int       { return n.pos }
func (n *ScalarFuncScan) Output() Schema { return n.schema }

// PgPartitionTree is a multi-row SRF plan node for pg_partition_tree and
// pg_partition_ancestors. It traverses the catalog partition hierarchy and
// returns one row per node (table or index). M0097-0023.
type PgPartitionTree struct {
	pos      int
	FuncName string // "pg_partition_tree" or "pg_partition_ancestors"
	Arg      Expr   // the input regclass expression
	schema   Schema
}

func (n *PgPartitionTree) Pos() int       { return n.pos }
func (n *PgPartitionTree) Output() Schema { return n.schema }

// PgOptionsToTable is the FROM-clause SRF plan node for
// pg_options_to_table(text[]). It parses each "name=value" (or bare "name")
// element of the option array into a row of (option_name text, option_value
// text); option_value is NULL when the element has no '='. Mirrors
// untransformRelOptions / pg_options_to_table in
// src/backend/foreign/foreign.c. DU-002 slice 17 (M0110-0001) — pg_dump's
// getForeignDataWrappers expands fdwoptions via this SRF.
type PgOptionsToTable struct {
	pos    int
	Arg    Expr // the input text[] expression
	schema Schema
}

func (n *PgOptionsToTable) Pos() int       { return n.pos }
func (n *PgOptionsToTable) Output() Schema { return n.schema }

// FromRegexpMatches is the FROM-clause SRF plan node for
// FROM regexp_matches(string, pattern[, flags]). Unlike RegexpMatchesCol
// (SELECT-list position), this produces its own range-table entry with a
// single text[] output column — one row per match when flags contains 'g',
// otherwise at most one row, zero rows on no match (matches PG's SRF
// row-count semantics, not the scalar fallback's NULL). M0122-0002 follow-up.
type FromRegexpMatches struct {
	pos         int
	StringExpr  Expr
	PatternExpr Expr
	FlagsExpr   Expr // nil when not given
	Collation   string // as in FuncCall
	schema      Schema
}

func (n *FromRegexpMatches) Pos() int       { return n.pos }
func (n *FromRegexpMatches) Output() Schema { return n.schema }

// FromRegexpSplitToTable is the FROM-clause SRF plan node for
// FROM regexp_split_to_table(string, pattern[, flags]). Unlike
// FromRegexpMatches, output is a single plain text column (one row per
// substring produced by splitting on the pattern) — mirrors PG's
// regexp_split_to_table / build_regexp_split_result. N matches produce N+1
// rows, always (the 'g' flag is rejected up front, then glob=true is forced
// internally per postgres/src/backend/utils/adt/regexp.c:1748-1797). M0134-0070
// Round D.
type FromRegexpSplitToTable struct {
	pos         int
	StringExpr  Expr
	PatternExpr Expr
	FlagsExpr   Expr // nil when not given
	Collation   string // as in FuncCall
	schema      Schema
}

func (n *FromRegexpSplitToTable) Pos() int       { return n.pos }
func (n *FromRegexpSplitToTable) Output() Schema { return n.schema }

// VerifyHeapam is the FROM-clause SRF plan node for amcheck's
// verify_heapam(regclass, ...) — slice S3 of docs/design/0110-0008. It carries
// the relation argument plus the optional startblock / endblock block-range
// arguments; the executor op resolves the relation, walks its heap blocks
// through the committed internal/amcheck engine (VerifyHeapRelation), and emits
// one (blkno, offnum, attnum, msg) row per structural-corruption finding. The
// SRF arguments on_error_stop and skip are accepted by the parser but have no
// effect. M0110-0003.
type VerifyHeapam struct {
	pos        int
	Arg        Expr // the regclass relation argument (required)
	CheckToast Expr // check_toast bool (optional, nil = false)
	StartBlock Expr // startblock int8 (optional, nil = whole relation)
	EndBlock   Expr // endblock int8 (optional, nil = whole relation)
	schema     Schema
}

func (n *VerifyHeapam) Pos() int       { return n.pos }
func (n *VerifyHeapam) Output() Schema { return n.schema }

// Insert — writes rows from Source into Table. ColumnIndex maps each
// source column to a target heap-tuple ordinal; columns not listed
// receive NULL (or their declared default once defaults are wired).
//
// OnConflict carries the resolved `ON CONFLICT …` action (M0017-0002).
// nil for a plain INSERT — every existing test path keeps that
// nil-default. Non-nil for the upstream-compatible UPSERT shape.
type Insert struct {
	planPermissions
	pos             int
	Table           *catalog.Table
	Source          Node
	ColumnIndex     []int
	OnConflict      *OnConflictPlan
	Returning       []Expr // per-target RETURNING expressions (nil = no RETURNING)
	ReturningSchema Schema // output schema when Returning is non-nil
	// Uncertain are the columns that get values which are not coerced to their
	// type (assigner.uncertain).
	Uncertain []int
	// OldNewAt is where RETURNING finds the old and then the new row of the
	// target, each with its ctid as last column; 0 if it names neither.
	OldNewAt int
	// OldNewNames are the names that RETURNING has for them.
	OldNewNames [2]string
	// RTID and Alias are those of the target in the range table.
	RTID  int32
	Alias string
	// omitted are the defaults, by column, of those that Source does not have.
	// Only EXPLAIN (VERBOSE) has them; the executor evaluates its own.
	omitted map[int]Expr

	// ViewCheckNames are the views whose conditions ViewCheckQual joins with AND,
	// the last operand being that of the last one.
	// ViewCheckQual/ViewCheckNames are set when this INSERT's original target
	// was a `WITH CHECK OPTION` view that was rewritten onto Table (its
	// auto-updatable base relation, see viewAutoUpdatableChain). The executor
	// evaluates ViewCheckQual against each finalized row and raises 44000
	// ("new row violates check option for view") when it isn't true — mirrors
	// execMain.c's WCO_VIEW_CHECK. nil when the target wasn't a CHECK OPTION
	// view. M0119-0004 slice-365 follow-up.
	ViewCheckQual  Expr
	ViewCheckNames []string

	// Foreign is set if Table is a foreign table (foreignmodify.go).
	Foreign *ForeignTarget
	// CheckRole is ForeignTarget.PrivilegeCheckRole for rows that are routed
	// to foreign partitions.
	CheckRole    uint32
	CheckRoleSet bool
}

func (n *Insert) Pos() int       { return n.pos }
func (n *Insert) Output() Schema { return n.ReturningSchema }

// LockStrength enumerates the row-locking strength a SELECT
// requested via FOR UPDATE / FOR SHARE. Mirrors upstream's
// LockClauseStrength enum (parsenodes.h). The zero value is
// reserved for "no lock" — Stage A only emits the two upstream-
// canonical strengths goopg's parser accepts (M0021-0001).
type LockStrength int

const (
	// LockStrengthForUpdate — `FOR UPDATE`. Write-intent row
	// lock. Mirrors upstream's LCS_FORUPDATE.
	LockStrengthForUpdate LockStrength = iota + 1
	// LockStrengthForShare — `FOR SHARE`. Read-intent row lock.
	// Mirrors upstream's LCS_FORSHARE.
	LockStrengthForShare
	// LockStrengthForNoKeyUpdate — `FOR NO KEY UPDATE`. Weaker write-intent
	// lock; v0 maps to ForUpdate (M0096-0004 — key-level modes out of scope).
	LockStrengthForNoKeyUpdate
	// LockStrengthForKeyShare — `FOR KEY SHARE`. Weaker read-intent lock;
	// v0 maps to ForShare (M0096-0004 — key-level modes out of scope).
	LockStrengthForKeyShare
)

// LockWaitPolicy enumerates how a row-locking clause should
// behave when a target row is already locked by another
// transaction. Stage A executor only honors LockWaitBlock;
// LockWaitNoWait / LockWaitSkipLocked stay deferred to
// M0021-0003 but are carried through the plan node so the
// executor can branch on them once support lands.
type LockWaitPolicy int

const (
	LockWaitBlock      LockWaitPolicy = iota // wait for contention
	LockWaitNoWait                           // NOWAIT — fail with 55P03
	LockWaitSkipLocked                       // SKIP LOCKED — drop row
)

// LockedRel is the per-relation locking intent the planner
// resolved from a SELECT's `FOR UPDATE / FOR SHARE [OF …]`
// tail. One LockedRel per FROM-clause range variable in the
// effective target set; multiple clauses may produce duplicate
// entries today (Stage A executor will merge under a
// strongest-wins rule when it lands).
type LockedRel struct {
	Table      *catalog.Table
	Alias      string // FROM-clause alias for diagnostics; empty when bare table
	Strength   LockStrength
	WaitPolicy LockWaitPolicy
	// ColOffset is the first output-column index of this relation in the
	// SELECT result schema. Set by resolveLockedRels from rangeBinding.offset
	// so the executor can merge EPQ-refetched values at the correct position
	// even when the locked table is not the leftmost in the join (M0100-0010).
	ColOffset int
	// RowMarkId is a 1-based statement-local rowmark identifier (PG's
	// rowmarkId). Assigned sequentially by resolveLockedRels. Used by the
	// executor to locate the junk ctid column in the child row.
	// M0128-P6.1 resjunk-ctid rowmark.
	RowMarkId int
	// RTID is that of the relation, to find its scans with.
	RTID int32
	// Leaves are the tables whose rows the plan returns for the relation: its
	// members if it stands for an Append. Then the row of the child has the OID
	// of its table in the junk column TableoidName, if there are several.
	Leaves []*catalog.Table
	// CtidResno is the column index of the resjunk ctid attribute in the
	// child plan's output row. Set at plan-build time when the ctid column
	// is appended to the scan's schema; lockRowsOp reads the TID from the
	// row at this position rather than from the walker/side-channel. -1
	// when not yet wired (the executor falls back to the walker path).
	// M0128-P6.1 resjunk-ctid rowmark.
	CtidResno int
	// ColPos, when non-nil, is the exact position of each of this relation's
	// columns in the LockRows child's output row — resolved by
	// (Name, SourceTableIdx) identity after ctid injection. ColOffset+i only
	// coincides with it when the child row is the FROM-order merged row; a
	// top Project may subset or reorder. nil → executor uses ColOffset+i.
	// M0143-0009.
	ColPos []int
}

// LockRows is the upstream-shape wrapper that adds row-lock
// acquisition over its child SELECT plan. Mirrors upstream's
// LockRows operator (createplan.c). The planner emits one
// LockRows at the top of the plan tree when the SELECT carries
// any locking clause; pre-M0021 SELECTs never see this node.
//
// Output schema is the child's schema with resjunk ctid columns
// stripped — callers see only the user-visible columns.
type LockRows struct {
	PlanCost
	// M0146-0005dr: this node's query-level initPlan cost.
	InitPlanCharge

	pos   int
	Child Node
	Locks []LockedRel

	// NumCtidCols is the number of resjunk ctid columns appended to the
	// child's output (one per locked relation with a wired CtidResno).
	// Output() strips these trailing columns so callers see only the
	// user-visible projection. The executor trims the ctid columns from
	// returned rows. M0128-P6.1 resjunk-ctid rowmark.
	NumCtidCols int

	// Recheck says that the child can be computed again for one combination of
	// rows (EvalPlanQual): each of its scans has a last column that identifies
	// or copies its row, and the child's output has all of these.
	Recheck bool

	// members has the RTID of the inheritance parent for those of the scans of
	// its members, for EXPLAIN. rowTypes has the name of the partitioned table for
	// the scans of its partitions, tree the target of the UPDATE or DELETE that
	// the plan is for.
	members  map[int32]int32
	rowTypes map[int32]string
	tree     *ModifyTree
}

func (n *LockRows) Pos() int { return n.pos }

// Output returns the user-visible schema (child schema with resjunk ctid
// columns stripped at their real positions — a ctid injected into a
// non-rightmost leaf sits mid-row, not at the tail; M0143-0009). When no
// ctid columns are wired this is identical to Child.Output(). The trailing
// NumCtidCols convention remains as a fallback for hand-built plans whose
// schema carries no Resjunk marks. M0128-P6.1 resjunk-ctid rowmark.
func (n *LockRows) Output() Schema {
	child := n.Child.Output()
	hasJunk := false
	for _, c := range child {
		if c.Resjunk {
			hasJunk = true
			break
		}
	}
	if hasJunk {
		out := make(Schema, 0, len(child))
		for _, c := range child {
			if !c.Resjunk {
				out = append(out, c)
			}
		}
		return out
	}
	if n.NumCtidCols == 0 {
		return child
	}
	if n.NumCtidCols >= len(child) {
		return Schema{}
	}
	return child[:len(child)-n.NumCtidCols]
}

// OnConflictAction enumerates the resolved conflict action — mirrors
// the parser's parser.OnConflictAction enum, but the analyzer-only
// `OnConflictNone` placeholder doesn't appear here because the
// planner only produces nodes for actual clauses.
type OnConflictAction int

const (
	// OnConflictActionNothing — `DO NOTHING`. The executor skips
	// the row when any conflict on ArbiterIndex is detected (or
	// any unique index, when ArbiterIndex == nil for the
	// no-target form).
	OnConflictActionNothing OnConflictAction = iota
	// OnConflictActionUpdate — `DO UPDATE SET … [WHERE …]`. The
	// executor reads the conflicting tuple, evaluates UpdateSet
	// (and optional UpdateWhere) against a row exposing both the
	// existing tuple (output indices 0..N-1) and the inserted
	// tuple (output indices N..2N-1; addressed as `excluded.col`
	// in user SQL), and writes the result back.
	OnConflictActionUpdate
)

// OnConflictPlan is the resolved planner-side state for an
// `INSERT … ON CONFLICT …` clause. Mirrors upstream's
// OnConflictExpr (parsenodes.h) at the level of detail goopg's
// executor needs.
type OnConflictPlan struct {
	Action OnConflictAction

	// ArbiterIndex is the resolved unique/primary index that
	// arbitrates conflict detection. Non-nil for any ON CONFLICT
	// (cols) form; nil only for the bare `ON CONFLICT DO NOTHING`
	// shape (no-target — executor must check every unique index).
	ArbiterIndex *catalog.Index

	// ExclusionArbiter is the arbiter instead of ArbiterIndex if it is the index
	// of an EXCLUDE constraint that has no keys to be probed with.
	ExclusionArbiter *catalog.Index

	// AllArbiters is ON CONFLICT DO NOTHING without a target: a conflict on any
	// unique index skips the row, not only one on ArbiterIndex. M0149-0124.
	AllArbiters bool

	// ArbiterColumns are the column ordinals on Table.Columns that
	// match ArbiterIndex.Columns in catalog order. Same length as
	// ArbiterIndex.Columns when ArbiterIndex != nil; nil otherwise.
	// Useful at runtime so the executor can extract the conflict
	// key from the inserted-row tuple without re-doing a name
	// lookup. For expression-based index columns, the corresponding
	// entry is -1 and ArbiterExprs[i] holds the expression to evaluate.
	ArbiterColumns []int

	// ArbiterExprs is parallel to ArbiterColumns. For expression-based
	// arbiter columns (ArbiterColumns[i] == -1), ArbiterExprs[i] is the
	// resolved planner expression to evaluate against the inserted row.
	// nil for plain column-reference arbiter columns.
	ArbiterExprs []Expr

	// UpdateSet is parallel to Table.Columns: nil means "leave the
	// existing value alone", non-nil is an Expr to evaluate
	// against the merged target+excluded row at conflict time.
	// Only populated when Action == OnConflictActionUpdate.
	UpdateSet []Expr
	Uncertain []int // as in Insert

	// UpdateWhere is the optional predicate from `DO UPDATE SET …
	// WHERE …`. nil when absent. Evaluated against the same
	// target+excluded row; rows whose predicate evaluates false
	// are left unchanged (no DO NOTHING fallback — matches
	// upstream's silent-skip rule).
	UpdateWhere Expr
}

// Update — overwrites visible rows of Table with Set assignments.
// Set is parallel to the table's columns: nil entries leave the
// existing value alone; non-nil entries are evaluated against the
// child's rows.
//
// When FromScans is non-empty (UPDATE … FROM …, M0097-0065) the
// executor performs a nested-loop cross-product between the target
// table scan and the FROM tables, applying the predicate to the
// combined row. The FromSchema field holds the concatenated schema
// of all FROM tables so the executor can allocate the right row size.
type Update struct {
	InitPlanCharge
	pos             int
	Table           *catalog.Table
	Child           Node
	Only            bool   // UPDATE ONLY <table> — skip inheritance/partition children
	CurrentOf       string // the cursor of WHERE CURRENT OF
	Set             []Expr // len == len(Table.Columns)
	Uncertain       []int  // as in Insert
	Returning       []Expr // per-target RETURNING expressions (nil = no RETURNING)
	ReturningSchema Schema // output schema when Returning is non-nil
	// OldNewAt is where RETURNING finds the old and then the new row of the
	// target, each with its ctid as last column; 0 if it names neither.
	OldNewAt int
	// OldNewNames are the names that RETURNING has for the two.
	OldNewNames [2]string
	// Alias is the name of Table in the statement, if it has one.
	Alias string
	// UPDATE … FROM (M0097-0065): additional source tables.
	// When non-empty the executor iterates all FROM tables as a nested
	// loop cross-product against the target scan and applies FromPred
	// as JoinQuals divides it (which may reference both target and FROM columns) to select
	// matching rows. Set expressions are also evaluated against the
	// combined (target ++ from...) row.
	FromScans  []Node // one per FROM table (may be SeqScan or subquery node)
	FromSchema Schema // combined schema of all FROM tables
	FromPred   Expr   // WHERE predicate over combined row (nil = no filter)

	// ViewCheckQual/ViewCheckNames — see Insert.ViewCheckQual. Evaluated
	// against the post-SET row before it is written back.
	ViewCheckQual  Expr
	ViewCheckNames []string

	// Foreign is as in Insert. Set and the From fields are empty then.
	Foreign *ForeignTarget

	// Tree is set if there are foreign tables below Table. Child computes the new
	// values then, and Set only says which columns have one.
	Tree *ModifyTree
}

func (n *Update) Pos() int       { return n.pos }
func (n *Update) Output() Schema { return n.ReturningSchema }

// Delete — marks the visible rows of Table that survive the child's
// filter as dead.
type Delete struct {
	InitPlanCharge
	pos             int
	Table           *catalog.Table
	Child           Node
	Only            bool   // DELETE FROM ONLY <table> — skip inheritance/partition children
	CurrentOf       string // the cursor of WHERE CURRENT OF
	Returning       []Expr
	ReturningSchema Schema
	// OldNewAt is where RETURNING finds the old and then the new row of the
	// target, each with its ctid as last column; 0 if it names neither.
	OldNewAt int
	// OldNewNames and Alias are as in Update.
	OldNewNames [2]string
	Alias       string
	// DELETE … USING (M0097-0076): additional source tables.
	// Same semantics as Update.FromScans: when non-empty the executor
	// iterates all USING tables as a nested-loop cross-product against
	// the target scan and applies UsingPred (which may reference both
	// target and USING columns) to select matching victim rows.
	// RETURNING may reference USING columns via the combined row.
	UsingScans  []Node // one per USING table (may be SeqScan or subquery node)
	UsingSchema Schema
	UsingPred   Expr

	// Foreign and Tree are as in Update.
	Foreign *ForeignTarget
	Tree    *ModifyTree
}

func (n *Delete) Pos() int       { return n.pos }
func (n *Delete) Output() Schema { return n.ReturningSchema }

// ── Merge plan node (M0096-0010) ─────────────────────────────────────────────

// MergeActionKind mirrors parser.MergeActionKind without importing the parser.
type MergeActionKind int

const (
	MergeActionUpdate MergeActionKind = iota + 1
	MergeActionDelete
	MergeActionInsert
	// MergeActionDoNothing — WHEN … THEN DO NOTHING. M0097-0016.
	MergeActionDoNothing
)

// MergeWhenClause is the planned form of one WHEN arm.
type MergeWhenClause struct {
	Matched   bool
	BySource  bool // true for WHEN NOT MATCHED BY SOURCE. M0100-0007.
	Condition Expr // nil when no AND condition
	Action    MergeActionKind

	// UPDATE: parallel to target columns (nil = keep existing).
	UpdateSet []Expr

	// INSERT: InsertExprs are evaluated at runtime, as Condition, against the row of
	// target and source; that of the target is NULL.
	// InsertColIdx maps them to target column ordinals (same length). The
	// planner appends resolved DEFAULT expressions for DEFAULT markers and
	// omitted columns; a column missing from InsertColIdx is filled by the
	// executor as omitted (NULL, serial/identity nextval, generated value).
	// M0146-0075.
	InsertExprs  []Expr
	InsertColIdx []int

	Uncertain []int // as in Insert
}

// Merge is the plan node for MERGE INTO target USING source ON cond WHEN ….
// Source is the planned USING clause. Target is the merge-target table.
type Merge struct {
	planPermissions
	pos             int
	Target          *catalog.Table
	Only            bool // MERGE INTO ONLY
	Source          Node // USING clause scan, or with Tree the join of target and source
	Tree            *ModifyTree
	// SourceMarks are the columns of the join of which one is not NULL if it has a row of
	// the source. nil if each row has one.
	SourceMarks []int
	// A target that a view names: what its row has to meet to be one, and the
	// view's check of a new row. TargetRows is set if Target is a view with
	// INSTEAD OF triggers.
	TargetQual, ViewCheckQual Expr
	ViewCheckNames            []string
	TargetRows                Node
	On              Expr // join condition (source cols at offset len(Target.Columns))
	Clauses         []*MergeWhenClause
	Returning       []Expr // RETURNING expressions (nil if absent)
	ReturningSchema Schema // output schema when Returning != nil
	OldNewAt        int    // as Insert.OldNewAt
	// CheckRole is Insert.CheckRole.
	CheckRole    uint32
	CheckRoleSet bool
}

// TargetCondition is what a row of a partitioned target has to meet to be changed:
// the condition of a view, and ON unless rows that do not match are changed too.
func (n *Merge) TargetCondition() Expr {
	if n.Target.PartitionMethod == "" {
		return nil
	}
	if slices.ContainsFunc(n.Clauses, func(c *MergeWhenClause) bool { return !c.Matched && c.BySource }) {
		return n.TargetQual
	}
	var conds []Expr
	for _, e := range []Expr{n.TargetQual, n.On} {
		if e != nil {
			conds = append(conds, e)
		}
	}
	return combineAnd(conds)
}

// UpdateAction and DeleteAction are the UPDATE of a WHEN clause, and the DELETE,
// as statements on the target. Their expressions read the rows of target and
// source together, as those of UPDATE ... FROM.
func (n *Merge) UpdateAction(c *MergeWhenClause) *Update {
	return &Update{pos: n.pos, Table: n.Target, Only: n.Only, Set: c.UpdateSet, Uncertain: c.Uncertain, ViewCheckQual: n.ViewCheckQual, ViewCheckNames: n.ViewCheckNames}
}

func (n *Merge) DeleteAction() *Delete {
	return &Delete{pos: n.pos, Table: n.Target, Only: n.Only}
}

func (n *Merge) Pos() int       { return n.pos }
func (n *Merge) Output() Schema { return n.ReturningSchema }

// DDL — passes the original parser DDL statement through to the
// executor's DDL path. The planner doesn't decompose DDL further in
// v0; the catalog is mutated as the executor runs the statement.
type DDL struct {
	pos  int
	Stmt parser.Stmt
}

func (n *DDL) Pos() int       { return n.pos }
func (n *DDL) Output() Schema { return nil }

// Transaction — BEGIN / COMMIT / ROLLBACK / SAVEPOINT / RELEASE / ROLLBACK TO.
type TransactionVerb int

const (
	TxBegin TransactionVerb = iota
	TxCommit
	TxRollback
	TxSavepoint  // SAVEPOINT name
	TxRelease    // RELEASE [SAVEPOINT] name
	TxRollbackTo // ROLLBACK TO [SAVEPOINT] name
)

type Transaction struct {
	pos            int
	Verb           TransactionVerb
	Name           string // savepoint name for TxSavepoint / TxRelease / TxRollbackTo
	IsolationLevel string // for TxBegin: "read committed", "repeatable read", etc.; "" = session default
	ReadOnly       bool   // for TxBegin: true when BEGIN/START TRANSACTION READ ONLY
	ReadWrite      bool   // for TxBegin: true when BEGIN/START TRANSACTION READ WRITE (M0149-0009a)
	Deferrable     bool   // for TxBegin: true when BEGIN/START TRANSACTION DEFERRABLE
	NotDeferrable  bool   // for TxBegin: NOT DEFERRABLE was given
	Start          bool   // for TxBegin: START TRANSACTION
	Chain          bool   // for TxCommit, TxRollback: AND CHAIN
}

func (n *Transaction) Pos() int       { return n.pos }
func (n *Transaction) Output() Schema { return nil }

// Utility — VACUUM / ANALYZE / SHOW / SET / RESET; carries the
// original parser statement.
type Utility struct {
	pos  int
	Stmt parser.Stmt
}

func (n *Utility) Pos() int { return n.pos }
func (n *Utility) Output() Schema {
	switch stmt := n.Stmt.(type) {
	case *parser.ShowStmt:
		if stmt.All {
			// PG: `SHOW ALL` is name/setting/description (guc.c
			// ShowAllGUCConfig) — the third column was missing
			// (review/260831-2 EO2-8).
			return Schema{
				{Name: "name", Type: catalog.Type{Name: "text"}},
				{Name: "setting", Type: catalog.Type{Name: "text"}},
				{Name: "description", Type: catalog.Type{Name: "text"}},
			}
		}
		// GetPGVariableResultDesc (guc_funcs.c) names the column after the
		// parameter's own spelling, not the identifier as typed (`SHOW
		// datestyle` prints `DateStyle`), as the simple-query fast path
		// already did.
		return Schema{{Name: misc.CanonicalGUCName(stmt.Name), Type: catalog.Type{Name: "text"}}}
	}
	return nil
}

// Checkpoint — `CHECKPOINT`. Distinct from Utility because it has
// real side-effects (synchronous flush + WAL marker), wired through
// executor.Context.Checkpointer.
type Checkpoint struct{ pos int }

func (n *Checkpoint) Pos() int       { return n.pos }
func (n *Checkpoint) Output() Schema { return nil }

// Call — `CALL proc(...)`. Holds the parsed call statement so the
// executor can resolve and execute the procedure.
type Call struct {
	pos  int
	Stmt *parser.CallStmt
	// Func has a value for every parameter, in order.
	Func *FuncCall
}

func (n *Call) Pos() int       { return n.pos }
func (n *Call) Output() Schema { return nil }

// Explain — `EXPLAIN <stmt>`. Wraps the planned inner node so
// the executor can render it as a single-column QUERY PLAN
// text result-set without re-running planning. The Options
// field carries the parsed EXPLAIN flags (M0018-0001) — the
// executor consults Format / Verbose to switch between TEXT /
// JSON / verbose-mode rendering. Zero-value Options preserves
// the pre-M0018 bare-EXPLAIN behaviour.
type Explain struct {
	planPermissions
	pos     int
	Options parser.ExplainOptions
	Child   Node
	// PlanningNs is the wall time the planner spent on Child, the figure
	// EXPLAIN ANALYZE prints as "Planning Time" — PG's ExplainOneQuery
	// times pg_plan_query alone (explain.c:350-356) (M0122-0019).
	PlanningNs int64
	// RtableSize is the explained statement's range-table size (PG's
	// es->rtable_size), counting RTEs that left no plan node — a pulled-up
	// or stripped subquery, a view, a removed join. EXPLAIN qualifies
	// upper-node columns when it exceeds 1. Zero means unknown: the renderer
	// then counts the relations visible in the plan.
	RtableSize int
}

func (n *Explain) Pos() int { return n.pos }
func (n *Explain) Output() Schema {
	return Schema{SchemaColumn{Name: "QUERY PLAN", Type: catalog.Type{Name: "text"}}}
}

// CopyDirection records whether the COPY moves data into or out of
// the table. Mirrors parser.CopyDirection so the executor doesn't
// need to import the parser package directly.
type CopyDirection int

const (
	CopyFrom CopyDirection = iota
	CopyTo
)

// CopyEndpoint discriminates the source/sink. v0 implements
// stdin/stdout end-to-end and parses file/PROGRAM into stable
// "feature_not_supported" errors at execute time.
type CopyEndpoint int

const (
	CopyEndpointStdin CopyEndpoint = iota
	CopyEndpointStdout
	CopyEndpointFile
	CopyEndpointProgram
)

// Copy — `COPY (table [(cols)] | (query)) {FROM|TO} {endpoint} [opts]`.
//
// Exactly one of Table/Query is set. ColumnIndex lists table column
// ordinals for the table-form COPY; for query-form COPY TO it's nil
// (the schema comes from Query.Output()). Options is a passthrough
// of the parser option list — execute-time interpretation is
// centralised in the executor so the wire layer doesn't have to
// agree on a normalisation path.
type Copy struct {
	planPermissions
	pos         int
	Direction   CopyDirection
	Table       *catalog.Table
	ColumnIndex []int
	Query       Node
	Endpoint    CopyEndpoint
	Filename    string
	Options     []parser.CopyOption
	// Where is the WHERE of COPY FROM, over the columns of Table.
	Where         Expr
	WhereVolatile bool
	schema        Schema
}

func (n *Copy) Pos() int       { return n.pos }
func (n *Copy) Output() Schema { return n.schema }

// SetOp represents a UNION / INTERSECT / EXCEPT set operation, with an
// optional ALL modifier. UNION ALL streams the two children back-to-back;
// all other variants buffer and apply multiset semantics in the executor
// (operators_setop.go). M0097-0024.
type SetOp struct {
	// M0146-0005dr: this node's query-level initPlan cost.
	InitPlanCharge

	// PlanCost carries the chosen path's cost and rows (plancost.go,
	// M0146-0005bj), so EXPLAIN prints them instead of the legacy estimate.
	PlanCost
	// setOpBranchTag: M0144-0003b-1 — set when this node is what
	// `createSetOpPaths` returned for a set operation, so the next link of a
	// left-deep UNION ALL chain can reach that link's SETOP rel
	// (setopbranchrel.go).
	setOpBranchTag
	// searchedTree: a partitionwise join's Append (M0148-0001c3a9) can be
	// the root the PG-shaped search returns (searchedtree.go).
	searchedTree
	pos   int
	Left  Node
	Right Node
	// pinnedSchema is the written first arm's output, kept when
	// createSetOpPaths swaps an INTERSECT's inputs (M0146-0005r): the set
	// operation's column names come from the leftmost SELECT whichever
	// input runs on the left. nil means "Left's output".
	pinnedSchema Schema
	// TlistTypesDiffer records that this link's two branches did NOT have
	// identical output types BEFORE setOpUnifyBranches coerced them —
	// upstream's `tlist_same_datatypes` (tlist.c:257) answered false, which
	// makes `is_simple_union_all_recurse` (prepjointree.c:2258) refuse to
	// flatten the union into an appendrel. It is recorded here because the
	// pre-cast types exist only at the moment of unification: afterwards
	// every branch schema agrees by construction, so a post-cast check is a
	// tautology.
	//
	// The polarity is deliberate. The zero value means "no known
	// difference", so the construction sites that do not set it — the
	// partition/inheritance fan-outs, which build *SetOp{All: true} as PG
	// APPENDRELS rather than set operations — keep their behaviour exactly.
	// Only the genuine set-operation site sets it, and only when the types
	// really differ. M0145-0004.
	TlistTypesDiffer bool
	// appendRel / appendMemberLeft / appendMemberRight stamp a link of an
	// appendrel's UNION ALL chain (M0146-0093): the shared label, and the
	// 1-based member number of a side that is a member PG keeps as a
	// subquery RTE (0 otherwise). The stamps ride every copy of the link
	// (createSetOpPlan copies the spec) so wrapAppendRelMembers can give
	// those members their "*SELECT* n" SubqueryScan on the finished plan.
	appendRel         *appendRelLabel
	appendMemberLeft  int
	appendMemberRight int
	// pulledUp says of each side that it is a member of the appendrel without a
	// query level of its own.
	pulledUp [2]bool
	grouping *Aggregate // see noteGrouping
	// ordered says that the rows of the members one after the other are in an
	// order that the plan relies on, so that no member can run ahead.
	ordered bool
	// UnionDistinctInput marks a UNION ALL link of the chain a UNION
	// (distinct) folds its branches into (M0141-S2b-4a/4b). PG plans that
	// input inside generate_union_paths, never as an appendrel, so only the
	// PURE parallel Append arm applies to it (every child partial), even when
	// the union sits in a nested scope where goopg otherwise files the mixed
	// arm on an appendrel's behalf (addPartialSetOpPath).
	UnionDistinctInput bool
	// MergeKeys, when non-empty on a UNION ALL link, makes the link an
	// ORDER-PRESERVING merge of its two inputs, each already sorted on these
	// keys (M0141-S2b-4c). A left-deep chain of such links is PG's Merge
	// Append (create_merge_append_path, pathnode.c; nodeMergeAppend.c): the
	// merge of sorted streams stays sorted, and EXPLAIN renders the chain as
	// one `Merge Append` with its `Sort Key:`. Built only serially, never
	// under a Gather.
	MergeKeys []SortKey
	// RTID / AppendRelName name the inheritance parent an appendrel chain
	// stands for — PG's Append/MergeAppend `apprelids`, which
	// ExplainPreScanNode adds to rels_used so set_rtable_names names the
	// parent RTE before its children (`Sort Key: minmaxtest.f1` over
	// `minmaxtest minmaxtest_1`, …). Set only on the TOP link of the chain
	// built by the min/max appendrel rewrite (M0148-0001c); 0 / "" leave the
	// node nameless, as every other construction site does.
	RTID          int32
	AppendRelName string
	// partScheme is the partitioned parent's scheme and PartitionDesc-ordered
	// partitions when this chain is a one-level partitioned table's
	// appendrel (M0148-0001c3a9 slice 2, partscheme.go); nil otherwise.
	partScheme *partScheme
	// subpartRTIDs maps each intermediate (sub-partitioned) partition of
	// this appendrel to the RTID expand_partitioned_rtentry gives it, for a
	// nested Merge Append that names it (M0148-0001c3a8c).
	subpartRTIDs map[uint32]int32
	// partitioned is what this chain scans if that is a partitioned table.
	partitioned *partitionedRel
	// memberOf is set on the top link of an Append that has the partitions of
	// several tables as its members: for each of AppendMembers its table, or nil.
	memberOf []*partitionedRel
	// Prune is set on the top link if members can be left out at run time.
	Prune *PartitionPrune
	// SubplansRemoved is, in the plan that EXPLAIN shows, the number of members
	// that pruning has removed from the links up to here. removed are the sides
	// of this one.
	SubplansRemoved int
	removed         [2]bool
	// SubpartitionMerge marks the Merge Append of a sub-partitioned member
	// under its parent's ordered Append. Its RTID names the intermediate
	// partition (apprelids), but its Sort Key deparses through its first
	// subplan, as set_deparse_plan resolves an Append's Vars
	// (`mcrparted_7.a` under the `mcrparted_6` merge). M0148-0001c3a8c.
	SubpartitionMerge bool
	// PartitionwiseParents, on the Append of a partitionwise join's child
	// joins, are the two partitioned appendrels the join replaced — PG's
	// Append apprelids, the parent RTEs EXPLAIN names before the children
	// and deparses the Append's columns with (M0148-0001c3a9).
	PartitionwiseParents []*SetOp
	// KeysOf is the branch of a UNION that this Merge Append reads in order, as it
	// was planned without an order: EXPLAIN shows the keys as its columns.
	KeysOf Node
	// Op is the set-operation kind (UNION / INTERSECT / EXCEPT).
	// The zero value (parser.SetOpUnion) keeps the implicit
	// partition/inheritance UNION ALL construction sites working
	// without an explicit Op assignment.
	Op  parser.SetOpType
	All bool
	// LeftNonPartial / RightNonPartial mark a branch as CLAIMED-WHOLE
	// under a parallel-aware SetOp (PG's pa_nonpartial_subpaths,
	// M0140-0006c-3): the branch is not split by block claim — one
	// participant wins a CAS and drains it serially. Stamped by
	// createSetOpPlan from the Path's SetOpLeftNonPartial/
	// SetOpRightNonPartial; false everywhere else, including the
	// serial path and the pure-partial path, both of which attach
	// ordinary per-branch claim state. The plan-tree walks
	// (stampParallelScan, drivingScan) skip a marked branch — its
	// driving scan is never claimed and stays .Parallel = false.
	LeftNonPartial  bool
	RightNonPartial bool
	// ParallelAware is PG's `Plan.parallel_aware` (explain.c:1630's generic
	// "Parallel " prefix rule), stamped by createSetOpPlan from the PATH's
	// own flag — true exactly when the node was built from a partial
	// PathSetOp (addPartialSetOpPath), i.e. when it is the Append under a
	// Gather whose branches the workers partition. It is render state only:
	// the executor's claim wiring keys off LeftNonPartial/RightNonPartial
	// and the claim sets, not this flag. StripGather's inverse walk
	// (unstampParallelScan) clears it together with the scan labels when a
	// plan loses its Gather post-cache — a "Parallel Append" with no Gather
	// above it would claim a parallelism the executor will not run.
	// M0145-0004a.
	ParallelAware bool
	// appendArms is plan-construction scratch (M0146-0005ac): the flattened,
	// already-ordered arms of the parallel Append this link tops, each with
	// the path that built it, so the next link up can order its whole chain
	// (parallelappendorder.go). nil on every other node.
	appendArms []parallelAppendArm
	// AsyncAppend is set on the top link of an Append that has members with
	// ForeignScan.Async (nasyncplans > 0).
	AsyncAppend bool
}

func (n *SetOp) Pos() int       { return n.pos }

// IsUnionAllAppendRel reports whether n is a link of a UNION ALL appendrel
// built from a set-operation subquery in FROM (pull_up_simple_union_all), as
// opposed to an inheritance / partition fan-out, which builds the same
// *SetOp{All: true} without the label. EXPLAIN deparses a Var above the
// former through the Append's first child (ruleutils.c set_deparse_plan); the
// latter prints with the parent's alias.
func (n *SetOp) IsUnionAllAppendRel() bool { return n.appendRel != nil }
func (n *SetOp) Output() Schema {
	if n.pinnedSchema != nil {
		return n.pinnedSchema
	}
	if n.Right == nil {
		return n.Left.Output()
	}
	return withCommonTypmods(n.Left.Output(), n.Right.Output())
}

// withCommonTypmods is select_common_typmod: a column keeps its typmod only if both
// branches have the same.
func withCommonTypmods(l, r Schema) Schema {
	out := l
	for i := range min(len(l), len(r)) {
		sameArgs := len(l[i].Type.Args) == 0 || slices.Equal(l[i].Type.Args, r[i].Type.Args)
		if sameArgs && (l[i].Domain.Type == 0 || l[i].Domain == r[i].Domain) {
			continue
		}
		if &out[0] == &l[0] {
			out = slices.Clone(l)
		}
		if l[i].Domain != r[i].Domain {
			out[i].Domain = catalog.DomainOIDs{} // select_common_type: the base type
		}
		if sameArgs {
			continue
		}
		out[i].Type.Args = nil
		if n := out[i].Type.Name; n == "char" || n == "character" {
			out[i].Type.Name = "bpchar" // without a length these are other types
		}
	}
	return out
}

// Distinct eliminates duplicate rows from its child, implementing
// SELECT DISTINCT. Deduplication uses the same rowKey hash as the
// recursive UNION dedup path. M0097-0005.
// Gather is the boundary between parallel and serial execution: Child is run
// by WorkersPlanned goroutines whose output this node interleaves in arbitrary
// order. Everything below a Gather is a PARTIAL plan — run by several workers
// simultaneously, it collectively produces the full result exactly once.
//
// P4 of docs/design/parallel-query/ (chapter 05). Nothing in the planner
// inserts one yet; insertion is P6.
//
// Divergence from PostgreSQL: PG's Gather is substantially a transport
// implementation — one shm_mq per worker, tuples serialised in and out — while
// goopg's is a fan-out over a Go channel, since workers share the address
// space. The risk correspondingly moves from "is the transport correct" to "is
// the shutdown correct".
type Gather struct {
	// M0146-0005dr: this node's query-level initPlan cost.
	InitPlanCharge

	PlanCost
	// searchedTree: C-19f. A Gather became a root `createPlanNode` can return
	// the moment a partial JOIN path made one winnable at a search root
	// (`generateUsefulGatherPaths` over `try_partial_hashjoin_path`), and
	// `markSearchedTree` panics rather than silently declining on a kind that
	// cannot carry the tag — an untagged searched subtree would be walked
	// again by the legacy posmap family and permuted twice.
	searchedTree
	// setOpBranchTag: M0144-0003b-1 — set when this node is what
	// `createSetOpPaths` returned for a set operation, so the next link of a
	// left-deep UNION ALL chain can reach that link's SETOP rel
	// (setopbranchrel.go).
	setOpBranchTag
	pos   int
	Child Node
	// WorkersPlanned is the worker count chosen at plan time. EXPLAIN renders
	// it as PG's `Workers Planned:`; the number actually launched can be lower
	// when the cluster-wide cap is exhausted, which is why PG reports both.
	WorkersPlanned int
	// SingleCopy mirrors PG's single_copy: run Child in exactly one worker
	// rather than partitioning it. Reserved; nothing sets it yet.
	SingleCopy bool
	schema     Schema
}

func (n *Gather) Pos() int       { return n.pos }
func (n *Gather) Output() Schema { return n.schema }

// NewGather wraps child in a Gather that plans nWorkers workers.
func NewGather(pos int, child Node, nWorkers int) *Gather {
	return &Gather{pos: pos, Child: child, WorkersPlanned: nWorkers, schema: child.Output()}
}

// GatherMerge is Gather with output ordering preserved: each worker produces a
// stream already sorted by Keys, and the leader merges them with a heap.
//
// The node exists — rather than sorting above a plain Gather — so the sort can
// be PARTIAL: N workers each sort their own share in parallel and the leader
// only merges. Sorting above a Gather would serialise the whole sort in the
// leader and give back most of the benefit.
//
// P7 of docs/design/parallel-query/ (chapter 05 §4).
type GatherMerge struct {
	// M0146-0005dr: this node's query-level initPlan cost.
	InitPlanCharge

	PlanCost
	// searchedTree: see *Gather. C-19e/C-19f make this reachable too.
	searchedTree
	// setOpBranchTag: M0144-0003b-1 — set when this node is what
	// `createSetOpPaths` returned for a set operation, so the next link of a
	// left-deep UNION ALL chain can reach that link's SETOP rel
	// (setopbranchrel.go).
	setOpBranchTag
	pos            int
	Child          Node
	WorkersPlanned int
	// Keys is the ordering every worker's stream is already sorted by, and
	// which the leader's merge preserves.
	Keys   []SortKey
	schema Schema
}

func (n *GatherMerge) Pos() int       { return n.pos }
func (n *GatherMerge) Output() Schema { return n.schema }

// NewGatherMerge wraps child in an order-preserving Gather.
func NewGatherMerge(pos int, child Node, nWorkers int, keys []SortKey) *GatherMerge {
	return &GatherMerge{pos: pos, Child: child, WorkersPlanned: nWorkers, Keys: keys, schema: child.Output()}
}

type Distinct struct {
	// M0146-0005dr: this node's query-level initPlan cost.
	InitPlanCharge

	// PlanCost carries the chosen path's cost and rows (plancost.go,
	// M0146-0005bg): EXPLAIN prints them and EstimateRows reads the rows.
	PlanCost
	pos    int
	Child  Node
	schema Schema
	// SortKeys is the statement's distinct clause in PostgreSQL's order
	// (transformDistinctClause, parse_clause.c): the ORDER BY items first,
	// with their direction, then every remaining output column ascending
	// (M0141-S2b-4d). The unique-over-sorted candidate sorts on it, so its
	// output already delivers the ORDER BY, and EXPLAIN prints the hashed
	// candidate's `Group Key:` in it. nil means every column ascending, in
	// output order.
	SortKeys []SortKey
	// Redundant says which output columns need not be compared, because they are
	// constant or equal to an earlier one of the clause (pathkey_is_redundant).
	// nil if there are none.
	Redundant []bool
	// PartialUnique marks this spec's UNIQUE candidate as the per-worker
	// dedup of the parallel `Unique -> Gather Merge -> Unique -> Sort`
	// shape (M0146-0027 slice 2): PostgreSQL's `create_upper_unique_path`
	// inside `create_partial_distinct_paths` (planner.c:4973), where each
	// worker dedups its own partition and a leader-side Unique re-dedups
	// the merge. The emitted *DistinctOn carries the flag; see its comment
	// for the walk contract.
	PartialUnique bool
}

// Keys is the distinct clause without redundant items: processed_distinctClause.
func (n *Distinct) Keys() []SortKey {
	keys := n.SortKeys
	if len(keys) != len(n.schema) {
		keys = distinctAllColKeys(n)
	}
	return slices.DeleteFunc(slices.Clone(keys), func(k SortKey) bool { return n.isRedundant(k.Expr) })
}

// DistinctAggregate is the HashAggregate that makes the output of n unique by the
// columns keys: it returns these, and then the others from the first row of each group.
// n is a Distinct or a DistinctOn.
func DistinctAggregate(n Node, keys []int) *Aggregate {
	agg := &Aggregate{pos: n.Pos(), Strategy: AggStrategyHashed}
	switch n := n.(type) {
	case *Distinct:
		agg.Child = n.Child
	case *DistinctOn:
		agg.Child = n.Child
	}
	cols := n.Output()
	column := func(i int) Expr {
		c := cols[i]
		agg.schema = append(agg.schema, c)
		return &ColumnRef{Index: i, Name: c.Name, Type: c.Type, SourceTableIdx: c.SourceTableIdx}
	}
	for _, i := range keys {
		agg.GroupExprs = append(agg.GroupExprs, column(i))
	}
	for i := range cols {
		if !slices.Contains(keys, i) {
			agg.Passthrough = append(agg.Passthrough, column(i))
		}
	}
	return agg
}

func (n *Distinct) isRedundant(key Expr) bool {
	c, ok := key.(*ColumnRef)
	return ok && c.Index < len(n.Redundant) && n.Redundant[c.Index]
}

// markRepeated makes the columns redundant that classes has with an earlier one of
// the clause. targets are the output columns, over the relations of classes.
func (n *Distinct) markRepeated(targets []Expr, classes *columnClasses) {
	if classes == nil || len(targets) != len(n.schema) {
		return
	}
	redundant := make([]bool, len(targets))
	copy(redundant, n.Redundant)
	seen := map[int]bool{}
	for _, k := range n.Keys() {
		at, ok := k.Expr.(*ColumnRef)
		if !ok || at.Index >= len(targets) {
			return
		}
		if c, ok := targets[at.Index].(*ColumnRef); ok {
			class := classes.find(c.Index)
			redundant[at.Index] = seen[class]
			seen[class] = true
		}
	}
	n.Redundant = redundant
}

func (n *Distinct) Pos() int       { return n.pos }
func (n *Distinct) Output() Schema { return n.schema }

// DistinctOn implements SELECT DISTINCT ON (expr,...) semantics: the child
// must already be sorted by the DISTINCT ON key columns (as a prefix);
// this node emits only the first row per distinct combination of key values.
// KeyCols holds the output column indices that form the DISTINCT ON key.
// M0097-0005.
type DistinctOn struct {
	// M0146-0005dr: this node's query-level initPlan cost.
	InitPlanCharge

	// PlanCost carries the chosen path's cost and rows (plancost.go,
	// M0146-0005bg): EXPLAIN prints them and EstimateRows reads the rows.
	PlanCost
	pos     int
	Child   Node
	KeyCols []int // indices into the output schema for DISTINCT ON keys
	schema  Schema
	// semiJoin: it makes the inner side of a semi join unique (create_unique_path).
	semiJoin bool
	// PartialUnique marks the per-worker dedup node of the parallel
	// `Unique -> Gather Merge -> Unique` distinct shape (M0146-0027 slice
	// 2) — the `*Aggregate.PartialGroup` counterpart. A marked node
	// promises a leader-side Unique re-dedups what the merge returns, so
	// partitioning its input is the intended semantics — not the
	// `count(*) FROM (SELECT DISTINCT …)` over-count an UNMARKED dedup
	// would emit once per worker.
	//
	// The flag is what lets the driving-scan walks descend THROUGH this
	// node to the scan below, exactly as PartialGroup does for the
	// aggregate dedup. Read ONLY by drivingScan / stampParallelScan /
	// unstampParallelScan / drivingScanCrossesSort (parallel.go) and the
	// executor's attach* walks (parallel_scan.go), which all refuse the
	// unmarked kind.
	PartialUnique bool
	// Hashed is PG's UNIQUE_PATH_HASH for a unique-ified semijoin RHS
	// (create_unique_plan's AGG_HASHED Agg, EXPLAIN `HashAggregate` /
	// `Group Key:`): the input is unsorted and the first row of each key is
	// kept, the other columns passing through. Those columns are never read
	// above a semijoin RHS — only the uniq exprs are — so which duplicate
	// survives is immaterial (M0146-0005dk).
	Hashed bool
}

func (n *DistinctOn) Pos() int       { return n.pos }
func (n *DistinctOn) Output() Schema { return n.schema }

// RecursiveUnion implements a WITH RECURSIVE fixpoint (M0016-0004).
// Anchor is the non-recursive initial SELECT; Recursive is the
// recursive member referencing the CTE name via WorkTableScans.
// When UnionAll is false, duplicate rows are suppressed at each
// iteration step (UNION semantics); iteration stops when the new
// working set contains no rows not already in the output.
type RecursiveUnion struct {
	// M0146-0005dr: this node's query-level initPlan cost.
	InitPlanCharge

	pos       int
	Anchor    Node
	Recursive Node
	schema    Schema
	UnionAll  bool // true = UNION ALL (append all), false = UNION (dedup)
	Table     *WorkTable
}

// WorkTable is what the WorkTableScans below a RecursiveUnion read.
type WorkTable struct{ Name string }

// ReadsWorkTable reports whether a plan reads the working table of a RecursiveUnion around
// it.
func ReadsWorkTable(n Node) bool {
	reads, own := map[*WorkTable]bool{}, map[*WorkTable]bool{}
	forEachPlanNodeDeep(n, func(x Node) {
		switch x := x.(type) {
		case *WorkTableScan:
			if x.Store == nil {
				reads[x.Table] = true
			}
		case *RecursiveUnion:
			own[x.Table] = true
		}
	})
	for t := range reads {
		if !own[t] {
			return true
		}
	}
	return false
}


func (n *RecursiveUnion) Pos() int       { return n.pos }
func (n *RecursiveUnion) Output() Schema { return n.schema }

// WorkTableScan reads rows from the RecursiveUnion's working table
// during fixpoint iteration. Only valid inside a RecursiveUnion's
// Recursive subtree.
type WorkTableScan struct {
	// M0146-0005dr: this node's query-level initPlan cost.
	InitPlanCharge

	pos    int
	schema Schema
	Table  *WorkTable
	rows   int64 // set_cte_size_estimates
	// Store has the rows of a transition table: this is a NamedTuplestoreScan, whose
	// costs and place in a plan are the same.
	Store any
}

// recursiveWorktableFactor is recursive_worktable_factor, and the rounds that
// cost_recursive_union counts with.
const recursiveWorktableFactor = 10

func (n *WorkTableScan) Pos() int       { return n.pos }
func (n *WorkTableScan) Output() Schema { return n.schema }

// BitmapIndexScan is a leaf node: scan one index and produce a TIDBitmap.
// It is NEVER executed via the standard pull-model Next() — it is a
// MultiExec-style whole-result producer called once by BitmapHeapScan.
// (M0128-P2.3: P2.2 design doc §3.2)
type BitmapIndexScan struct {
	// PlanCost carries the search's cost for this node (plancost.go).
	PlanCost
	pos   int
	Table *catalog.Table
	Alias string
	Index *catalog.Index
	Key   Expr   // single-column equality (non-nil for equality scan)
	Keys  []Expr // multi-column equality (Keys[i] binds Index.Columns[i])
	// LowKey / HighKey are VALUE bounds on the LEADING index column, with
	// the original strictness in LowOp / HighOp — IndexScan's range fields,
	// probed through the same bound computation (M0146-0061). Never set
	// together with Key / Keys.
	LowKey  Expr
	HighKey Expr
	LowOp   parser.OpCode
	HighOp  parser.OpCode
	// LeadingNullTest / NullTestAfterBounds: a `col IS [NOT] NULL` index qual
	// (M0148-0001c3a1) on Columns[len(Keys)] — the column after the equality
	// Keys, or the leading column beside LowKey/HighKey — executed through
	// the same SK_SEARCHNULL / SK_SEARCHNOTNULL bounds as IndexScan's.
	LeadingNullTest     IndexNullTest
	NullTestAfterBounds bool
	ExtraNullTests      []ExtraIndexNullTest
	RowCompare          *BinaryOp // M0148-0001c3a12, as IndexScan.RowCompare
	RowCompareLow       bool
	IndexCondOrder      []IndexCondItem
	// SAOPKeys is a ScalarArrayOp equality index qual (`col = ANY (…)`,
	// match_saopclause_to_indexcol / match_orclause_to_indexcol) on
	// Columns[len(Keys)], behind the equality Keys: one probe per element,
	// all into the one TID bitmap (M0148-0001c3a2). LowKey/HighKey are then on
	// the column behind the array and SAOPTail. Never set together with
	// Key or LeadingNullTest.
	// SkipPrefix, when non-zero, moves LowKey/HighKey onto
	// Index.Columns[SkipPrefix]: PG 18's skip scan with a range on a later
	// column and nothing bound before it (M0148-0001c3a4 (j)). The executor
	// reads the whole index and checks each entry's key column.
	SkipPrefix int
	SAOPKeys []Expr
	// SAOPOp is the array's operator: OpUnknown for `= ANY`, or an
	// inequality (`col < ANY (…)`, M0148-0001c3a4 (a)) probed as the range of
	// the extreme element. Shared with IndexScan / IndexOnlyScan.SAOPOp.
	SAOPOp parser.OpCode
	// SAOPColQuals mirrors IndexScan.SAOPColQuals (M0148-0001c3a4 (i)).
	SAOPColQuals []SAOPColQual
	// SAOPTail is as in IndexScan.
	SAOPTail []SAOPTailKey
	// Pred is the full index condition (for recheck). When Key/Keys
	// cover only a prefix, Pred holds the remaining index quals.
	Pred   []Expr
	schema Schema
}

func (n *BitmapIndexScan) Pos() int       { return n.pos }
func (n *BitmapIndexScan) Output() Schema { return n.schema }

// BitmapHeapScan reads a relation via a TID bitmap produced by its outer
// (a BitmapIndexScan or BitmapAnd/BitmapOr tree).
// (M0128-P2.3: P2.2 design doc §3.2)
type BitmapHeapScan struct {
	// M0146-0005dr: this node's query-level initPlan cost.
	InitPlanCharge

	// LockParentOID is as in SeqScan.
	LockParentOID uint32

	// PlanCost carries the search's cost for this node (plancost.go).
	PlanCost
	// searchedTree: a restriction probe whose index quals were the leaf's
	// whole Filter leaves a bare bitmap scan at a one-relation search root
	// (M0146-0012; see *SeqScan above, searchedtree.go).
	searchedTree
	pos   int
	Table *catalog.Table
	Alias string
	// BitmapQual is the original index qual, re-evaluated per tuple when
	// the bitmap entry is lossy or the index AM requires recheck.
	BitmapQual []Expr
	// Outer is the bitmap-producing subtree (BitmapIndexScan / BitmapAnd / BitmapOr).
	Outer Node
	// exprKeys: as in SeqScan.
	exprKeys []exprKey
	// Cond is a residual filter evaluated per heap tuple — PostgreSQL's
	// `Filter:` line on a Bitmap Heap Scan, which sits alongside
	// `Recheck Cond:` rather than in a separate node. ColumnRefs are in the
	// scan's OWN output coordinates (leaf-local), the same space
	// `IndexScan.Cond` uses. Nil means no residual filtering.
	//
	// It exists for the same reason `IndexScan.Cond` does: a relation's local
	// quals need somewhere to live INSIDE the node when the scan is a
	// `NestedLoopIndexJoin` inner, because the join re-probes it per outer row
	// and cannot carry the `*Filter` wrappers the quals otherwise sit in. Until
	// this field existed, `addParameterizedBitmapPaths` declined every FILTERED
	// relation — which is four of PG's six TPC-H bitmap scans (Q2, Q11, Q20,
	// Q21), all of which have filtered leaves.
	//
	// Distinct from `BitmapQual`: that is the RECHECK list, re-evaluated only
	// when a bitmap entry is lossy or the AM demands it. `Cond` is evaluated on
	// every tuple, lossy or not.
	Cond Expr
	// ProbeRecheckN counts the leading AND-conjuncts of Cond that are a
	// parameterised probe's recheck — PG's bitmapqualorig, printed as
	// `Recheck Cond:` — rather than per-tuple residuals. bindParamProbe keeps
	// the recheck on Cond (a lateral join has no merged row for BitmapQual's
	// coordinates), so execution is unchanged; only EXPLAIN splits the two
	// (M0146-0187). Zero means Cond is all residual.
	ProbeRecheckN int
	schema        Schema
	// PrivilegeCheckRole / PrivilegeCheckRoleSet — see SeqScan's field of the
	// same name.
	PrivilegeCheckRole    uint32
	PrivilegeCheckRoleSet bool
	// Parallel mirrors PostgreSQL's Plan.parallel_aware: true when this scan
	// was chosen as the worker-read driving scan under a Gather/GatherMerge
	// (PG sets it in create_bitmap_heap_path, pathnode.c:1115, gated on
	// parallel_degree > 0). Stamped once, at Gather-construction time, by
	// parallel.go's stampParallelScan — NOT inferred at render time (see
	// that function's comment for why). Only affects the "Parallel " EXPLAIN
	// text prefix (operators_explain.go describePlan).
	Parallel bool
	// RTID is the statement-unique range-table identity (A-01(ii) cut 1).
	// Field exists for the §4 minimal set; stamping of BitmapHeapScan
	// nodes is a later cut, so this stays 0 (today's rendering)
	// throughout cut 1. Only explain_names.go will read it; value,
	// cost, and executor paths never do.
	RTID int32
}

func (n *BitmapHeapScan) Pos() int       { return n.pos }
func (n *BitmapHeapScan) Output() Schema { return n.schema }

// BitmapAnd combines multiple bitmap sub-trees via intersection.
// (M0128-P2.3: P2.2 design doc §3.2)
type BitmapAnd struct {
	// PlanCost carries the search's cost for this node (plancost.go).
	PlanCost
	pos    int
	Inputs []Node // []*BitmapIndexScan or nested []*BitmapAnd/[]*BitmapOr
	schema Schema
}

func (n *BitmapAnd) Pos() int       { return n.pos }
func (n *BitmapAnd) Output() Schema { return n.schema }

// BitmapOr combines multiple bitmap sub-trees via union.
// (M0128-P2.3: P2.2 design doc §3.2)
type BitmapOr struct {
	// PlanCost carries the search's cost for this node (plancost.go).
	PlanCost
	pos    int
	Inputs []Node
	schema Schema
}

func (n *BitmapOr) Pos() int       { return n.pos }
func (n *BitmapOr) Output() Schema { return n.schema }
