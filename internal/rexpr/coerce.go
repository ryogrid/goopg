package rexpr

// Coercion of nodes, after parse_coerce.c. Function names follow the C ones;
// the decisions over types are in parsefunc.

import (
	"strconv"

	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// coerceType is coerce_type.
func (r *resolver) coerceType(n Node, target uint32, typmod int32, cc parsefunc.CoercionContext, form CoercionForm) Node {
	c := r.c
	input := n.Type()
	if target == input {
		return n
	}
	switch target {
	case parsefunc.AnyOID, parsefunc.AnyElementOID, parsefunc.AnyNonArrayOID, parsefunc.AnyCompatibleOID, parsefunc.AnyCompatibleNonArrayOID:
		return n
	case parsefunc.AnyArrayOID, parsefunc.AnyEnumOID, parsefunc.AnyRangeOID, parsefunc.AnyMultirangeOID, parsefunc.AnyCompatibleArrayOID, parsefunc.AnyCompatibleRangeOID, parsefunc.AnyCompatibleMultirangeOID:
		if input != parsefunc.UnknownOID {
			if base := c.GetBaseType(input); base != input {
				return &RelabelType{Base: Base{TypeOID: base, TypeMod: -1}, Arg: n, Format: form}
			}
			return n
		}
	}
	if input == parsefunc.UnknownOID {
		switch x := n.(type) {
		case *Const:
			baseMod := typmod
			base := c.GetBaseTypeAndTypmod(target, &baseMod)
			if base != target {
				parsefunc.Fail("coercion to a domain")
			}
			inMod := int32(-1)
			if base == parsefunc.IntervalOID {
				inMod = baseMod
			}
			t := c.Type(base)
			if t == nil {
				parsefunc.Fail("unknown type")
			}
			con := &Const{Base: Base{TypeOID: base, TypeMod: inMod, Collation: t.Collation}, IsNull: x.IsNull}
			if !x.IsNull {
				con.Value, con.Object = r.value(base, inMod, x.Value)
			}
			return con
		case *Param:
			// variable_coerce_param_hook: the first use decides the type.
			if c.TypType(target) == 'd' {
				parsefunc.Fail("parameter of a domain type")
			}
			t := c.Type(target)
			if t == nil {
				parsefunc.Fail("unknown type")
			}
			if known, ok := r.paramTypes[x.ID]; ok && known != target {
				parsefunc.Fail("inconsistent types deduced for parameter")
			}
			r.paramTypes[x.ID] = target
			p := *x
			p.Base = Base{TypeOID: target, TypeMod: -1, Collation: t.Collation}
			return &p
		}
	}
	if x, ok := n.(*CollateExpr); ok {
		res := r.coerceType(x.Arg, target, typmod, cc, form)
		if c.TypCollation(target) != 0 {
			return &CollateExpr{Base: Base{TypeOID: res.Type(), TypeMod: res.Typmod(), Collation: x.Collation}, Arg: res}
		}
		return res
	}
	path, fn := c.FindCoercionPathway(target, input, cc)
	if path == parsefunc.PathNone {
		if target == parsefunc.RecordOID && c.IsComplex(input) || target == parsefunc.RecordArrayOID && c.IsComplexArray(input) {
			return n
		}
		parsefunc.Fail("no coercion pathway")
	}
	if c.TypType(target) == 'd' {
		parsefunc.Fail("coercion to a domain")
	}
	if path == parsefunc.PathRelabel {
		return &RelabelType{Base: Base{TypeOID: target, TypeMod: -1}, Arg: n, Format: form}
	}
	return r.buildCoercion(n, path, fn, target, typmod, cc, form)
}

func (r *resolver) buildCoercion(n Node, path parsefunc.CoercionPath, fn, target uint32, typmod int32, cc parsefunc.CoercionContext, form CoercionForm) Node {
	switch path {
	case parsefunc.PathFunc:
		p := r.c.Proc(fn)
		if p == nil {
			parsefunc.Fail("unknown cast function")
		}
		args := []Node{n}
		if len(p.ArgTypes) >= 2 {
			args = append(args, intConst(typmod))
		}
		if len(p.ArgTypes) == 3 {
			args = append(args, boolConst(cc == parsefunc.CoerceExplicit))
		}
		f := &FuncExpr{Base: Base{TypeOID: target, TypeMod: -1}, Func: fn, Args: args, Format: form}
		if len(args) >= 2 {
			f.TypeMod = typmod // exprIsLengthCoercion
		}
		return f
	case parsefunc.PathArrayCoerce:
		srcElem := r.c.GetBaseElementType(n.Type())
		test := &CaseTestExpr{Base{TypeOID: srcElem, TypeMod: n.Typmod()}}
		elem := r.coerceToTargetType(test, r.c.GetElementType(target), typmod, cc, form)
		if elem == nil {
			parsefunc.Fail("array element coercion")
		}
		return &Other{Base: Base{TypeOID: target, TypeMod: elem.Typmod()}, Kind: "ArrayCoerceExpr", Args: []Node{n}}
	}
	return &CoerceViaIO{Base: Base{TypeOID: target, TypeMod: -1}, Arg: n, Format: form}
}

// coerceToTargetType is coerce_to_target_type; nil when there is no cast.
func (r *resolver) coerceToTargetType(n Node, target uint32, typmod int32, cc parsefunc.CoercionContext, form CoercionForm) Node {
	if !r.c.CanCoerceType([]uint32{n.Type()}, []uint32{target}, cc) {
		return nil
	}
	orig, collate := n.(*CollateExpr)
	for {
		x, ok := n.(*CollateExpr)
		if !ok {
			break
		}
		n = x.Arg
	}
	res := r.coerceType(n, target, typmod, cc, form)
	_, isConst := res.(*Const)
	res = r.coerceTypeTypmod(res, target, typmod, cc, form, res != n && !isConst)
	if collate && r.c.TypCollation(target) != 0 {
		return &CollateExpr{Base: Base{TypeOID: res.Type(), TypeMod: res.Typmod(), Collation: orig.Collation}, Arg: res}
	}
	return res
}

func (r *resolver) coerceTypeTypmod(n Node, target uint32, typmod int32, cc parsefunc.CoercionContext, form CoercionForm, hide bool) Node {
	if typmod == n.Typmod() {
		return n
	}
	if hide {
		switch x := n.(type) {
		case *FuncExpr:
			x.Format = ImplicitCast
		case *RelabelType:
			x.Format = ImplicitCast
		case *CoerceViaIO:
			x.Format = ImplicitCast
		}
	}
	if typmod >= 0 {
		if path, fn := r.c.FindTypmodCoercionFunction(target); path != parsefunc.PathNone {
			return r.buildCoercion(n, path, fn, target, typmod, cc, form)
		}
	}
	return applyRelabelType(n, target, typmod, n.Coll(), form)
}

// applyRelabelType is nodeFuncs.c's.
func applyRelabelType(n Node, typ uint32, typmod int32, coll uint32, form CoercionForm) Node {
	for {
		x, ok := n.(*RelabelType)
		if !ok {
			break
		}
		n = x.Arg
	}
	b := Base{TypeOID: typ, TypeMod: typmod, Collation: coll}
	if x, ok := n.(*Const); ok {
		return &Const{Base: b, Value: relabelText(x, typ), IsNull: x.IsNull}
	}
	if n.Type() == typ && n.Typmod() == typmod && n.Coll() == coll {
		return n
	}
	return &RelabelType{Base: b, Arg: n, Format: form}
}

// relabelText is the text c has as a value of another type with the same
// representation, whose output function may print it differently.
func relabelText(c *Const, typ uint32) string {
	from := c.TypeOID
	character := func(t uint32) bool {
		return t == parsefunc.TextOID || t == parsefunc.VarcharOID || t == parsefunc.BpcharOID
	}
	bits := func(t uint32) bool { return t == parsefunc.BitOID || t == parsefunc.VarbitOID }
	switch {
	case c.IsNull || from == typ || character(from) && character(typ) || bits(from) && bits(typ):
		return c.Value
	case typ == parsefunc.OIDOID && (c.Object != 0 || c.Value == "-"):
		return strconv.FormatUint(uint64(c.Object), 10)
	case from == parsefunc.Int4OID && typ == parsefunc.OIDOID:
		if n, err := strconv.ParseInt(c.Value, 10, 32); err == nil {
			return strconv.FormatUint(uint64(uint32(n)), 10)
		}
	case from == parsefunc.OIDOID && typ == parsefunc.Int4OID:
		if n, err := strconv.ParseUint(c.Value, 10, 32); err == nil {
			return strconv.Itoa(int(int32(n)))
		}
	}
	parsefunc.Fail("constant relabeled to another type")
	return ""
}

func (r *resolver) coerceToBoolean(n Node) Node {
	if n.Type() == parsefunc.BoolOID {
		return n
	}
	if n = r.coerceToTargetType(n, parsefunc.BoolOID, -1, parsefunc.CoerceAssignment, ImplicitCast); n == nil {
		parsefunc.Fail("not a boolean")
	}
	return n
}

func (r *resolver) coerceToCommonType(n Node, target uint32) Node {
	if n.Type() == target {
		return n
	}
	if !r.c.CanCoerceType([]uint32{n.Type()}, []uint32{target}, parsefunc.CoerceImplicit) {
		parsefunc.Fail("no common type")
	}
	return r.coerceType(n, target, -1, parsefunc.CoerceImplicit, ImplicitCast)
}

func intConst(v int32) *Const {
	return &Const{Base: Base{TypeOID: parsefunc.Int4OID, TypeMod: -1}, Value: strconv.Itoa(int(v))}
}

func boolConst(v bool) *Const {
	c := &Const{Base: Base{TypeOID: parsefunc.BoolOID, TypeMod: -1}, Value: "f"}
	if v {
		c.Value = "t"
	}
	return c
}

func nullConst(typ uint32, typmod int32, coll uint32) *Const {
	return &Const{Base: Base{TypeOID: typ, TypeMod: typmod, Collation: coll}, IsNull: true}
}

func isNullConst(n Node) bool {
	c, ok := n.(*Const)
	return ok && c.IsNull
}
