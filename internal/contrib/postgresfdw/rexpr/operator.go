package rexpr

import (
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

func init() { optimizer.ResolveOperator = resolveOperator }

// estimators maps pg_proc's restriction estimators to a built-in operator that
// is estimated by them.
var estimators = map[uint32]parser.OpCode{
	101: parser.OpEq, 102: parser.OpNe, 103: parser.OpLt, 104: parser.OpGt, 336: parser.OpLe, 337: parser.OpGe,
}

// resolveOperator is optimizer.ResolveOperator: oper() and left_oper() with
// their errors, and the coercions of make_op and make_scalar_array_op. Builtin
// is also set next to an error that says nothing about user-defined operators.
func resolveOperator(cat catalog.Catalog, pos int, op parser.OperatorName, args []optimizer.Expr) (res *optimizer.OperatorResolution, err error) {
	c := NewCatalog(cat)
	for cur := cat; cur != nil; {
		if x, ok := cur.(*catalog.SearchPathCatalog); ok && x.OperatorSchemas != nil {
			c.path = x.OperatorSchemas()
		}
		u, ok := cur.(interface{ Unwrap() catalog.Catalog })
		if !ok {
			break
		}
		cur = u.Unwrap()
	}
	selected := false
	defer func() {
		if p := recover(); p != nil {
			u, ok := p.(unresolved)
			if !ok {
				panic(p)
			}
			res, err = &optimizer.OperatorResolution{Builtin: !selected}, &optimizer.PlanError{Pos: pos, Code: "0A000", Message: "cannot resolve operator " + op.String() + ": " + u.reason}
		}
	}()

	types := make([]uint32, len(args))
	for i, a := range args {
		types[i] = c.operandType(a)
	}
	input := append([]uint32(nil), types...)
	if op.Quantifier != "" {
		if arr := types[1]; arr != unknownOID {
			if input[1] = c.getBaseElementType(arr); input[1] == 0 {
				return nil, &optimizer.PlanError{Pos: pos, Code: "42809", Message: "op ANY/ALL (array) requires array on right side"}
			}
		}
	}
	if op.Schema != "" && !cat.SchemaExists(op.Schema, c.db) {
		return nil, &optimizer.PlanError{Pos: pos, Code: "3F000", Message: `schema "` + op.Schema + `" does not exist`}
	}
	oid, ambiguous := c.selectOperator(op, input)
	if oid == 0 {
		builtin := true
		if ambiguous {
			b, several := c.selectOperator(parser.OperatorName{Schema: "pg_catalog", Name: op.Name}, input)
			builtin = b != 0 || several
		}
		return &optimizer.OperatorResolution{Builtin: builtin}, c.operatorError(pos, op, input, ambiguous)
	}
	selected = oid >= FirstGenbkiObjectID
	o := c.Oper(oid)
	if o == nil {
		fail("its operand types or function")
	}
	if oid < FirstGenbkiObjectID {
		return &optimizer.OperatorResolution{Builtin: true}, nil
	}

	p := c.Proc(o.Code)
	declared := []uint32{o.Right}
	if o.Kind == 'b' {
		declared = []uint32{o.Left, o.Right}
	}
	result := c.enforceGenericTypeConsistency(input, declared, o.Result)
	call := &optimizer.OperatorCall{OID: o.OID, Schema: o.Schema, Name: o.Name, Quantifier: op.Quantifier,
		Proc: p.OID, ProcSchema: p.Schema, ProcName: p.Name, Strict: p.Strict, Volatile: p.Volatile, Cost: p.Cost}
	if u := c.mem.LookupUserOperatorByOID(oid); u != nil {
		call.Restrict = estimators[u.RestrictOID]
	}
	switch {
	case p.RetSet && op.Quantifier != "":
		return nil, &optimizer.PlanError{Pos: pos, Code: "42809", Message: "op ANY/ALL (array) requires operator not to return a set"}
	case p.RetSet:
		return nil, &optimizer.PlanError{Pos: pos, Code: "0A000", Message: "operators returning a set are not supported"}
	case op.Quantifier != "" && result != boolOID:
		return nil, &optimizer.PlanError{Pos: pos, Code: "42809", Message: "op ANY/ALL (array) requires operator to yield boolean"}
	}

	res = &optimizer.OperatorResolution{Call: call, Result: c.goopgTypeName(result), Display: c.operatorDisplay(o, len(args))}
	if op.Quantifier != "" {
		call.Elem = c.goopgTypeName(declared[1])
		if isPolymorphic(declared[1]) {
			call.Elem, declared[1] = c.goopgTypeName(input[1]), types[1]
		} else {
			t := c.Type(declared[1])
			if t == nil || t.Array == 0 {
				return nil, &optimizer.PlanError{Pos: pos, Code: "42704", Message: "could not find array type for data type " + c.formatType(declared[1])}
			}
			declared[1] = t.Array
		}
	}
	for i, d := range declared {
		if types[i] != d && !isPolymorphic(d) && (types[i] == unknownOID || !c.IsBinaryCoercible(types[i], d)) {
			res.Coerce[i] = c.goopgTypeName(d)
		}
	}
	if p.Schema == "" {
		for _, list := range c.operByName {
			for _, b := range list {
				if b.Code == p.OID && b.Kind == o.Kind && len(p.ArgTypes) == len(args) {
					res.BuiltinOperator = b.Name
				}
			}
		}
	}
	return res, nil
}

// operandType is exprType(). What the resolver cannot analyse has the type the
// planner gives it.
func (c *Catalog) operandType(e optimizer.Expr) uint32 {
	switch x := e.(type) {
	case *optimizer.StringConst:
		if untypedLiteral(x) {
			return unknownOID
		}
	case *optimizer.NullConst:
		if rawNull(x) {
			return unknownOID
		}
	}
	s := &Scope{Catalog: c, JoinScope: true, typeOnly: true, Outer: func(x optimizer.Expr) (Base, bool) {
		b := Base{TypeOID: c.typeByGoopgName(optimizer.ExprType(x)), TypeMod: -1}
		return b, b.TypeOID != 0
	}}
	typ := uint32(0)
	s.run(func(r *resolver) Node {
		n := r.expr(e)
		typ = n.Type()
		fail("only the type is wanted")
		return nil
	})
	if typ != 0 {
		return typ
	}
	t := optimizer.ExprType(e)
	if t.Name == optimizer.UnknownTypeName {
		return unknownOID
	}
	if typ = c.typeByGoopgName(t); typ == 0 {
		fail("operand of type " + t.Name)
	}
	return typ
}

// selectOperator returns the operator's OID, or 0 and whether several fit
// equally well.
func (c *Catalog) selectOperator(op parser.OperatorName, input []uint32) (oid uint32, ambiguous bool) {
	kind := byte('b')
	if len(input) == 1 {
		kind = 'l'
	}
	in := c
	if op.Schema != "" {
		only := *c
		only.path = []string{op.Schema}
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
			if cd.pathpos == in.schemaPosition(op.Schema) {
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
			cands[i].args = cands[i].args[1:]
		}
	} else {
		l, r, unknown := input[0], input[1], false
		if l == unknownOID {
			l, unknown = r, true
		} else if r == unknownOID {
			r, unknown = l, true
		}
		if oid := exactOper(cands, l, r); oid != 0 {
			return oid, false
		}
		if unknown {
			if base := c.getBaseType(l); base != l {
				if oid := exactOper(cands, base, base); oid != 0 {
					return oid, false
				}
			}
		}
	}
	var match []candidate
	for _, cd := range cands {
		if c.canCoerceType(input, cd.args, coerceImplicit) {
			match = append(match, cd)
		}
	}
	if len(match) > 1 {
		if match = c.funcSelectCandidate(input, match); match == nil {
			return 0, true
		}
	}
	if len(match) == 0 {
		return 0, false
	}
	return match[0].oid, false
}

func (c *Catalog) operatorError(pos int, op parser.OperatorName, input []uint32, ambiguous bool) error {
	name := op.Name
	if op.Schema != "" {
		name = op.Schema + "." + name
	}
	sig := name + " " + c.formatType(input[len(input)-1])
	if len(input) == 2 {
		sig = c.formatType(input[0]) + " " + sig
	}
	e := &optimizer.PlanError{Pos: pos, Code: "42883", Message: "operator does not exist: " + sig,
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

// formatType is format_type_be: the schema is shown for types outside
// search_path.
func (c *Catalog) formatType(oid uint32) string {
	s := c.FormatType(oid, -1)
	if t := c.Type(oid); t != nil && t.Elem != 0 {
		if e := c.Type(t.Elem); e != nil && t.Subscript == 'a' {
			t = e
		}
		if t.Schema != "" && c.schemaPosition(t.Schema) >= 0 {
			s = strings.TrimPrefix(s, quoteIdent(t.Schema)+".")
		}
	} else if t != nil && t.Schema != "" && c.schemaPosition(t.Schema) >= 0 {
		s = strings.TrimPrefix(s, quoteIdent(t.Schema)+".")
	}
	return s
}

// goopgTypeName is the name goopg's planner and executor use for a type.
func (c *Catalog) goopgTypeName(oid uint32) string {
	t := c.Type(oid)
	if t == nil {
		fail("type of an operand")
	}
	if t.Subscript == 'a' {
		if e := c.Type(t.Elem); e != nil {
			return e.Name + "[]"
		}
	}
	return t.Name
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

// operatorCall is an operator the planner has already looked up.
func (r *resolver) operatorCall(x *optimizer.FuncCall) Node {
	o := r.c.Oper(x.Op.OID)
	if o == nil {
		fail("operator " + x.Op.Name)
	}
	args := r.exprs(x.Args)
	if x.Op.Quantifier != "" {
		return r.scalarArrayOpExpr(o, x.Op.Quantifier == "ANY", args[0], args[1])
	}
	if o.Kind == 'l' {
		return r.opExpr(o, []uint32{o.Right}, args...)
	}
	return r.opExpr(o, []uint32{o.Left, o.Right}, args...)
}
