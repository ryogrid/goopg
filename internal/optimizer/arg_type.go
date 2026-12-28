package optimizer

import (
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// argTyper finds the types that select an operator or a function. exprType
// serves the wire and the executor: it knows no domains, says "text" for an
// untyped literal and guesses at what it does not know.
type argTyper struct{ c *parsefunc.Catalog }

// args describes the arguments of a call to package parsefunc.
func (a argTyper) args(es []Expr) []parsefunc.Arg {
	out := make([]parsefunc.Arg, len(es))
	for i, e := range es {
		out[i] = parsefunc.Arg{Type: a.typeOf(e), UnknownLiteral: isUntypedLiteral(e)}
	}
	return out
}

func isUntypedLiteral(e Expr) bool {
	switch x := e.(type) {
	case *StringConst:
		return !x.BitString && x.Type.Name == UnknownTypeName
	case *NullConst:
		return x.Type.Name == UnknownTypeName
	}
	return false
}

// typeOf is exprType() of nodeFuncs.c for the expression that parse analysis
// would have made of e. Where the catalog gives no certain answer it is the
// type the planner gives e.
func (a argTyper) typeOf(e Expr) (oid uint32) {
	if isUntypedLiteral(e) {
		return parsefunc.UnknownOID
	}
	defer func() {
		if p := recover(); p != nil {
			if _, ok := p.(parsefunc.Unresolved); !ok {
				panic(p)
			}
			oid = 0
		}
		if oid == 0 {
			if oid = a.named(exprType(e)); oid == 0 {
				parsefunc.Fail("operand of type " + exprType(e).Name)
			}
		}
	}()
	return a.expr(e)
}

func (a argTyper) named(t catalog.Type) uint32 {
	if t.Name == UnknownTypeName {
		return parsefunc.UnknownOID
	}
	return a.c.TypeOID(t)
}

// expr is typeOf for what differs from the planner's type; 0 for the rest.
func (a argTyper) expr(e Expr) uint32 {
	switch x := e.(type) {
	case *ColumnRef:
		return x.DomainTypeOID
	case *OuterColumnRef:
		return x.DomainTypeOID
	case *CaseTestExpr:
		return x.TypeOID
	case *ParamRef:
		return a.named(x.Type)
	case *CollateExpr:
		return a.typeOf(x.Operand)
	case *SortUsing:
		return a.typeOf(x.Operand)
	case *ExtractExpr:
		return parsefunc.NumericOID
	case *CastExpr:
		if x.TargetType == "char" && x.Typmod != 0 {
			return parsefunc.BpcharOID
		}
		return a.c.TypeOID(catalog.Type{Name: x.TargetType})
	case *RowExpr:
		return x.RowTypeOID
	case *SubqueryExpr:
		if !x.RowCompare && x.Plan != nil && len(x.Plan.Output()) == 1 {
			out := x.Plan.Output()[0]
			if out.Domain.Type != 0 {
				return out.Domain.Type
			}
			return a.named(out.Type)
		}
		if x.Plan != nil && len(x.Plan.Output()) > 1 {
			return parsefunc.RecordOID // compared with a row, column by column
		}
	case *ArraySubqueryExpr:
		d := x.Plan.Output()[0].Domain
		if d.Type != 0 && d.Elem == 0 {
			if t := a.c.Type(d.Type); t != nil {
				return t.Array
			}
			return 0
		}
		return d.Type
	case *UnaryOp:
		switch x.Op {
		case parser.OpUnaryNeg:
			return a.operator("-", 0, a.typeOf(x.Operand))
		case parser.OpUnaryPos:
			return a.operator("+", 0, a.typeOf(x.Operand))
		case parser.OpBitNot:
			return a.operator("~", 0, a.typeOf(x.Operand))
		}
	case *BinaryOp:
		switch x.Op {
		case parser.OpAnd, parser.OpOr:
			return parsefunc.BoolOID
		}
		if _, ok := x.Right.(*LikeEscapePattern); ok {
			return parsefunc.BoolOID
		}
		if name := parsefunc.BinaryOpNames[x.Op]; name != "" {
			return a.operator(name, a.typeOf(x.Left), a.typeOf(x.Right))
		}
	case *CaseExpr:
		if x.PlaceHolder {
			return a.typeOf(x.Whens[0].Then)
		}
		if l, _, ok := UserNullIf(x); ok {
			return a.typeOf(l)
		}
		rest := make([]Expr, 0, len(x.Whens)+1)
		if x.Else != nil {
			rest = append(rest, x.Else)
		} else {
			rest = append(rest, &NullConst{Type: catalog.Type{Name: UnknownTypeName}})
		}
		for _, w := range x.Whens {
			rest = append(rest, w.Then)
		}
		return a.common(rest)
	case *FuncCall:
		return a.call(x)
	}
	return 0
}

func (a argTyper) operator(name string, left, right uint32) uint32 {
	o := a.c.OperatorOf(name, left, right)
	if left == 0 {
		return a.c.EnforceGenericTypeConsistency([]uint32{right}, []uint32{o.Right}, o.Result)
	}
	return a.c.EnforceGenericTypeConsistency([]uint32{left, right}, []uint32{o.Left, o.Right}, o.Result)
}

func (a argTyper) common(es []Expr) uint32 {
	types := make([]uint32, len(es))
	for i, e := range es {
		types[i] = a.typeOf(e)
	}
	return a.c.SelectCommonType(types)
}

func (a argTyper) call(x *FuncCall) uint32 {
	if x.ResultOID != 0 {
		return x.ResultOID
	}
	if x.Variadic && x.Op == nil && x.ReturnType == "" {
		return parsefunc.BuiltinNameResult(x.Name)
	}
	if x.Star || x.Variadic || x.Op != nil {
		return 0
	}
	if x.Operator != "" {
		// The planner replaced an operator by the function behind it.
		name := parsefunc.BinaryOpNames[parser.ParseBinaryOp(x.Operator)]
		if x.Operator == "~" && len(x.Args) == 1 {
			return a.operator("~", 0, a.typeOf(x.Args[0]))
		}
		if name == "" || len(x.Args) != 2 {
			return 0
		}
		return a.operator(name, a.typeOf(x.Args[0]), a.typeOf(x.Args[1]))
	}
	name := x.Name
	if x.SQLName != "" {
		name = x.SQLName
	}
	switch name {
	case "array_construct":
		if len(x.Args) == 0 {
			return 0
		}
		elem := a.common(x.Args)
		if t := a.c.Type(elem); t != nil {
			if t.Subscript == 'a' {
				return elem // ARRAY[ARRAY[...], ...]
			}
			return t.Array
		}
		return 0
	case "array_slice": // transformContainerType
		switch t := a.c.GetBaseType(a.typeOf(x.Args[0])); t {
		case parsefunc.Int2VectorOID:
			return a.c.Type(catalog.OIDInt2).Array
		case parsefunc.OIDVectorOID:
			return a.c.Type(catalog.OIDOID).Array
		default:
			return t
		}
	case "array_subscript":
		return a.c.GetElementType(a.c.GetBaseType(a.typeOf(x.Args[0])))
	case "coalesce", "greatest", "least":
		return a.common(x.Args)
	case "nullif":
		if len(x.Args) == 2 { // the operator takes the base type of a domain
			return a.c.GetBaseType(a.typeOf(x.Args[0]))
		}
	case "current_date": // SQLValueFunction
		return catalog.OIDDate
	case "current_time":
		return catalog.OIDTimeTZ
	case "current_timestamp":
		return catalog.OIDTimestampTZ
	case "localtime":
		return catalog.OIDTime
	case "localtimestamp":
		return catalog.OIDTimestamp
	case "current_user", "session_user", "current_role", "user", "current_catalog", "current_schema":
		return catalog.OIDName
	case "grouping":
		return parsefunc.Int4OID
	case "system_user", "row":
		return 0
	}
	schema := ""
	if i := strings.IndexByte(name, '.'); i >= 0 {
		schema, name = name[:i], name[i+1:]
	}
	args := a.args(x.Args)
	types := make([]uint32, len(args))
	for i, g := range args {
		types[i] = g.Type
	}
	if len(args) == 1 && (schema == "" || schema == "pg_catalog") && !a.c.ExactFunction(schema, name, types) {
		if t := a.c.CastInDisguise(name, args[0]); t != nil {
			return t.OID
		}
	}
	cd, p := a.c.FuncCandidate(schema, name, types, false)
	if cd == nil {
		return 0
	}
	return a.c.EnforceGenericTypeConsistency(types, cd.Args[:len(types)], p.RetType)
}

// collectVariadic makes one array of the last arguments of a call of ua, as
// ParseFuncOrColumn does, unless they are given as an array or the parameter is
// VARIADIC "any".
func collectVariadic(ua *catalog.UserAggregate, args []Expr, given bool, pos int) ([]Expr, bool, error) {
	n := len(ua.ArgTypes)
	if !ua.Variadic || n == 0 || strings.Trim(ua.ArgTypes[n-1], `"`) == "any" || len(args) < n {
		return args, false, nil
	}
	if given {
		return args, true, nil
	}
	array := &FuncCall{pos: pos, Name: "array_construct", Args: slices.Clone(args[n-1:])}
	if err := coerceCommonTypeArgs(array); err != nil {
		return nil, false, err
	}
	return append(slices.Clone(args[:n-1]), array), true, nil
}
