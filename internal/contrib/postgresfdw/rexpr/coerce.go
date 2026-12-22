package rexpr

// Type coercion, after parse_coerce.c. Function names follow the C ones.

import "strconv"

type coercionContext uint8

const (
	coerceImplicit coercionContext = iota
	coerceAssignment
	coerceExplicit
)

type coercionPath uint8

const (
	pathNone coercionPath = iota
	pathFunc
	pathRelabel
	pathArrayCoerce
	pathViaIO
)

func isPolymorphic(t uint32) bool { return isPolymorphicFamily1(t) || isPolymorphicFamily2(t) }

func isPolymorphicFamily1(t uint32) bool {
	switch t {
	case anyElementOID, anyArrayOID, anyNonArrayOID, anyEnumOID, anyRangeOID, anyMultirangeOID:
		return true
	}
	return false
}

func isPolymorphicFamily2(t uint32) bool {
	switch t {
	case anyCompatibleOID, anyCompatibleArrayOID, anyCompatibleNonArrayOID, anyCompatibleRangeOID, anyCompatibleMultirangeOID:
		return true
	}
	return false
}

// isComplex is ISCOMPLEX: the type is a (named) composite.
func (c *Catalog) isComplex(oid uint32) bool { return c.typType(c.getBaseType(oid)) == 'c' }

func (c *Catalog) isComplexArray(oid uint32) bool {
	e := c.getElementType(oid)
	return e != 0 && c.isComplex(e)
}

// IsBinaryCoercible is parse_coerce.c's.
func (c *Catalog) IsBinaryCoercible(src, target uint32) bool {
	if src == target {
		return true
	}
	switch target {
	case anyOID, anyElementOID, anyCompatibleOID:
		return true
	}
	src = c.getBaseType(src)
	if src == target {
		return true
	}
	ok := false
	switch target {
	case anyArrayOID, anyCompatibleArrayOID:
		ok = c.isArray(src)
	case anyNonArrayOID, anyCompatibleNonArrayOID:
		ok = !c.isArray(src)
	case anyEnumOID:
		ok = c.typType(src) == 'e'
	case anyRangeOID, anyCompatibleRangeOID:
		ok = c.typType(src) == 'r'
	case anyMultirangeOID, anyCompatibleMultirangeOID:
		ok = c.typType(src) == 'm'
	case recordOID:
		ok = c.isComplex(src)
	case recordArrayOID:
		ok = c.isComplexArray(src)
	}
	if ok {
		return true
	}
	ci, found := c.cast(src, target)
	return found && ci.method == 'b' && ci.context == 'i'
}

func (c *Catalog) findCoercionPathway(target, source uint32, cc coercionContext) (coercionPath, uint32) {
	source, target = c.getBaseType(source), c.getBaseType(target)
	if source == target {
		return pathRelabel, 0
	}
	if ci, ok := c.cast(source, target); ok {
		need := coerceExplicit
		switch ci.context {
		case 'i':
			need = coerceImplicit
		case 'a':
			need = coerceAssignment
		}
		if cc < need {
			return pathNone, 0
		}
		switch ci.method {
		case 'f':
			return pathFunc, ci.fn
		case 'i':
			return pathViaIO, 0
		}
		return pathRelabel, 0
	}
	if target != oidvectorOID && target != int2vectorOID {
		te, se := c.getElementType(target), c.getElementType(source)
		if te != 0 && se != 0 {
			if p, _ := c.findCoercionPathway(te, se, cc); p != pathNone {
				return pathArrayCoerce, 0
			}
		}
	}
	if tc, _ := c.category(target); cc >= coerceAssignment && tc == 'S' {
		return pathViaIO, 0
	}
	if sc, _ := c.category(source); cc >= coerceExplicit && sc == 'S' {
		return pathViaIO, 0
	}
	return pathNone, 0
}

func (c *Catalog) findTypmodCoercionFunction(oid uint32) (coercionPath, uint32) {
	path := pathFunc
	if t := c.Type(oid); t != nil && t.Subscript == 'a' {
		oid, path = t.Elem, pathArrayCoerce
	}
	if ci, ok := c.cast(oid, oid); ok && ci.fn != 0 {
		return path, ci.fn
	}
	return pathNone, 0
}

func (c *Catalog) canCoerceType(input, target []uint32, cc coercionContext) bool {
	generics := false
	for i := range input {
		in, to := input[i], target[i]
		if in == to || to == anyOID {
			continue
		}
		if isPolymorphic(to) {
			generics = true
			continue
		}
		if in == unknownOID {
			continue
		}
		if p, _ := c.findCoercionPathway(to, in, cc); p != pathNone {
			continue
		}
		if in == recordOID && c.isComplex(to) || to == recordOID && c.isComplex(in) || to == recordArrayOID && c.isComplexArray(in) {
			continue
		}
		return false
	}
	return !generics || c.checkGenericTypeConsistency(input, target)
}

// selectCommonType is select_common_type_from_oids; 0 when the types do not
// match.
func (c *Catalog) selectCommonType(types []uint32) uint32 {
	ptype := types[0]
	i := 1
	if ptype != unknownOID {
		for ; i < len(types); i++ {
			if types[i] != ptype {
				break
			}
		}
		if i == len(types) {
			return ptype
		}
	}
	ptype = c.getBaseType(ptype)
	pcat, ppref := c.category(ptype)
	for ; i < len(types); i++ {
		ntype := c.getBaseType(types[i])
		if ntype == unknownOID || ntype == ptype {
			continue
		}
		ncat, npref := c.category(ntype)
		switch {
		case ptype == unknownOID:
			ptype, pcat, ppref = ntype, ncat, npref
		case ncat != pcat:
			return 0
		case !ppref && c.canCoerceType([]uint32{ptype}, []uint32{ntype}, coerceImplicit) &&
			!c.canCoerceType([]uint32{ntype}, []uint32{ptype}, coerceImplicit):
			ptype, pcat, ppref = ntype, ncat, npref
		}
	}
	if ptype == unknownOID {
		return textOID
	}
	return ptype
}

func (c *Catalog) verifyCommonType(common uint32, types []uint32) bool {
	for _, t := range types {
		if !c.canCoerceType([]uint32{t}, []uint32{common}, coerceImplicit) {
			return false
		}
	}
	return true
}

// polyTypes is what the actual arguments determine for the polymorphic ones.
type polyTypes struct {
	elem, array, rng, multi         uint32
	cElem, cArray, cRange, cMulti   uint32
	anyFamily1, anyFamily2, unknown bool
}

// resolvePolymorphic is the analysis check_generic_type_consistency and
// enforce_generic_type_consistency share. strict adds the checks only the
// latter makes. Pseudo-typed actual arguments, which only catalogs have, fail.
func (c *Catalog) resolvePolymorphic(actual, declared []uint32, rettype uint32, strict bool) (polyTypes, bool) {
	var p polyTypes
	var none polyTypes
	nonarray, enum := false, false
	cNonarray := false
	var cRangeElem uint32
	var common []uint32
	if strict {
		nonarray, enum = rettype == anyNonArrayOID, rettype == anyEnumOID
		cNonarray = rettype == anyCompatibleNonArrayOID
	}
	wantMulti := strict && rettype == anyMultirangeOID
	wantCArray := strict && rettype == anyCompatibleArrayOID
	wantCRange := strict && rettype == anyCompatibleRangeOID
	wantCMulti := strict && rettype == anyCompatibleMultirangeOID
	set := func(slot *uint32, t uint32) bool {
		if *slot != 0 && *slot != t {
			return false
		}
		*slot = t
		return true
	}
	for i, d := range declared {
		if !isPolymorphic(d) {
			continue
		}
		a := actual[i]
		if isPolymorphicFamily1(d) {
			p.anyFamily1 = true
		} else {
			p.anyFamily2 = true
		}
		switch d {
		case anyNonArrayOID:
			nonarray = true
		case anyEnumOID:
			enum = true
		case anyMultirangeOID:
			wantMulti = true
		case anyCompatibleNonArrayOID:
			cNonarray = true
		case anyCompatibleArrayOID:
			wantCArray = true
		case anyCompatibleRangeOID:
			wantCRange = true
		case anyCompatibleMultirangeOID:
			wantCMulti = true
		}
		if a == unknownOID {
			if isPolymorphicFamily1(d) {
				p.unknown = true
			}
			continue
		}
		if isPolymorphic(a) {
			return none, false
		}
		ok := true
		switch d {
		case anyElementOID, anyNonArrayOID, anyEnumOID:
			ok = set(&p.elem, a)
		case anyArrayOID:
			ok = set(&p.array, c.getBaseType(a))
		case anyRangeOID:
			ok = set(&p.rng, c.getBaseType(a))
		case anyMultirangeOID:
			ok = set(&p.multi, c.getBaseType(a))
		case anyCompatibleOID, anyCompatibleNonArrayOID:
			common = append(common, a)
		case anyCompatibleArrayOID:
			e := c.getElementType(c.getBaseType(a))
			ok = e != 0
			common = append(common, e)
		case anyCompatibleRangeOID:
			a = c.getBaseType(a)
			if p.cRange != 0 {
				ok = p.cRange == a
				break
			}
			r, found := c.rangeByOID(a)
			p.cRange, cRangeElem, ok = a, r.sub, found
			common = append(common, r.sub)
		case anyCompatibleMultirangeOID:
			ok = set(&p.cMulti, c.getBaseType(a))
		}
		if !ok {
			return none, false
		}
	}
	if p.array != 0 {
		e := c.getElementType(p.array)
		if e == 0 || !set(&p.elem, e) {
			return none, false
		}
	}
	if p.multi != 0 {
		r, ok := c.rangeByMultirange(p.multi)
		if !ok || !set(&p.rng, r.oid) {
			return none, false
		}
	} else if wantMulti && p.rng != 0 {
		r, _ := c.rangeByOID(p.rng)
		p.multi = r.multi
	}
	if p.rng != 0 {
		r, ok := c.rangeByOID(p.rng)
		if !ok || !set(&p.elem, r.sub) {
			return none, false
		}
	}
	if strict && p.anyFamily1 && p.elem == 0 {
		return none, false
	}
	if nonarray && p.anyFamily1 && c.isArray(c.getBaseType(p.elem)) {
		return none, false
	}
	if enum && p.anyFamily1 && c.typType(p.elem) != 'e' && (strict || p.elem != 0) {
		return none, false
	}
	if enum && !strict && p.elem == 0 {
		return none, false // type_is_enum(InvalidOid)
	}
	if !p.anyFamily2 {
		return p, true
	}
	if p.cMulti != 0 {
		r, ok := c.rangeByMultirange(p.cMulti)
		if !ok {
			return none, false
		}
		if p.cRange != 0 && p.cRange != r.oid {
			return none, false
		}
		if p.cRange == 0 {
			p.cRange, cRangeElem = r.oid, r.sub
			common = append(common, r.sub)
		}
	} else if wantCMulti && p.cRange != 0 {
		r, _ := c.rangeByOID(p.cRange)
		p.cMulti = r.multi
	}
	if len(common) == 0 {
		if strict && (wantCRange || wantCMulti) {
			return none, false
		}
		p.cElem, p.cArray = textOID, textArrayOID
		return p, true
	}
	p.cElem = c.selectCommonType(common)
	if p.cElem == 0 || !c.verifyCommonType(p.cElem, common) {
		return none, false
	}
	if cNonarray && c.isArray(c.getBaseType(p.cElem)) {
		return none, false
	}
	if cRangeElem != 0 && cRangeElem != p.cElem {
		return none, false
	}
	if strict {
		if wantCArray {
			if t := c.Type(p.cElem); t != nil {
				p.cArray = t.Array
			}
			if p.cArray == 0 {
				return none, false
			}
		}
		if wantCRange && p.cRange == 0 || wantCMulti && p.cMulti == 0 {
			return none, false
		}
	}
	return p, true
}

func (c *Catalog) checkGenericTypeConsistency(actual, declared []uint32) bool {
	_, ok := c.resolvePolymorphic(actual, declared, 0, false)
	return ok
}

// enforceGenericTypeConsistency replaces polymorphic entries of declared by the
// types to coerce to and returns the actual result type.
func (c *Catalog) enforceGenericTypeConsistency(actual, declared []uint32, rettype uint32) uint32 {
	p, ok := c.resolvePolymorphic(actual, declared, rettype, true)
	if !ok {
		fail("polymorphic argument types do not agree")
	}
	if !p.anyFamily1 && !p.anyFamily2 {
		if isPolymorphic(rettype) {
			fail("polymorphic result without polymorphic arguments")
		}
		return rettype
	}
	concrete := func(t uint32) uint32 {
		r := uint32(0)
		switch t {
		case anyElementOID, anyNonArrayOID, anyEnumOID:
			r = p.elem
		case anyArrayOID:
			if r = p.array; r == 0 {
				if e := c.Type(p.elem); e != nil {
					r = e.Array
				}
			}
		case anyRangeOID:
			r = p.rng
		case anyMultirangeOID:
			r = p.multi
		case anyCompatibleOID, anyCompatibleNonArrayOID:
			r = p.cElem
		case anyCompatibleArrayOID:
			r = p.cArray
		case anyCompatibleRangeOID:
			r = p.cRange
		case anyCompatibleMultirangeOID:
			r = p.cMulti
		default:
			return t
		}
		if r == 0 {
			fail("polymorphic type cannot be determined")
		}
		return r
	}
	for i, d := range declared {
		if isPolymorphicFamily2(d) || isPolymorphicFamily1(d) && actual[i] == unknownOID {
			declared[i] = concrete(d)
		}
	}
	return concrete(rettype)
}

// coerceType is coerce_type.
func (r *resolver) coerceType(n Node, target uint32, typmod int32, cc coercionContext, form CoercionForm) Node {
	c := r.c
	input := n.Type()
	if target == input {
		return n
	}
	switch target {
	case anyOID, anyElementOID, anyNonArrayOID, anyCompatibleOID, anyCompatibleNonArrayOID:
		return n
	case anyArrayOID, anyEnumOID, anyRangeOID, anyMultirangeOID, anyCompatibleArrayOID, anyCompatibleRangeOID, anyCompatibleMultirangeOID:
		if input != unknownOID {
			if base := c.getBaseType(input); base != input {
				return &RelabelType{Base: Base{TypeOID: base, TypeMod: -1}, Arg: n, Format: form}
			}
			return n
		}
	}
	if input == unknownOID {
		switch x := n.(type) {
		case *Const:
			baseMod := typmod
			base := c.getBaseTypeAndTypmod(target, &baseMod)
			if base != target {
				fail("coercion to a domain")
			}
			inMod := int32(-1)
			if base == intervalOID {
				inMod = baseMod
			}
			t := c.Type(base)
			if t == nil {
				fail("unknown type")
			}
			con := &Const{Base: Base{TypeOID: base, TypeMod: inMod, Collation: t.Collation}, IsNull: x.IsNull}
			if !x.IsNull {
				con.Value = r.input(base, inMod, x.Value)
			}
			return con
		case *Param:
			// variable_coerce_param_hook: the first use decides the type.
			if c.typType(target) == 'd' {
				fail("parameter of a domain type")
			}
			t := c.Type(target)
			if t == nil {
				fail("unknown type")
			}
			if known, ok := r.paramTypes[x.ID]; ok && known != target {
				fail("inconsistent types deduced for parameter")
			}
			r.paramTypes[x.ID] = target
			p := *x
			p.Base = Base{TypeOID: target, TypeMod: -1, Collation: t.Collation}
			return &p
		}
	}
	if x, ok := n.(*CollateExpr); ok {
		res := r.coerceType(x.Arg, target, typmod, cc, form)
		if c.typCollation(target) != 0 {
			return &CollateExpr{Base: Base{TypeOID: res.Type(), TypeMod: res.Typmod(), Collation: x.Collation}, Arg: res}
		}
		return res
	}
	path, fn := c.findCoercionPathway(target, input, cc)
	if path == pathNone {
		if target == recordOID && c.isComplex(input) || target == recordArrayOID && c.isComplexArray(input) {
			return n
		}
		fail("no coercion pathway")
	}
	if c.typType(target) == 'd' {
		fail("coercion to a domain")
	}
	if path == pathRelabel {
		return &RelabelType{Base: Base{TypeOID: target, TypeMod: -1}, Arg: n, Format: form}
	}
	return r.buildCoercion(n, path, fn, target, typmod, cc, form)
}

func (r *resolver) buildCoercion(n Node, path coercionPath, fn, target uint32, typmod int32, cc coercionContext, form CoercionForm) Node {
	switch path {
	case pathFunc:
		p := r.c.Proc(fn)
		if p == nil {
			fail("unknown cast function")
		}
		args := []Node{n}
		if len(p.ArgTypes) >= 2 {
			args = append(args, intConst(typmod))
		}
		if len(p.ArgTypes) == 3 {
			args = append(args, boolConst(cc == coerceExplicit))
		}
		f := &FuncExpr{Base: Base{TypeOID: target, TypeMod: -1}, Func: fn, Args: args, Format: form}
		if len(args) >= 2 {
			f.TypeMod = typmod // exprIsLengthCoercion
		}
		return f
	case pathArrayCoerce:
		srcElem := r.c.getBaseElementType(n.Type())
		test := &CaseTestExpr{Base{TypeOID: srcElem, TypeMod: n.Typmod()}}
		elem := r.coerceToTargetType(test, r.c.getElementType(target), typmod, cc, form)
		if elem == nil {
			fail("array element coercion")
		}
		return &Other{Base: Base{TypeOID: target, TypeMod: elem.Typmod()}, Kind: "ArrayCoerceExpr", Args: []Node{n}}
	}
	return &CoerceViaIO{Base: Base{TypeOID: target, TypeMod: -1}, Arg: n, Format: form}
}

// coerceToTargetType is coerce_to_target_type; nil when there is no cast.
func (r *resolver) coerceToTargetType(n Node, target uint32, typmod int32, cc coercionContext, form CoercionForm) Node {
	if !r.c.canCoerceType([]uint32{n.Type()}, []uint32{target}, cc) {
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
	if collate && r.c.typCollation(target) != 0 {
		return &CollateExpr{Base: Base{TypeOID: res.Type(), TypeMod: res.Typmod(), Collation: orig.Collation}, Arg: res}
	}
	return res
}

func (r *resolver) coerceTypeTypmod(n Node, target uint32, typmod int32, cc coercionContext, form CoercionForm, hide bool) Node {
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
		if path, fn := r.c.findTypmodCoercionFunction(target); path != pathNone {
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
	character := func(t uint32) bool { return t == textOID || t == varcharOID || t == bpcharOID }
	bits := func(t uint32) bool { return t == bitOID || t == varbitOID }
	switch {
	case c.IsNull || from == typ || character(from) && character(typ) || bits(from) && bits(typ):
		return c.Value
	case from == int4OID && typ == oidOID:
		if n, err := strconv.ParseInt(c.Value, 10, 32); err == nil {
			return strconv.FormatUint(uint64(uint32(n)), 10)
		}
	case from == oidOID && typ == int4OID:
		if n, err := strconv.ParseUint(c.Value, 10, 32); err == nil {
			return strconv.Itoa(int(int32(n)))
		}
	}
	fail("constant relabeled to another type")
	return ""
}

func (r *resolver) coerceToBoolean(n Node) Node {
	if n.Type() == boolOID {
		return n
	}
	if n = r.coerceToTargetType(n, boolOID, -1, coerceAssignment, ImplicitCast); n == nil {
		fail("not a boolean")
	}
	return n
}

func (r *resolver) coerceToCommonType(n Node, target uint32) Node {
	if n.Type() == target {
		return n
	}
	if !r.c.canCoerceType([]uint32{n.Type()}, []uint32{target}, coerceImplicit) {
		fail("no common type")
	}
	return r.coerceType(n, target, -1, coerceImplicit, ImplicitCast)
}

func intConst(v int32) *Const {
	return &Const{Base: Base{TypeOID: int4OID, TypeMod: -1}, Value: strconv.Itoa(int(v))}
}

func boolConst(v bool) *Const {
	c := &Const{Base: Base{TypeOID: boolOID, TypeMod: -1}, Value: "f"}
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
