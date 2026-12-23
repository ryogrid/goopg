package parsefunc

// Type coercion, after parse_coerce.c. Function names follow the C ones.

type CoercionContext uint8

const (
	CoerceImplicit CoercionContext = iota
	CoerceAssignment
	CoerceExplicit
)

type CoercionPath uint8

const (
	PathNone CoercionPath = iota
	PathFunc
	PathRelabel
	PathArrayCoerce
	PathViaIO
)

func IsPolymorphic(t uint32) bool { return isPolymorphicFamily1(t) || isPolymorphicFamily2(t) }

func isPolymorphicFamily1(t uint32) bool {
	switch t {
	case AnyElementOID, AnyArrayOID, AnyNonArrayOID, AnyEnumOID, AnyRangeOID, AnyMultirangeOID:
		return true
	}
	return false
}

func isPolymorphicFamily2(t uint32) bool {
	switch t {
	case AnyCompatibleOID, AnyCompatibleArrayOID, AnyCompatibleNonArrayOID, AnyCompatibleRangeOID, AnyCompatibleMultirangeOID:
		return true
	}
	return false
}

// IsComplex is ISCOMPLEX: the type is a (named) composite.
func (c *Catalog) IsComplex(oid uint32) bool { return c.TypType(c.GetBaseType(oid)) == 'c' }

func (c *Catalog) IsComplexArray(oid uint32) bool {
	e := c.GetElementType(oid)
	return e != 0 && c.IsComplex(e)
}

// IsBinaryCoercible is parse_coerce.c's.
func (c *Catalog) IsBinaryCoercible(src, target uint32) bool {
	if src == target {
		return true
	}
	switch target {
	case AnyOID, AnyElementOID, AnyCompatibleOID:
		return true
	}
	src = c.GetBaseType(src)
	if src == target {
		return true
	}
	ok := false
	switch target {
	case AnyArrayOID, AnyCompatibleArrayOID:
		ok = c.IsArray(src)
	case AnyNonArrayOID, AnyCompatibleNonArrayOID:
		ok = !c.IsArray(src)
	case AnyEnumOID:
		ok = c.TypType(src) == 'e'
	case AnyRangeOID, AnyCompatibleRangeOID:
		ok = c.TypType(src) == 'r'
	case AnyMultirangeOID, AnyCompatibleMultirangeOID:
		ok = c.TypType(src) == 'm'
	case RecordOID:
		ok = c.IsComplex(src)
	case RecordArrayOID:
		ok = c.IsComplexArray(src)
	}
	if ok {
		return true
	}
	ci, found := c.cast(src, target)
	return found && ci.method == 'b' && ci.context == 'i'
}

func (c *Catalog) FindCoercionPathway(target, source uint32, cc CoercionContext) (CoercionPath, uint32) {
	source, target = c.GetBaseType(source), c.GetBaseType(target)
	if source == target {
		return PathRelabel, 0
	}
	if ci, ok := c.cast(source, target); ok {
		need := CoerceExplicit
		switch ci.context {
		case 'i':
			need = CoerceImplicit
		case 'a':
			need = CoerceAssignment
		}
		if cc < need {
			return PathNone, 0
		}
		switch ci.method {
		case 'f':
			return PathFunc, ci.fn
		case 'i':
			return PathViaIO, 0
		}
		return PathRelabel, 0
	}
	if target != OIDVectorOID && target != Int2VectorOID {
		te, se := c.GetElementType(target), c.GetElementType(source)
		if te != 0 && se != 0 {
			if p, _ := c.FindCoercionPathway(te, se, cc); p != PathNone {
				return PathArrayCoerce, 0
			}
		}
	}
	if tc, _ := c.Category(target); cc >= CoerceAssignment && tc == 'S' {
		return PathViaIO, 0
	}
	if sc, _ := c.Category(source); cc >= CoerceExplicit && sc == 'S' {
		return PathViaIO, 0
	}
	return PathNone, 0
}

func (c *Catalog) FindTypmodCoercionFunction(oid uint32) (CoercionPath, uint32) {
	path := PathFunc
	if t := c.Type(oid); t != nil && t.Subscript == 'a' {
		oid, path = t.Elem, PathArrayCoerce
	}
	if ci, ok := c.cast(oid, oid); ok && ci.fn != 0 {
		return path, ci.fn
	}
	return PathNone, 0
}

func (c *Catalog) CanCoerceType(input, target []uint32, cc CoercionContext) bool {
	generics := false
	for i := range input {
		in, to := input[i], target[i]
		if in == to || to == AnyOID {
			continue
		}
		if IsPolymorphic(to) {
			generics = true
			continue
		}
		if in == UnknownOID {
			continue
		}
		if p, _ := c.FindCoercionPathway(to, in, cc); p != PathNone {
			continue
		}
		if in == RecordOID && c.IsComplex(to) || to == RecordOID && c.IsComplex(in) || to == RecordArrayOID && c.IsComplexArray(in) {
			continue
		}
		return false
	}
	return !generics || c.checkGenericTypeConsistency(input, target)
}

// SelectCommonType is select_common_type_from_oids; 0 when the types do not
// match.
func (c *Catalog) SelectCommonType(types []uint32) uint32 {
	ptype := types[0]
	i := 1
	if ptype != UnknownOID {
		for ; i < len(types); i++ {
			if types[i] != ptype {
				break
			}
		}
		if i == len(types) {
			return ptype
		}
	}
	ptype = c.GetBaseType(ptype)
	pcat, ppref := c.Category(ptype)
	for ; i < len(types); i++ {
		ntype := c.GetBaseType(types[i])
		if ntype == UnknownOID || ntype == ptype {
			continue
		}
		ncat, npref := c.Category(ntype)
		switch {
		case ptype == UnknownOID:
			ptype, pcat, ppref = ntype, ncat, npref
		case ncat != pcat:
			return 0
		case !ppref && c.CanCoerceType([]uint32{ptype}, []uint32{ntype}, CoerceImplicit) &&
			!c.CanCoerceType([]uint32{ntype}, []uint32{ptype}, CoerceImplicit):
			ptype, pcat, ppref = ntype, ncat, npref
		}
	}
	if ptype == UnknownOID {
		return TextOID
	}
	return ptype
}

func (c *Catalog) VerifyCommonType(common uint32, types []uint32) bool {
	for _, t := range types {
		if !c.CanCoerceType([]uint32{t}, []uint32{common}, CoerceImplicit) {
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
		nonarray, enum = rettype == AnyNonArrayOID, rettype == AnyEnumOID
		cNonarray = rettype == AnyCompatibleNonArrayOID
	}
	wantMulti := strict && rettype == AnyMultirangeOID
	wantCArray := strict && rettype == AnyCompatibleArrayOID
	wantCRange := strict && rettype == AnyCompatibleRangeOID
	wantCMulti := strict && rettype == AnyCompatibleMultirangeOID
	set := func(slot *uint32, t uint32) bool {
		if *slot != 0 && *slot != t {
			return false
		}
		*slot = t
		return true
	}
	for i, d := range declared {
		if !IsPolymorphic(d) {
			continue
		}
		a := actual[i]
		if isPolymorphicFamily1(d) {
			p.anyFamily1 = true
		} else {
			p.anyFamily2 = true
		}
		switch d {
		case AnyNonArrayOID:
			nonarray = true
		case AnyEnumOID:
			enum = true
		case AnyMultirangeOID:
			wantMulti = true
		case AnyCompatibleNonArrayOID:
			cNonarray = true
		case AnyCompatibleArrayOID:
			wantCArray = true
		case AnyCompatibleRangeOID:
			wantCRange = true
		case AnyCompatibleMultirangeOID:
			wantCMulti = true
		}
		if a == UnknownOID {
			if isPolymorphicFamily1(d) {
				p.unknown = true
			}
			continue
		}
		if IsPolymorphic(a) {
			return none, false
		}
		ok := true
		switch d {
		case AnyElementOID, AnyNonArrayOID, AnyEnumOID:
			ok = set(&p.elem, a)
		case AnyArrayOID:
			ok = set(&p.array, c.GetBaseType(a))
		case AnyRangeOID:
			ok = set(&p.rng, c.GetBaseType(a))
		case AnyMultirangeOID:
			ok = set(&p.multi, c.GetBaseType(a))
		case AnyCompatibleOID, AnyCompatibleNonArrayOID:
			common = append(common, a)
		case AnyCompatibleArrayOID:
			e := c.GetElementType(c.GetBaseType(a))
			ok = e != 0
			common = append(common, e)
		case AnyCompatibleRangeOID:
			a = c.GetBaseType(a)
			if p.cRange != 0 {
				ok = p.cRange == a
				break
			}
			r, found := c.rangeByOID(a)
			p.cRange, cRangeElem, ok = a, r.sub, found
			common = append(common, r.sub)
		case AnyCompatibleMultirangeOID:
			ok = set(&p.cMulti, c.GetBaseType(a))
		}
		if !ok {
			return none, false
		}
	}
	if p.array != 0 {
		e := c.GetElementType(p.array)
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
	if nonarray && p.anyFamily1 && c.IsArray(c.GetBaseType(p.elem)) {
		return none, false
	}
	if enum && p.anyFamily1 && c.TypType(p.elem) != 'e' && (strict || p.elem != 0) {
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
		p.cElem, p.cArray = TextOID, TextArrayOID
		return p, true
	}
	p.cElem = c.SelectCommonType(common)
	if p.cElem == 0 || !c.VerifyCommonType(p.cElem, common) {
		return none, false
	}
	if cNonarray && c.IsArray(c.GetBaseType(p.cElem)) {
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

// EnforceGenericTypeConsistency replaces polymorphic entries of declared by the
// types to coerce to and returns the actual result type.
func (c *Catalog) EnforceGenericTypeConsistency(actual, declared []uint32, rettype uint32) uint32 {
	p, ok := c.resolvePolymorphic(actual, declared, rettype, true)
	if !ok {
		Fail("polymorphic argument types do not agree")
	}
	if !p.anyFamily1 && !p.anyFamily2 {
		if IsPolymorphic(rettype) {
			Fail("polymorphic result without polymorphic arguments")
		}
		return rettype
	}
	concrete := func(t uint32) uint32 {
		r := uint32(0)
		switch t {
		case AnyElementOID, AnyNonArrayOID, AnyEnumOID:
			r = p.elem
		case AnyArrayOID:
			if r = p.array; r == 0 {
				if e := c.Type(p.elem); e != nil {
					r = e.Array
				}
			}
		case AnyRangeOID:
			r = p.rng
		case AnyMultirangeOID:
			r = p.multi
		case AnyCompatibleOID, AnyCompatibleNonArrayOID:
			r = p.cElem
		case AnyCompatibleArrayOID:
			r = p.cArray
		case AnyCompatibleRangeOID:
			r = p.cRange
		case AnyCompatibleMultirangeOID:
			r = p.cMulti
		default:
			return t
		}
		if r == 0 {
			Fail("polymorphic type cannot be determined")
		}
		return r
	}
	for i, d := range declared {
		if isPolymorphicFamily2(d) || isPolymorphicFamily1(d) && actual[i] == UnknownOID {
			declared[i] = concrete(d)
		}
	}
	return concrete(rettype)
}
