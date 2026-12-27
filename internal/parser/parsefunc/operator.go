package parsefunc

import (
	"slices"
	"sync"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// Arg is what the resolution knows of an argument.
type Arg struct {
	Type uint32
	// UnknownLiteral is a literal without a type; a parameter whose type is
	// open has UnknownOID too but no text to convert.
	UnknownLiteral bool
}

// Error is an error of parse analysis, without its position.
type Error struct{ Code, Message, Detail, Hint string }

func (e *Error) Error() string { return e.Message }

// recoverUnresolved turns a Fail below an entry point into an error.
func recoverUnresolved(what string, err *error) {
	if p := recover(); p != nil {
		u, ok := p.(Unresolved)
		if !ok {
			panic(p)
		}
		*err = &Error{Code: "0A000", Message: "cannot resolve " + what + ": " + u.Reason}
	}
}

// Operator is the operator make_op or make_scalar_array_op selects.
type Operator struct {
	*OperInfo
	Proc *ProcInfo
	// Builtin is set for an operator of pg_catalog; the rest is then unset.
	// Next to an error it says that no user-defined operator is involved.
	Builtin bool
	RetType uint32
	// Coerce is the type each operand has to be cast to, 0 for none.
	Coerce [2]uint32
	// Elem is the type the array's elements are passed as, for ANY and ALL.
	Elem uint32
	// Display is the operator as ruleutils.c prints it (generate_operator_name).
	Display string
	// BuiltinName is the symbol of the built-in operator with the same function.
	BuiltinName string
}

// The functions of jsonb @> jsonb and jsonb <@ jsonb. These operators are calls only with
// ANY and ALL, as indexes know them.
const (
	JSONBContainsProc  = 4046
	JSONBContainedProc = 4050
)

// ResolveOperator is oper() and left_oper() with their errors, and the
// coercions of make_op and make_scalar_array_op. The error is an *Error.
func (c *Catalog) ResolveOperator(op parser.OperatorName, args []Arg) (res *Operator, err error) {
	selected := false
	defer func() {
		if err != nil && res == nil {
			res = &Operator{Builtin: !selected}
		}
	}()
	defer recoverUnresolved("operator "+op.String(), &err)

	types := make([]uint32, len(args))
	for i, a := range args {
		types[i] = a.Type
	}
	input := append([]uint32(nil), types...)
	if op.Quantifier != "" {
		if arr := types[1]; arr != UnknownOID {
			if input[1] = c.GetBaseElementType(arr); input[1] == 0 {
				return &Operator{}, &Error{Code: "42809", Message: "op ANY/ALL (array) requires array on right side"}
			}
		}
	}
	if op.Schema != "" && !catalog.IsStoredName(op.Schema) && !c.cat.SchemaExists(op.Schema, c.db) {
		return &Operator{}, &Error{Code: "3F000", Message: `schema "` + op.Schema + `" does not exist`}
	}
	oid, ambiguous := c.selectOperator(op, input)
	if oid == 0 {
		builtin := true
		if ambiguous {
			b, several := c.selectOperator(parser.OperatorName{Schema: "pg_catalog", Name: op.Name}, input)
			builtin = b != 0 || several
		}
		return &Operator{Builtin: builtin}, c.operatorError(op, input, ambiguous)
	}
	selected = oid >= FirstGenbkiObjectID
	o := c.Oper(oid)
	if o == nil {
		Fail("its operand types or function")
	}
	if oid < FirstGenbkiObjectID && !TextSearchOperator(o) && (o.Left == AnyEnumOID || !implemented[o.Code] &&
		!(op.Quantifier != "" && (o.Code == JSONBContainsProc || o.Code == JSONBContainedProc))) {
		if op.Quantifier != "" && input[1] == UnknownOID { // else the array is there
			declared := []uint32{o.Left, o.Right}
			c.EnforceGenericTypeConsistency(input, declared, o.Result)
			if err := c.arrayTypeError(declared[1]); err != nil {
				return &Operator{Builtin: true}, err
			}
		}
		return &Operator{Builtin: true, OperInfo: o}, nil
	}

	p := c.Proc(o.Code)
	declared := []uint32{o.Right}
	if o.Kind == 'b' {
		declared = []uint32{o.Left, o.Right}
	}
	res = &Operator{OperInfo: o, Proc: p, RetType: c.EnforceGenericTypeConsistency(input, declared, o.Result), Display: c.operatorDisplay(o, len(args))}
	switch {
	case p.RetSet && op.Quantifier != "":
		return &Operator{}, &Error{Code: "42809", Message: "op ANY/ALL (array) requires operator not to return a set"}
	case p.RetSet:
		return &Operator{}, &Error{Code: "0A000", Message: "operators returning a set are not supported"}
	case op.Quantifier != "" && res.RetType != BoolOID:
		return &Operator{}, &Error{Code: "42809", Message: "op ANY/ALL (array) requires operator to yield boolean"}
	}
	if op.Quantifier != "" {
		res.Elem = declared[1]
		if IsPolymorphic(declared[1]) {
			res.Elem, declared[1] = input[1], types[1]
		} else {
			if err := c.arrayTypeError(declared[1]); err != nil {
				return &Operator{}, err
			}
			declared[1] = c.Type(declared[1]).Array
		}
	}
	for i, d := range declared {
		if types[i] != d && !IsPolymorphic(d) && (types[i] == UnknownOID || !c.IsBinaryCoercible(types[i], d)) {
			res.Coerce[i] = d
		}
	}
	if oid < FirstGenbkiObjectID {
		for i := range declared { // PostgreSQL shows this conversion too
			if d := declared[i]; types[i] != d && !IsPolymorphic(d) {
				res.Coerce[i] = d
			}
		}
	}
	if p.Schema == "" {
		for _, b := range c.operByCode[p.OID] {
			if b.Kind == o.Kind && len(p.ArgTypes) == len(args) {
				res.BuiltinName = b.Name
			}
		}
	}
	return res, nil
}

// TextSearchOperator reports a built-in operator that runs as a call of its function, as
// the one of a user does: goopg has no other form of it.
func TextSearchOperator(o *OperInfo) bool {
	const tsvector, tsquery, matchText = 3614, 3615, 3760
	switch {
	case o.Code == matchText:
		return true
	case o.Left == tsquery || o.Right == tsquery:
		return o.Name != "=" && o.Name != "<>"
	}
	return o.Left == tsvector && o.Name != "=" && o.Name != "<>" && o.Name != "||"
}

// implemented holds the built-in functions that the executor calls by their OID. An
// operator that uses one becomes a call of it.
var implemented = map[uint32]bool{}

// Implement registers functions when the program starts.
func Implement(oids []uint32) {
	for _, oid := range oids {
		implemented[oid] = true
	}
}

// Implemented reports whether the function was registered with Implement.
func Implemented(oid uint32) bool { return implemented[oid] }

// NeedsOverload reports whether a built-in function of this name is called by its OID or
// runs as an operator or a cast, so that the executor has to be told which one is meant.
func NeedsOverload(name string) bool {
	if v, ok := needsOverload.Load(name); ok {
		return v.(bool)
	}
	b := builtins()
	needs := slices.ContainsFunc(b.procByName[name], func(p *ProcInfo) bool {
		if implemented[p.OID] || len(b.operByCode[p.OID]) > 0 {
			return true
		}
		return len(p.ArgTypes) == 1 && b.casts[[2]uint32{p.ArgTypes[0], p.RetType}].fn == p.OID
	})
	if len(b.procByName[name]) > 0 { // other names are not limited in number
		needsOverload.Store(name, needs)
	}
	return needs
}

var needsOverload sync.Map

// IsCastFunction reports whether pg_cast names the built-in function for this cast.
func (c *Catalog) IsCastFunction(oid, from, to uint32) bool {
	return c.casts[[2]uint32{from, to}].fn == oid
}

// OperandTypes resolves a built-in or user-defined operator for operands of the
// given types: the types that make_op coerces them to, and the type of the result.
func (c *Catalog) OperandTypes(op parser.OperatorName, types []uint32) (operands []uint32, ret uint32, err error) {
	defer recoverUnresolved("operator "+op.String(), &err)
	oid, ambiguous := c.selectOperator(op, types)
	if oid == 0 {
		return nil, 0, c.operatorError(op, types, ambiguous)
	}
	o := c.Oper(oid)
	if o == nil {
		Fail("its operand types or function")
	}
	operands = []uint32{o.Left, o.Right}
	if len(types) == 1 {
		operands = operands[1:]
	}
	ret, e := c.enforceGenericTypeConsistency(types, operands, o.Result, false)
	if e != nil {
		return nil, 0, e
	}
	return operands, ret, nil
}

// OperatorOfFunction is the name of a built-in operator that calls the built-in
// function, or "".
func (c *Catalog) OperatorOfFunction(oid uint32) string {
	for _, o := range c.operByCode[oid] {
		return o.Name
	}
	return ""
}

// OperatorOf is ResolveOperator for a caller that wants only the operator and
// recovers Unresolved: a prefix operator if left is 0.
func (c *Catalog) OperatorOf(name string, left, right uint32) *OperInfo {
	input := []uint32{left, right}
	if left == 0 {
		input = input[1:]
	}
	oid, _ := c.selectOperator(parser.OperatorName{Name: name}, input)
	o := c.Oper(oid)
	if o == nil || o.Code == 0 {
		Fail("no operator " + name)
	}
	return o
}

// InputTypes are the types that the operands of `left name right` are converted to.
func (c *Catalog) InputTypes(name string, left, right uint32) (l, r uint32, ok bool) {
	oid, _ := c.selectOperator(parser.OperatorName{Name: name}, []uint32{left, right})
	o := c.Oper(oid)
	if o == nil || IsPolymorphic(o.Left) || IsPolymorphic(o.Right) {
		return 0, 0, false
	}
	return o.Left, o.Right, true
}

// selectOperator returns the operator's OID, or 0 and whether several fit
// equally well.
func (c *Catalog) selectOperator(op parser.OperatorName, input []uint32) (oid uint32, ambiguous bool) {
	if stored, ok := catalog.StoredOID(op.Schema); ok {
		if c.mem == nil || c.mem.LookupUserOperatorByOID(stored) == nil {
			return 0, false
		}
		return stored, false
	}
	kind := byte('b')
	if len(input) == 1 {
		kind = 'l'
	}
	in := c
	if op.Schema == "" && len(input) == 2 {
		if oid := c.builtinOper(op.Name, input[0], input[1]); oid != 0 {
			return oid, false
		}
	}
	if op.Schema != "" {
		only := *c
		only.path = []string{c.realSchema(op.Schema)}
		if op.Schema != "pg_catalog" {
			// Not found in the implicit pg_catalog either.
			only.path = append(only.path, "pg_catalog")
		}
		in = &only
	}
	cands := in.operators(op.Name, kind)
	if op.Schema != "" {
		keep := cands[:0]
		for _, cd := range cands {
			if cd.pathpos == in.schemaPosition(c.realSchema(op.Schema)) {
				keep = append(keep, cd)
			}
		}
		cands = keep
	}
	if kind == 'l' {
		if oid := exactOper(cands, 0, input[0]); oid != 0 {
			return oid, false
		}
		for i := range cands {
			cands[i].Args = cands[i].Args[1:]
		}
	} else {
		l, r, unknown := input[0], input[1], false
		if l == UnknownOID {
			l, unknown = r, true
		} else if r == UnknownOID {
			r, unknown = l, true
		}
		if oid := exactOper(cands, l, r); oid != 0 {
			return oid, false
		}
		if unknown {
			if base := c.GetBaseType(l); base != l {
				if oid := exactOper(cands, base, base); oid != 0 {
					return oid, false
				}
			}
		}
	}
	match := c.matchArgTypes(input, cands)
	if len(match) > 1 {
		if match = c.FuncSelectCandidate(input, match); match == nil {
			return 0, true
		}
	}
	if len(match) == 0 {
		return 0, false
	}
	return match[0].OID, false
}

func (c *Catalog) operatorError(op parser.OperatorName, input []uint32, ambiguous bool) error {
	name := op.Name
	if op.Schema != "" {
		name = op.Schema + "." + name
	}
	sig := name + " " + c.FormatTypeBE(input[len(input)-1])
	if len(input) == 2 {
		sig = c.FormatTypeBE(input[0]) + " " + sig
	}
	e := &Error{Code: "42883", Message: "operator does not exist: " + sig,
		Hint: "No operator matches the given name and argument types. You might need to add explicit type casts."}
	if len(input) == 1 {
		e.Hint = "No operator matches the given name and argument type. You might need to add an explicit type cast."
	}
	if ambiguous {
		e.Code, e.Message = "42725", "operator is not unique: "+sig
		e.Hint = "Could not choose a best candidate operator. You might need to add explicit type casts."
	}
	return e
}

// operatorDisplay is generate_operator_name: qualified unless the bare name
// finds the same operator.
func (c *Catalog) operatorDisplay(o *OperInfo, nargs int) string {
	input := []uint32{o.Left, o.Right}
	if nargs == 1 {
		input = input[1:]
	}
	if oid, _ := c.selectOperator(parser.OperatorName{Name: o.Name}, input); oid == o.OID {
		return o.Name
	}
	return (&parser.OperatorName{Schema: o.Schema, Name: o.Name}).String()
}

// OperatorVisible says that the bare name finds the operator for operands of its own
// types: generate_operator_name then writes no schema.
func (c *Catalog) OperatorVisible(oid uint32) bool {
	o := c.Oper(oid)
	if o == nil {
		return false
	}
	nargs := 2
	if o.Left == 0 {
		nargs = 1
	}
	return c.operatorDisplay(o, nargs) == o.Name
}

// BinaryOpNames is pg_operator.oprname of the operators that have an OpCode.
var BinaryOpNames = map[parser.OpCode]string{
	parser.OpAdd: "+", parser.OpSub: "-", parser.OpMul: "*", parser.OpDiv: "/", parser.OpMod: "%", parser.OpPow: "^",
	parser.OpConcat: "||", parser.OpEq: "=", parser.OpLt: "<", parser.OpGt: ">", parser.OpLe: "<=", parser.OpGe: ">=", parser.OpNe: "<>",
	parser.OpLike: "~~", parser.OpNotLike: "!~~", parser.OpILike: "~~*", parser.OpNotILike: "!~~*",
	parser.OpRegexMatch: "~", parser.OpRegexIMatch: "~*", parser.OpRegexNoMatch: "!~", parser.OpRegexINoMatch: "!~*",
	parser.OpBitAnd: "&", parser.OpBitOr: "|", parser.OpBitXor: "#", parser.OpBitShiftLeft: "<<", parser.OpBitShiftRight: ">>",
	parser.OpContainedBy: "<@", parser.OpContains: "@>", parser.OpOverlap: "&&",
	parser.OpJSONGet: "->", parser.OpJSONGetText: "->>", parser.OpJSONPathGet: "#>", parser.OpJSONPathGetText: "#>>",
	parser.OpOverLeft: "&<", parser.OpOverRight: "&>", parser.OpAdjacent: "-|-",
}

// arrayTypeError is the error of make_scalar_array_op for a type without an array type.
func (c *Catalog) arrayTypeError(elem uint32) error {
	if t := c.Type(elem); t != nil && t.Array != 0 || IsPolymorphic(elem) {
		return nil
	}
	return &Error{Code: "42704", Message: "could not find array type for data type " + c.FormatTypeBE(elem)}
}
