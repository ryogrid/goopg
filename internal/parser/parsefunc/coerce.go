package parsefunc

import (
	"cmp"
	"strings"
)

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

// HasUserCasts reports whether the database has a cast made with CREATE CAST.
func (c *Catalog) HasUserCasts() bool { return len(c.userCasts) > 0 }

// UserCastPathway is FindCoercionPathway where a cast made with CREATE CAST decides,
// for the elements if both types are arrays; user is false elsewhere.
func (c *Catalog) UserCastPathway(target, source uint32, cc CoercionContext) (path CoercionPath, fn uint32, user bool) {
	if len(c.userCasts) == 0 {
		return PathNone, 0, false
	}
	source, target = c.GetBaseType(source), c.GetBaseType(target)
	if source == target {
		return PathNone, 0, false
	}
	if _, ok := c.cast(source, target); ok {
		if _, builtin := c.casts[[2]uint32{source, target}]; builtin {
			return PathNone, 0, false
		}
		path, fn = c.FindCoercionPathway(target, source, cc)
		return path, fn, path != PathNone
	}
	if te, se := c.GetElementType(target), c.GetElementType(source); te != 0 && se != 0 && target != OIDVectorOID && target != Int2VectorOID {
		if p, _, ok := c.UserCastPathway(te, se, cc); ok && p != PathNone {
			return PathArrayCoerce, 0, true
		}
	}
	return PathNone, 0, false
}

// HasImplicitUserCast reports whether an implicit cast made with CREATE CAST starts at t.
func (c *Catalog) HasImplicitUserCast(t uint32) bool {
	return c.userCastFrom(t, func(ctx byte) bool { return ctx == 'i' })
}

// HasUserCastFrom reports whether a cast made with CREATE CAST starts at t.
func (c *Catalog) HasUserCastFrom(t uint32) bool {
	return c.userCastFrom(t, func(byte) bool { return true })
}

func (c *Catalog) userCastFrom(t uint32, in func(context byte) bool) bool {
	if len(c.userCasts) == 0 {
		return false
	}
	t = c.GetBaseType(t)
	elem := c.GetElementType(t) // an array is converted by the cast of its elements
	for k, ci := range c.userCasts {
		if (k[0] == t || k[0] == elem) && in(ci.context) {
			return true
		}
	}
	return false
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
		if in == RecordOID && c.IsComplex(to) || to == RecordOID && c.IsComplex(in) || to == RecordArrayOID && c.IsComplexArray(in) || c.inherits(in, to) {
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
// latter makes. Its errors have a text only if strict. allowPoly is allow_poly: the
// actual types may be polymorphic, for the functions of an aggregate.
func (c *Catalog) resolvePolymorphic(actual, declared []uint32, rettype uint32, strict, allowPoly bool) (polyTypes, *Error) {
	var p polyTypes
	var none polyTypes
	nonarray, enum := false, false
	cNonarray := false
	var cRangeElem uint32
	var common []uint32
	family1 := 0
	if strict {
		nonarray, enum = rettype == AnyNonArrayOID, rettype == AnyEnumOID
		cNonarray = rettype == AnyCompatibleNonArrayOID
	}
	wantMulti := strict && rettype == AnyMultirangeOID
	wantCArray := strict && rettype == AnyCompatibleArrayOID
	wantCRange := strict && rettype == AnyCompatibleRangeOID
	wantCMulti := strict && rettype == AnyCompatibleMultirangeOID
	bad := func(message string, types ...uint32) *Error {
		if !strict {
			return &Error{}
		}
		for _, t := range types {
			message = strings.Replace(message, "%s", c.FormatTypeBE(t), 1)
		}
		message, detail, _ := strings.Cut(message, "\x00")
		return &Error{Code: "42804", Message: message, Detail: detail}
	}
	set := func(slot *uint32, t uint32) bool {
		if *slot != 0 && *slot != t {
			return false
		}
		*slot = t
		return true
	}
	alike := func(name string, slot *uint32, t uint32) *Error {
		if set(slot, t) {
			return nil
		}
		return bad("arguments declared \""+name+"\" are not all alike\x00%s versus %s", *slot, t)
	}
	consistent := func(name, with string, t uint32, slot *uint32, want uint32) *Error {
		if set(slot, want) {
			return nil
		}
		return bad("argument declared "+name+" is not consistent with argument declared "+with+"\x00%s versus %s", t, *slot)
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
		if isPolymorphicFamily1(d) {
			family1++
		}
		if allowPoly && a == d {
			continue // no new information
		}
		// Only columns of the statistics catalogs are of type anyarray. Another such
		// type is that of a NULL which is the default of a parameter.
		if a == UnknownOID || !allowPoly && IsPolymorphic(a) && a != AnyArrayOID {
			if isPolymorphicFamily1(d) {
				p.unknown = true
			}
			continue
		}
		var err *Error
		switch d {
		case AnyElementOID, AnyNonArrayOID, AnyEnumOID:
			err = alike("anyelement", &p.elem, a)
		case AnyArrayOID:
			err = alike("anyarray", &p.array, c.GetBaseType(a))
		case AnyRangeOID:
			err = alike("anyrange", &p.rng, c.GetBaseType(a))
		case AnyMultirangeOID:
			err = alike("anymultirange", &p.multi, c.GetBaseType(a))
		case AnyCompatibleOID, AnyCompatibleNonArrayOID:
			common = append(common, a)
		case AnyCompatibleArrayOID:
			a = c.GetBaseType(a)
			e := c.GetElementType(a)
			if e == 0 {
				err = bad("argument declared anycompatiblearray is not an array but type %s", a)
			}
			common = append(common, e)
		case AnyCompatibleRangeOID:
			a = c.GetBaseType(a)
			if p.cRange != 0 {
				err = alike("anycompatiblerange", &p.cRange, a)
				break
			}
			r, found := c.rangeByOID(a)
			if !found {
				err = bad("argument declared anycompatiblerange is not a range type but type %s", a)
			}
			p.cRange, cRangeElem = a, r.sub
			common = append(common, r.sub)
		case AnyCompatibleMultirangeOID:
			err = alike("anycompatiblemultirange", &p.cMulti, c.GetBaseType(a))
		}
		if err != nil {
			return none, err
		}
	}
	if p.array != 0 {
		e := c.GetElementType(p.array)
		if p.array == AnyArrayOID {
			if strict && (family1 != 1 || rettype != AnyArrayOID && isPolymorphicFamily1(rettype)) {
				return none, bad(`cannot determine element type of "anyarray" argument`)
			}
			e = AnyElementOID
		}
		if e == 0 {
			return none, bad("argument declared anyarray is not an array but type %s", p.array)
		}
		if err := consistent("anyarray", "anyelement", p.array, &p.elem, e); err != nil {
			return none, err
		}
	}
	if p.multi != 0 {
		r, ok := c.rangeByMultirange(p.multi)
		if !ok {
			return none, bad("argument declared anymultirange is not a multirange type but type %s", p.multi)
		}
		if err := consistent("anymultirange", "anyrange", p.multi, &p.rng, r.oid); err != nil {
			return none, err
		}
	} else if wantMulti && p.rng != 0 {
		r, _ := c.rangeByOID(p.rng)
		p.multi = r.multi
	}
	if p.rng != 0 {
		r, ok := c.rangeByOID(p.rng)
		if !ok {
			return none, bad("argument declared anyrange is not a range type but type %s", p.rng)
		}
		if err := consistent("anyrange", "anyelement", p.rng, &p.elem, r.sub); err != nil {
			return none, err
		}
	}
	if allowPoly && p.anyFamily1 && p.elem == 0 {
		p.elem, p.array, p.rng, p.multi = AnyElementOID, AnyArrayOID, AnyRangeOID, AnyMultirangeOID
		nonarray, enum = false, false
	}
	if strict && p.anyFamily1 && p.elem == 0 {
		return none, bad("could not determine polymorphic type because input has type %s", UnknownOID)
	}
	if nonarray && p.anyFamily1 && c.IsArray(c.GetBaseType(p.elem)) {
		return none, bad("type matched to anynonarray is an array type: %s", p.elem)
	}
	if enum && p.anyFamily1 && c.TypType(p.elem) != 'e' && (strict || p.elem != 0) {
		return none, bad("type matched to anyenum is not an enum type: %s", p.elem)
	}
	if enum && !strict && p.elem == 0 {
		return none, bad("") // type_is_enum(InvalidOid)
	}
	if !p.anyFamily2 {
		return p, nil
	}
	if p.cMulti != 0 {
		r, ok := c.rangeByMultirange(p.cMulti)
		if !ok {
			return none, bad("argument declared anycompatiblemultirange is not a multirange type but type %s", p.cMulti)
		}
		if p.cRange != 0 && p.cRange != r.oid {
			return none, bad("argument declared anycompatiblemultirange is not consistent with argument declared anycompatiblerange\x00%s versus %s", p.cMulti, p.cRange)
		}
		if p.cRange == 0 {
			p.cRange, cRangeElem = r.oid, r.sub
			common = append(common, r.sub)
		}
	} else if wantCMulti && p.cRange != 0 {
		r, _ := c.rangeByOID(p.cRange)
		p.cMulti = r.multi
	}
	undetermined := func(want bool, have uint32, name string) *Error {
		if !strict || !want || have != 0 {
			return nil
		}
		return bad("could not determine polymorphic type "+name+" because input has type %s", UnknownOID)
	}
	noRange := undetermined(wantCRange, p.cRange, "anycompatiblerange")
	noMulti := undetermined(wantCMulti, p.cMulti, "anycompatiblemultirange")
	if len(common) == 0 && allowPoly {
		p.cElem, p.cArray, p.cRange, p.cMulti = AnyCompatibleOID, AnyCompatibleArrayOID, AnyCompatibleRangeOID, AnyCompatibleMultirangeOID
		return p, nil
	}
	if len(common) == 0 {
		p.cElem, p.cArray = TextOID, TextArrayOID
		return p, cmp.Or(noRange, noMulti)
	}
	p.cElem = c.SelectCommonType(common)
	if p.cElem == 0 || !c.VerifyCommonType(p.cElem, common) {
		return none, bad("arguments of anycompatible family cannot be cast to a common type")
	}
	if strict && wantCArray {
		if t := c.Type(p.cElem); t != nil {
			p.cArray = t.Array
		}
		if p.cArray == 0 {
			return none, &Error{Code: "42704", Message: "could not find array type for data type " + c.FormatTypeBE(p.cElem)}
		}
	}
	if noRange != nil {
		return none, noRange
	}
	if cRangeElem != 0 && cRangeElem != p.cElem {
		if wantCRange || !wantCMulti {
			return none, bad("anycompatiblerange type %s does not match anycompatible type %s", p.cRange, p.cElem)
		}
		return none, bad("anycompatiblemultirange type %s does not match anycompatible type %s", p.cMulti, p.cElem)
	}
	if noMulti != nil {
		return none, noMulti
	}
	if cNonarray && c.IsArray(c.GetBaseType(p.cElem)) {
		return none, bad("type matched to anycompatiblenonarray is an array type: %s", p.cElem)
	}
	return p, nil
}

func (c *Catalog) checkGenericTypeConsistency(actual, declared []uint32) bool {
	_, err := c.resolvePolymorphic(actual, declared, 0, false, false)
	return err == nil
}

// EnforceGenericTypeConsistency replaces polymorphic entries of declared by the
// types to coerce to and returns the actual result type.
func (c *Catalog) EnforceGenericTypeConsistency(actual, declared []uint32, rettype uint32) uint32 {
	ret, err := c.enforceGenericTypeConsistency(actual, declared, rettype, false)
	if err != nil {
		Fail(err.Message)
	}
	return ret
}

func (c *Catalog) enforceGenericTypeConsistency(actual, declared []uint32, rettype uint32, allowPoly bool) (ret uint32, err *Error) {
	p, err := c.resolvePolymorphic(actual, declared, rettype, true, allowPoly)
	if err != nil {
		return 0, err
	}
	if !p.anyFamily1 && !p.anyFamily2 {
		if IsPolymorphic(rettype) && !allowPoly {
			Fail("polymorphic result without polymorphic arguments")
		}
		return rettype, nil
	}
	concrete := func(t uint32) uint32 {
		undetermined := func(name string) {
			err = &Error{Code: "42804", Message: "could not determine polymorphic type " + name + " because input has type unknown"}
		}
		r := uint32(0)
		switch t {
		case AnyElementOID, AnyNonArrayOID, AnyEnumOID:
			r = p.elem
		case AnyArrayOID:
			if r = p.array; r == 0 {
				if e := c.Type(p.elem); e != nil {
					r = e.Array
				}
				if r == 0 {
					err = &Error{Code: "42704", Message: "could not find array type for data type " + c.FormatTypeBE(p.elem)}
				}
			}
		case AnyRangeOID:
			if r = p.rng; r == 0 {
				undetermined("anyrange")
			}
		case AnyMultirangeOID:
			if r = p.multi; r == 0 {
				undetermined("anymultirange")
			}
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
		if r == 0 && err == nil {
			Fail("polymorphic type cannot be determined")
		}
		return r
	}
	for i, d := range declared {
		if isPolymorphicFamily2(d) || isPolymorphicFamily1(d) && actual[i] == UnknownOID {
			if declared[i] = concrete(d); err != nil {
				return 0, err
			}
		}
	}
	return concrete(rettype), err
}

// immutableIO lists the types whose input and output functions are both
// immutable and that input accepts.
var immutableIO = map[uint32]bool{
	BoolOID: true, ByteaOID: true, CharOID: true, NameOID: true, Int8OID: true, Int2OID: true, Int4OID: true, TextOID: true,
	OIDOID: true, JSONOID: true, Float4OID: true, Float8OID: true, BpcharOID: true, VarcharOID: true, BitOID: true,
	VarbitOID: true, NumericOID: true, 829: true, 2950: true, JSONBOID: true,
}

// ImmutableIO reports whether a cast through the text of this type may be computed
// while planning.
func ImmutableIO(oid uint32) bool { return immutableIO[oid] }

// stableInput lists the built-in types that are no arrays with a stable input function.
// Their output functions are stable too, but for xml, time and timetz.
var stableInput = map[uint32]bool{
	24: true, 142: true, 790: true, 1033: true, 1082: true, 1083: true, 1114: true, 1184: true, 1186: true, 1266: true, 2202: true,
	2203: true, 2204: true, 2205: true, 2206: true, 3734: true, 3769: true, 3904: true, 3906: true, 3908: true, 3910: true, 3912: true,
	3926: true, 4089: true, 4096: true, 4191: true, 4451: true, 4532: true, 4533: true, 4534: true, 4535: true, 4536: true,
}

// IOVolatility is the volatility of a cast through text (CoerceViaIO) as
// contain_mutable_functions sees it, or 0 if a type has functions of its own.
func (c *Catalog) IOVolatility(from, to uint32) byte {
	volatile := byte('i')
	for _, oid := range []uint32{from, to} {
		t := c.Type(oid)
		switch {
		case t == nil:
			return 0
		case t.Subscript == 'a', strings.IndexByte("ermc", t.TypType) >= 0:
			volatile = 's' // array_in, enum_in and the like
		case oid >= FirstGenbkiObjectID:
			return 0
		case stableInput[oid] && (oid == to || oid != 142 && oid != 1083 && oid != 1266):
			volatile = 's'
		}
	}
	return volatile
}
