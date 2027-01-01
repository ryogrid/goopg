package optimizer

import (
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// ExprResultType resolves the STATIC result type of a resolved planner Expr —
// the type PostgreSQL's parse analysis would record in the node's
// `exprType()` (src/backend/nodes/nodeFuncs.c). It returns ok=false when the
// type cannot be resolved with confidence; callers must then decline whatever
// type-dependent work they wanted to do rather than guess.
//
// Why this exists (M0119-0006): an *expression* index key column
// (`CREATE INDEX ON t ((lower(a)))`) has no catalog column to consult
// (`catalog.Index.Columns[i] == ""`), so every consumer that needs the key's
// type — the B-tree key decode behind amcheck's opclass comparator, the
// expression-key encoder's kind assumption — had to decline expression columns
// outright. Resolving the type statically removes that blanket bail-out.
//
// Faithfulness: for function calls and operators the type is not guessed from
// a hand-written name table but read out of the PG 18 catalog seed goopg
// already ships — pg_proc (`catalog.LookupProcForNode` → `ProcResultType`) and
// pg_operator (`catalog.LookupOperatorForNode` → `OperatorEntry.ResultType`).
// A resolution therefore agrees with what a real PG backend would compute for
// the same overload, including for overloads goopg's evaluator implements
// loosely.
//
// This is deliberately a separate, stricter entry point from exprType,
// which defaults to text for
// everything it does not recognize. A text default is exactly what a key
// decoder must NOT be handed, so the two must not be merged.
func ExprResultType(e Expr) (catalog.Type, bool) {
	switch x := e.(type) {
	case *ColumnRef:
		if x.Type.Name == "" {
			return catalog.Type{}, false
		}
		return x.Type, true
	case *OuterColumnRef:
		if x.Type.Name == "" {
			return catalog.Type{}, false
		}
		return x.Type, true
	case *CTIDExpr:
		return catalog.Type{Name: "tid"}, true
	case *ExecParamRef: // an outer column, as subplan_lower.go leaves it
		return x.Type, x.Type.Name != "" && x.Type.Name != UnknownTypeName
	case *ParamRef:
		return x.Type, x.Type.Name != "" && x.Type.Name != UnknownTypeName
	case *NullConst:
		return x.Type, x.Type.Name != "" && x.Type.Name != UnknownTypeName
	case *CastExpr:
		if x.TargetType == "" {
			return catalog.Type{}, false
		}
		return catalog.Type{Name: x.TargetType}, true
	case *CollateExpr:
		// COLLATE changes the collation, never the type (exprType() recurses
		// into CollateExpr's arg the same way).
		return ExprResultType(x.Operand)
	case *SortUsing:
		return ExprResultType(x.Operand)
	case *IntegerConst:
		// PG's make_const: an integer literal that fits in int32 is int4,
		// otherwise int8 (numeric only beyond int64, which the lexer would
		// have produced a NumericConst for).
		if !IntegerConstIsInt8(x) {
			return catalog.Type{Name: "int4"}, true
		}
		return catalog.Type{Name: "int8"}, true
	case *TableOidExpr:
		return catalog.Type{Name: "oid"}, true
	case *NumericConst:
		return catalog.Type{Name: "numeric"}, true
	case *StringConst:
		// PG types a bare string literal UNKNOWN and lets coercion settle it;
		// once it reaches an index expression it has been resolved to text.
		if !x.IsUntyped() {
			return x.Type, true // the value of a folded call
		}
		return catalog.Type{Name: "text"}, true
	case *BooleanConst:
		return catalog.Type{Name: "bool"}, true
	case *TypedStringLit:
		if x.Type == "" {
			return catalog.Type{}, false
		}
		return catalog.Type{Name: x.Type}, true
	case *IntervalLit:
		return x.resultType(), true
	case *SubqueryExpr:
		// A scalar sublink's value is its subplan's single output column
		// (exprType of a SubLink / Param is the first target's type), e.g.
		// the bigint of `(SELECT sum(int_col) …)` — M0146-0005cv.
		if x.Plan == nil {
			return catalog.Type{}, false
		}
		out := x.Plan.Output()
		if len(out) != 1 || out[0].Type.Name == "" {
			return catalog.Type{}, false
		}
		return out[0].Type, true
	case *ExtractExpr:
		// PG 14+ returns numeric from EXTRACT (float8 before that).
		return catalog.Type{Name: "numeric"}, true
	case *IsNullExpr, *IsBoolExpr, *IsDistinctFromExpr, *InExpr, *ExistsExpr:
		return catalog.Type{Name: "bool"}, true
	case *CaseExpr:
		return caseExprResultType(x)
	case *UnaryOp:
		return unaryOpResultType(x)
	case *BinaryOp:
		return binaryOpResultType(x)
	case *FuncCall:
		if t, ok := arrayCallResultType(x); ok {
			return t, true
		}
		return funcCallResultType(x)
	case *ArraySubqueryExpr:
		if x.Plan == nil {
			return catalog.Type{}, false
		}
		out := x.Plan.Output()
		if len(out) == 0 || out[0].Type.Name == "" || out[0].Type.Name == UnknownTypeName {
			return catalog.Type{}, false
		}
		return arrayOf(out[0].Type), true
	}
	return catalog.Type{}, false
}

// arrayOf is the type of an array of t; one of arrays is of the same type.
func arrayOf(t catalog.Type) catalog.Type {
	return catalog.Type{Name: strings.TrimSuffix(t.Name, "[]"), IsArray: true}
}

// arrayCallResultType is enforce_generic_type_consistency for a call of a built-in
// function that returns an array, if all functions of the name and the number of
// arguments return the same type. `||` needs it: beside an array, a value is an element.
func arrayCallResultType(x *FuncCall) (catalog.Type, bool) {
	if x.ReturnType != "" || x.Star || x.Variadic {
		return catalog.Type{}, false
	}
	elem, poly, decides := parsefunc.BuiltinArrayResult(x.Name, len(x.Args))
	if name := builtinTypeName(elem); name != "" {
		return catalog.Type{Name: name, IsArray: true}, true
	}
	if !poly {
		return catalog.Type{}, false
	}
	common := ""
	for i, a := range decides {
		if !a || isUntypedLiteral(x.Args[i]) {
			continue
		}
		t, ok := ExprResultType(x.Args[i])
		if !ok {
			return catalog.Type{}, false
		}
		name := commonTypeCanonical(strings.TrimSuffix(t.Name, "[]"))
		if common != "" && name != common {
			if name, ok = setOpCommonTypeName(common, name); !ok {
				return catalog.Type{}, false
			}
		}
		common = name
	}
	if common == "" {
		return catalog.Type{}, false
	}
	return catalog.Type{Name: common, IsArray: true}, true
}

// caseExprResultType takes the type of the first branch that resolves. PG
// computes the common supertype of every branch (select_common_type); an index
// expression whose branches disagree is rare enough that resolving on the first
// branch and letting a mismatch surface as a decline is the honest bound — see
// the deferral ledger row for CASE with heterogeneous branch types.
func caseExprResultType(x *CaseExpr) (catalog.Type, bool) {
	for _, w := range x.Whens {
		if _, isNull := w.Then.(*NullConst); isNull {
			continue
		}
		if t, ok := ExprResultType(w.Then); ok {
			if len(t.Args) == 0 {
				return t, true
			}
			vals := []Expr{x.Else} // without ELSE it is NULL, which has no length
			if x.Else == nil {
				vals[0] = &NullConst{}
			}
			for _, w := range x.Whens {
				vals = append(vals, w.Then)
			}
			return withoutUncommonTypmod(t, vals), true
		}
	}
	if x.Else != nil {
		if _, isNull := x.Else.(*NullConst); !isNull {
			return ExprResultType(x.Else)
		}
	}
	return catalog.Type{}, false
}

func unaryOpResultType(x *UnaryOp) (catalog.Type, bool) {
	switch x.Op {
	case parser.OpNot:
		return catalog.Type{Name: "bool"}, true
	case parser.OpUnaryNeg, parser.OpUnaryPos, parser.OpBitNot:
		// Unary +, - and ~ preserve the operand's type (PG resolves them through
		// pg_operator's prefix rows, whose result type equals the operand's
		// for every numeric type).
		return ExprResultType(x.Operand)
	}
	return catalog.Type{}, false
}

// binaryOpResultType resolves through pg_operator: (spelling, left OID, right
// OID) → oprresult, exactly the lookup PG's oper() performs for an exact-match
// operator. The catalog answer is preferred over the planner's own ResultType
// annotation, which records the width goopg's evaluator happens to compute in
// (`int4 + int4` is annotated int8) rather than the width PG's parse analysis
// assigns; the annotation is the fallback when no seeded operator matches.
func binaryOpResultType(x *BinaryOp) (catalog.Type, bool) {
	if t, ok := x.concatType(); ok {
		return t, true
	}
	lt, lok := ExprResultType(x.Left)
	rt, rok := ExprResultType(x.Right)
	if x.Op == parser.OpConcat && lok && rok {
		// array_cat and its kin are polymorphic; text[] || text is not text || any.
		switch {
		case isArrayType(lt):
			return withoutTypmod(lt), true
		case isArrayType(rt):
			return withoutTypmod(rt), true
		}
	}
	if lok && rok {
		lOID, lresolved := exactTypeOID(lt)
		rOID, rresolved := exactTypeOID(rt)
		if lresolved && rresolved {
			entry, ok := catalog.LookupOperatorForNode(x.Op.String(), lOID, rOID)
			if !ok {
				entry, ok = catalog.LookupOperatorForNode(x.Op.String(), textForVarchar(lOID), textForVarchar(rOID))
			}
			if ok {
				if name := builtinTypeName(entry.ResultType); name != "" {
					return catalog.Type{Name: name}, true
				}
			}
		}
	}
	if x.Op == parser.OpConcat && lok && rok && (typedText(x.Left) || typedText(x.Right)) {
		return catalog.Type{Name: "text"}, true // textanycat, anytextcat
	}
	if x.ResultType != "" {
		return catalog.Type{Name: x.ResultType}, true
	}
	if x.Op == parser.OpJSONGetText || x.Op == parser.OpJSONPathGetText {
		return catalog.Type{Name: "text"}, true // of a json whose own type is not known here
	}
	return catalog.Type{}, false
}

// funcCallResultType resolves through pg_proc: (name, argument type OIDs) →
// prorettype. A user-defined function carries its declared return type on the
// node already (FuncCall.ReturnType), which takes precedence — it is not in the
// built-in seed.
func funcCallResultType(x *FuncCall) (catalog.Type, bool) {
	if strings.EqualFold(x.Name, "pg_typeof") {
		return catalog.Type{Name: "regtype"}, true
	}
	if x.ReturnType != "" {
		return catalog.Type{Name: x.ReturnType, Args: x.ReturnArgs}, true
	}
	if x.ResultType != "" {
		return typeOfName(x.ResultType), true
	}
	if x.Math != nil && x.Math.Result != "" && !strings.HasSuffix(x.Math.Result, "]") {
		return catalog.Type{Name: x.Math.Result}, true
	}
	// Functions whose result type pg_proc cannot key from the argument
	// list (M0146-0074, for `||` resolution):
	//   - COALESCE / GREATEST / LEAST: the arguments' common type (PG's
	//     select_common_type); the first argument that is neither a NULL
	//     nor an untyped literal decides it, and all-literal arguments
	//     resolve to text, as an unknown literal does;
	//   - NULLIF: its first argument's type;
	//   - concat / concat_ws / format: text. They are VARIADIC "any".
	switch strings.ToLower(x.Name) {
	case "coalesce", "greatest", "least":
		literal := false
		for _, a := range x.Args {
			if _, isNull := a.(*NullConst); isNull {
				continue
			}
			if _, isLit := a.(*StringConst); isLit {
				literal = true
				continue
			}
			t, ok := ExprResultType(a)
			return withoutUncommonTypmod(t, x.Args), ok
		}
		if literal {
			return catalog.Type{Name: "text"}, true
		}
		return catalog.Type{}, false
	case "nullif":
		if len(x.Args) == 2 {
			return ExprResultType(x.Args[0])
		}
	case "concat", "concat_ws", "format":
		return catalog.Type{Name: "text"}, true
	// SQLValueFunction, which is not in pg_proc.
	case "current_date":
		return catalog.Type{Name: "date"}, true
	case "current_time":
		return catalog.Type{Name: "timetz"}, true
	case "current_timestamp":
		return catalog.Type{Name: "timestamptz"}, true
	case "localtime":
		return catalog.Type{Name: "time"}, true
	case "localtimestamp":
		return catalog.Type{Name: "timestamp"}, true
	case "current_user", "current_role", "user", "session_user", "current_catalog":
		if len(x.Args) == 0 {
			return catalog.Type{Name: "name"}, true
		}
	case "array_construct":
		// ARRAY[e1, ...]: its elements have one type already (a nested
		// constructor is already an array). `||` picks array_cat /
		// array_append / array_prepend from it (M0146-0125).
		if len(x.Args) > 0 {
			et, ok := ExprResultType(typedElement(x.Args))
			if !ok {
				return catalog.Type{}, false
			}
			if et.IsArray {
				return et, true
			}
			name := et.Name
			if strings.HasSuffix(name, "]") {
				return catalog.Type{Name: strings.TrimSuffix(name, "[]"), IsArray: true}, true
			}
			return catalog.Type{Name: name, IsArray: true}, true
		}
		return catalog.Type{}, false
	}
	if x.Star || x.Variadic {
		// `count(*)` and VARIADIC expansion do not have a literal argument
		// list to key the pg_proc lookup on.
		return catalog.Type{}, false
	}
	if t, ok := exactOverloadType(x); ok {
		return t, true
	}
	name := builtinTypeName(parsefunc.BuiltinResult(strings.ToLower(x.Name), len(x.Args)))
	return catalog.Type{Name: name}, name != ""
}

// exactOverloadType is the result of the built-in function that takes the types of the
// arguments without a cast.
func exactOverloadType(x *FuncCall) (catalog.Type, bool) {
	argOIDs := make([]uint32, 0, len(x.Args))
	for _, a := range x.Args {
		at, ok := ExprResultType(a)
		if !ok {
			return catalog.Type{}, false
		}
		oid, ok := exactTypeOID(at)
		if !ok {
			return catalog.Type{}, false
		}
		argOIDs = append(argOIDs, oid)
	}
	funcid, ok := catalog.LookupProcForNode(strings.ToLower(x.Name), argOIDs)
	if !ok {
		for i := range argOIDs {
			argOIDs[i] = textForVarchar(argOIDs[i])
		}
		if funcid, ok = catalog.LookupProcForNode(strings.ToLower(x.Name), argOIDs); !ok {
			return catalog.Type{}, false
		}
	}
	retOID, ok := catalog.ProcResultType(funcid)
	if !ok {
		return catalog.Type{}, false
	}
	name := builtinTypeName(retOID)
	if name == "" {
		return catalog.Type{}, false
	}
	return catalog.Type{Name: name}, true
}

// withoutUncommonTypmod is select_common_typmod: t keeps its length or precision only
// if all of args have it. A literal and a NULL have none.
func withoutUncommonTypmod(t catalog.Type, args []Expr) catalog.Type {
	if len(t.Args) == 0 {
		return t
	}
	for _, a := range args {
		if at, ok := ExprResultType(a); !ok || !slices.Equal(at.Args, t.Args) {
			return withoutTypmod(t)
		}
	}
	return t
}

// withoutTypmod is t without a length or precision.
func withoutTypmod(t catalog.Type) catalog.Type {
	if len(t.Args) == 0 {
		return t
	}
	t.Args = nil
	name, isArray := strings.CutSuffix(t.Name, "[]")
	if name == "char" || name == "character" {
		t.Name = "bpchar" // "char" alone is the type of one byte
		if isArray {
			t.Name += "[]"
		}
	}
	return t
}

// builtinTypeName is catalog.OIDToTypeName, but "" for a type that it does not know:
// that gives text, also for an array of text.
func builtinTypeName(oid uint32) string {
	if name := catalog.OIDToTypeName(oid); name != "text" || oid == catalog.OIDText {
		return name
	}
	return ""
}

// textForVarchar is the type that a function or operator without a variant for
// varchar or char takes it as.
func textForVarchar(oid uint32) uint32 {
	if oid == catalog.OIDVarChar || oid == catalog.OIDBpChar {
		return catalog.OIDText
	}
	return oid
}

// exactTypeOID maps a type name to its OID, accepting only an EXACT
// resolution. catalog.TypeNameToOID falls back to text(25) for every name it
// does not know (user-defined enums, domains, composite types), which would
// silently resolve `lower(<some enum>)` as `lower(text)` and hand back a
// confidently wrong answer. Anything that lands on text without literally
// spelling "text" is therefore treated as unresolvable — the same
// distrust-the-fallback guard buildNodeProcIndex applies when it builds the
// forward index. SQL-standard spellings ("integer", "boolean", …) still
// resolve, since TypeNameToOID maps those aliases explicitly.
func exactTypeOID(t catalog.Type) (uint32, bool) {
	if t.IsArray || t.Name == "" {
		return 0, false
	}
	name := t.Name
	oid := catalog.TypeNameToOID(name)
	if oid == 0 {
		return 0, false
	}
	if oid == catalog.OIDText && name != "text" {
		return 0, false // the fallback fired, not a real resolution
	}
	return oid, true
}

// typedElement is the element of an array constructor that has the type of all.
func typedElement(args []Expr) Expr {
	for _, a := range args {
		if n, ok := a.(*NullConst); !ok || n.Type.Name != "" && n.Type.Name != "unknown" {
			return a
		}
	}
	return args[0]
}

func (e *IntervalLit) resultType() catalog.Type {
	t := catalog.Type{Name: "interval"}
	if e.Typmod != 0 {
		t.Args = []int64{e.Typmod}
	}
	return t
}
