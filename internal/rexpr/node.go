package rexpr

import "github.com/goopg/goopg/internal/optimizer"

// Type OIDs the code names (pg_type_d.h).
const (
	boolOID                    = 16
	byteaOID                   = 17
	charOID                    = 18
	nameOID                    = 19
	int8OID                    = 20
	int2OID                    = 21
	int2vectorOID              = 22
	int4OID                    = 23
	textOID                    = 25
	oidOID                     = 26
	tidOID                     = 27
	oidvectorOID               = 30
	jsonOID                    = 114
	float4OID                  = 700
	float8OID                  = 701
	unknownOID                 = 705
	bpcharOID                  = 1042
	varcharOID                 = 1043
	dateOID                    = 1082
	timeOID                    = 1083
	timestampOID               = 1114
	timestamptzOID             = 1184
	intervalOID                = 1186
	timetzOID                  = 1266
	bitOID                     = 1560
	varbitOID                  = 1562
	numericOID                 = 1700
	recordOID                  = 2249
	recordArrayOID             = 2287
	anyOID                     = 2276
	anyArrayOID                = 2277
	anyElementOID              = 2283
	anyNonArrayOID             = 2776
	anyEnumOID                 = 3500
	jsonbOID                   = 3802
	anyRangeOID                = 3831
	anyMultirangeOID           = 4537
	anyCompatibleMultirangeOID = 4538
	anyCompatibleOID           = 5077
	anyCompatibleArrayOID      = 5078
	anyCompatibleNonArrayOID   = 5079
	anyCompatibleRangeOID      = 5080
	textArrayOID               = 1009
)

// RecordOID is the type of a row without a type of its own.
const RecordOID = recordOID

// Collation OIDs (pg_collation_d.h).
const (
	DefaultCollationOID = 100
	CCollationOID       = 950
)

// CoercionForm is primnodes.h's: how a function call or cast was written.
type CoercionForm uint8

const (
	ExplicitCall CoercionForm = iota
	ExplicitCast
	ImplicitCast
	SQLSyntax
)

// Node is a resolved expression. Type, Typmod and Coll are the C functions
// exprType, exprTypmod and exprCollation.
type Node interface {
	Type() uint32
	Typmod() int32
	Coll() uint32
}

// Base carries the properties every node has.
type Base struct {
	TypeOID   uint32
	TypeMod   int32
	Collation uint32 // 0 when the type is not collatable or the collations conflict
}

func (b Base) Type() uint32  { return b.TypeOID }
func (b Base) Typmod() int32 { return b.TypeMod }
func (b Base) Coll() uint32  { return b.Collation }

// Var is a column of a range-table entry. AttNo follows PostgreSQL: 1-based for
// user columns, 0 the whole row, negative for system columns.
type Var struct {
	Base
	RTIndex int
	AttNo   int
	// Source is the goopg expression the column came from, so that a caller
	// can evaluate the Var as a remote parameter.
	Source optimizer.Expr
}

// Const is a literal. Value is the type's text output under the transmission
// settings of postgres_fdw (DateStyle ISO, IntervalStyle postgres,
// extra_float_digits 3).
type Const struct {
	Base
	Value  string
	IsNull bool
}

// ParamKind is nodes.h's, reduced to what expressions here can hold.
type ParamKind uint8

const (
	ParamExtern ParamKind = iota // $n of the client
	ParamExec                    // set by an enclosing query level
)

// Param is a value supplied at execution time.
type Param struct {
	Base
	Kind   ParamKind
	ID     int
	Source optimizer.Expr
}

// FuncExpr is a function call or a cast through a function.
type FuncExpr struct {
	Base
	Func     uint32
	RetSet   bool
	Variadic bool // VARIADIC written on the last argument, or its elements collected
	Format   CoercionForm
	InColl   uint32
	Args     []Node
}

// OpExpr is an operator call with one or two arguments.
type OpExpr struct {
	Base
	Op     uint32
	Func   uint32
	InColl uint32
	Args   []Node
}

// DistinctExpr is IS DISTINCT FROM; Op is the type's = operator.
type DistinctExpr struct{ OpExpr }

// ScalarArrayOpExpr is `scalar op ANY|ALL (array)`.
type ScalarArrayOpExpr struct {
	Base
	Op     uint32
	Func   uint32
	UseOr  bool
	InColl uint32
	Args   []Node
}

// BoolOp is primnodes.h's BoolExprType.
type BoolOp uint8

const (
	AndExpr BoolOp = iota
	OrExpr
	NotExpr
)

type BoolExpr struct {
	Base
	Op   BoolOp
	Args []Node
}

// RelabelType is a cast that needs no conversion.
type RelabelType struct {
	Base
	Arg    Node
	Format CoercionForm
}

// CollateExpr is a COLLATE clause. Simplify turns it into a RelabelType.
type CollateExpr struct {
	Base
	Arg Node
}

// CoerceViaIO is a cast through the types' text form.
type CoerceViaIO struct {
	Base
	Arg    Node
	Format CoercionForm
}

type NullTest struct {
	Base
	Arg    Node
	IsNull bool // IS NULL, else IS NOT NULL
	IsRow  bool // argument is of composite type: tested field by field
}

type CaseWhen struct{ Cond, Result Node }

type CaseExpr struct {
	Base
	Arg     Node // nil for the searched form
	Whens   []CaseWhen
	Default Node
}

// CaseTestExpr stands for the CASE argument inside a simple form's WHEN.
type CaseTestExpr struct{ Base }

type ArrayExpr struct {
	Base
	Elem      uint32
	MultiDims bool
	Elems     []Node
}

type SubscriptingRef struct {
	Base
	Container uint32
	Elem      uint32
	Upper     []Node // nil entries: omitted slice bounds
	Lower     []Node // nil slice: element access
	Expr      Node
}

// SortGroupClause is parsenodes.h's; Ref numbers the target entry.
type SortGroupClause struct {
	Ref        int
	EqOp       uint32
	SortOp     uint32
	NullsFirst bool
}

// TargetEntry is an output column or an aggregate argument.
type TargetEntry struct {
	Expr Node
	Ref  int // ressortgroupref, 0 = none
	Junk bool
}

type Aggref struct {
	Base
	Func       uint32
	InColl     uint32
	Kind       byte // 'n' normal, 'o' ordered-set, 'h' hypothetical-set
	Star       bool
	Variadic   bool
	DirectArgs []Node
	Args       []TargetEntry
	Order      []SortGroupClause
	Distinct   []SortGroupClause
	Filter     Node
}

// Other is an expression that resolves but that postgres_fdw's deparser has no
// form for, so it never ships: CoalesceExpr, MinMaxExpr, BooleanTest,
// NullIfExpr, ArrayCoerceExpr, SQLValueFunction. Kind is the C node name.
type Other struct {
	Base
	Kind string
	Args []Node
}

// Children returns the direct operands of n.
func Children(n Node) []Node {
	var out []Node
	add := func(ns ...Node) {
		for _, c := range ns {
			if c != nil {
				out = append(out, c)
			}
		}
	}
	switch x := n.(type) {
	case *FuncExpr:
		return x.Args
	case *OpExpr:
		return x.Args
	case *DistinctExpr:
		return x.Args
	case *ScalarArrayOpExpr:
		return x.Args
	case *BoolExpr:
		return x.Args
	case *RelabelType:
		add(x.Arg)
	case *CollateExpr:
		add(x.Arg)
	case *CoerceViaIO:
		add(x.Arg)
	case *NullTest:
		add(x.Arg)
	case *CaseExpr:
		add(x.Arg)
		for _, w := range x.Whens {
			add(w.Cond, w.Result)
		}
		add(x.Default)
	case *ArrayExpr:
		return x.Elems
	case *SubscriptingRef:
		add(x.Upper...)
		add(x.Lower...)
		add(x.Expr)
	case *Aggref:
		add(x.DirectArgs...)
		for _, a := range x.Args {
			add(a.Expr)
		}
		add(x.Filter)
	case *Other:
		return x.Args
	}
	return out
}

// Equal is equal() for expressions: the same tree, ignoring where it was
// written.
func Equal(a, b Node) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	ca, cb := Children(a), Children(b)
	if len(ca) != len(cb) || a.Type() != b.Type() || a.Typmod() != b.Typmod() || a.Coll() != b.Coll() {
		return false
	}
	for i := range ca {
		if !Equal(ca[i], cb[i]) {
			return false
		}
	}
	switch x := a.(type) {
	case *Var:
		y, ok := b.(*Var)
		return ok && x.RTIndex == y.RTIndex && x.AttNo == y.AttNo
	case *Const:
		y, ok := b.(*Const)
		return ok && x.IsNull == y.IsNull && x.Value == y.Value
	case *Param:
		y, ok := b.(*Param)
		return ok && x.Kind == y.Kind && x.ID == y.ID
	case *FuncExpr:
		y, ok := b.(*FuncExpr)
		return ok && x.Func == y.Func && x.Variadic == y.Variadic && x.InColl == y.InColl
	case *OpExpr:
		y, ok := b.(*OpExpr)
		return ok && x.Op == y.Op && x.InColl == y.InColl
	case *DistinctExpr:
		y, ok := b.(*DistinctExpr)
		return ok && x.Op == y.Op && x.InColl == y.InColl
	case *ScalarArrayOpExpr:
		y, ok := b.(*ScalarArrayOpExpr)
		return ok && x.Op == y.Op && x.UseOr == y.UseOr && x.InColl == y.InColl
	case *BoolExpr:
		y, ok := b.(*BoolExpr)
		return ok && x.Op == y.Op
	case *RelabelType:
		_, ok := b.(*RelabelType)
		return ok
	case *CollateExpr:
		_, ok := b.(*CollateExpr)
		return ok
	case *CoerceViaIO:
		_, ok := b.(*CoerceViaIO)
		return ok
	case *NullTest:
		y, ok := b.(*NullTest)
		return ok && x.IsNull == y.IsNull && x.IsRow == y.IsRow
	case *CaseExpr:
		y, ok := b.(*CaseExpr)
		return ok && len(x.Whens) == len(y.Whens) && (x.Arg == nil) == (y.Arg == nil) && (x.Default == nil) == (y.Default == nil)
	case *CaseTestExpr:
		_, ok := b.(*CaseTestExpr)
		return ok
	case *ArrayExpr:
		y, ok := b.(*ArrayExpr)
		return ok && x.MultiDims == y.MultiDims
	case *SubscriptingRef:
		y, ok := b.(*SubscriptingRef)
		if !ok || len(x.Upper) != len(y.Upper) || len(x.Lower) != len(y.Lower) {
			return false
		}
		for i := range x.Upper {
			if (x.Upper[i] == nil) != (y.Upper[i] == nil) {
				return false
			}
		}
		for i := range x.Lower {
			if (x.Lower[i] == nil) != (y.Lower[i] == nil) {
				return false
			}
		}
		return true
	case *Aggref:
		y, ok := b.(*Aggref)
		if !ok || x.Func != y.Func || x.InColl != y.InColl || x.Star != y.Star || x.Variadic != y.Variadic ||
			len(x.DirectArgs) != len(y.DirectArgs) || (x.Filter == nil) != (y.Filter == nil) ||
			len(x.Order) != len(y.Order) || len(x.Distinct) != len(y.Distinct) || len(x.Args) != len(y.Args) {
			return false
		}
		for i := range x.Order {
			if x.Order[i] != y.Order[i] {
				return false
			}
		}
		for i := range x.Distinct {
			if x.Distinct[i] != y.Distinct[i] {
				return false
			}
		}
		for i := range x.Args {
			if x.Args[i].Ref != y.Args[i].Ref || x.Args[i].Junk != y.Args[i].Junk {
				return false
			}
		}
		return true
	case *Other:
		y, ok := b.(*Other)
		return ok && x.Kind == y.Kind
	}
	return false
}

// Walk visits n and its operands, parents first, until visit returns false for
// a node (its operands are then skipped).
func Walk(n Node, visit func(Node) bool) {
	if n == nil || !visit(n) {
		return
	}
	for _, c := range Children(n) {
		Walk(c, visit)
	}
}
