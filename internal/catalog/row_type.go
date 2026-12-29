package catalog

import (
	"slices"
	"strings"
	"sync"

	"github.com/goopg/goopg/internal/parser"
)

// The Class of a type that is stored in a form of its own.
const (
	ClassEnum      = 'e' // the OID of the label
	ClassComposite = 'c' // a composite type or the row type of a relation: a tuple
	// Range and multirange types, also built-in ones: their bounds in stored form. An 8
	// says that the type is aligned to 8 bytes, as its subtype is.
	ClassRange       = 'r'
	ClassRange8      = 'R'
	ClassMultirange  = 'm'
	ClassMultirange8 = 'M'
)

// IsRangeClass tells the classes of ranges and multiranges.
func IsRangeClass(class byte) bool {
	return class == ClassRange || class == ClassRange8 || IsMultirangeClass(class)
}

func IsMultirangeClass(class byte) bool { return class == ClassMultirange || class == ClassMultirange8 }

// TypeClass is the Class of a column of type t in a database.
func (c *InMemory) TypeClass(t Type, dbOid uint32) byte {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.typeClassLocked(&t, dbOid)
}

func (c *InMemory) typeClassLocked(t *Type, dbOid uint32) byte {
	switch {
	case t.RowTypeOID != 0:
		return ClassComposite
	case t.Name == "text":
		return 0
	case TypeNameToOID(t.Name) != OIDText:
		if _, multi, ok := builtinRangeOf(t.Name); ok {
			return rangeClass(doubleAlignedVarlena[t.Name], multi)
		}
		return 0
	case c.enumOfTypeLocked(t, dbOid) != nil:
		return ClassEnum
	}
	for _, db := range sameDatabase(dbOid) {
		if ct := c.compositeTypeLocked(t.Name, []uint32{db}); ct != nil {
			if ct.Base == nil {
				return ClassComposite
			}
			return 0
		}
	}
	return c.rangeClassLocked(t.Name, dbOid)
}

// sameDatabase has both numbers of the first database, and one of any other.
func sameDatabase(dbOid uint32) []uint32 {
	if NamespaceDBOid(dbOid) == DefaultDBOid {
		return []uint32{DefaultDBOid, PostgresDBOid}
	}
	return []uint32{dbOid}
}

// Live is a handle on the state with the changes of all transactions, for reading.
func (c *InMemory) Live() *InMemory {
	v := &InMemory{inMemoryState: c.live, catalogCommon: c.catalogCommon, database: c.database}
	v.mu = catalogLock{rw: &c.rw}
	return v
}

// RowType is a composite type or the row type of a relation.
type RowType struct {
	OID, ArrayOID uint32
	// Attrs has all attributes by number, also dropped ones, whose Type is empty if the
	// type is not a relation's. The types are those below domains, with their Class.
	Attrs []RowAttr
}

type RowAttr struct {
	Column
	Len   int16 // of a dropped one without a type
	Align byte
}

// RowTypeOf resolves a type of ClassComposite, or the element type of an array of one.
func (c *InMemory) RowTypeOf(t Type, dbOid uint32) (*RowType, bool) {
	if t.RowTypeOID != 0 {
		return c.RowTypeByOID(t.RowTypeOID, dbOid)
	}
	for _, db := range sameDatabase(dbOid) {
		if ct := c.LookupCompositeType(t.Name, db); ct != nil && ct.Base == nil {
			return c.rowTypeOfComposite(ct, dbOid), true
		}
	}
	return nil, false
}

// RowTypeByOID is RowTypeOf for a pg_type OID.
func (c *InMemory) RowTypeByOID(oid, dbOid uint32) (*RowType, bool) {
	if ct, ok := c.LookupCompositeTypeByOID(oid); ok {
		return c.rowTypeOfComposite(ct, dbOid), ct.Base == nil
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	for _, ns := range c.namespaces {
		for _, t := range ns.tables {
			if relTypeOf(t) != oid {
				continue
			}
			rt := &RowType{OID: oid, ArrayOID: oid - 1} // reserved together
			for _, col := range t.Columns {
				rt.Attrs = append(rt.Attrs, RowAttr{Column: col})
			}
			return rt, true
		}
	}
	return nil, false
}

// RowTypeName is the type with a pg_type OID if that is a row type or an array of one.
func (c *InMemory) RowTypeName(oid uint32) (Type, bool) {
	ct, ok := c.LookupCompositeTypeByOID(oid)
	isArray := !ok
	if isArray {
		ct, ok = c.LookupCompositeTypeByArrayOID(oid)
	}
	if ok {
		return Type{Name: c.TypeReference(ct.NamespaceOID, ct.Name), IsArray: isArray, Class: ClassComposite}, ct.Base == nil
	}
	t, isArray, ok := c.LookupTableByRowTypeOID(oid)
	if !ok {
		return Type{}, false
	}
	return Type{Name: t.Name, RowTypeOID: relTypeOf(t), IsArray: isArray, Class: ClassComposite}, true
}

func (c *InMemory) rowTypeOfComposite(ct *CompositeType, dbOid uint32) *RowType {
	cat := &SearchPathCatalog{Catalog: c, DBOid: dbOid}
	rt := &RowType{OID: ct.OID, ArrayOID: ct.ArrayOID, Attrs: make([]RowAttr, len(ct.Attrs))}
	for i, f := range slices.Clone(ct.Attrs) {
		a := &rt.Attrs[i]
		a.Column = Column{Name: f.Name, Ordinal: i, Dropped: f.Dropped}
		if a.Len, a.Align = f.Len, f.Align; f.Dropped {
			continue
		}
		a.Type = c.storedAttrType(cat, compositeColumnType(cat, f.ColType), dbOid)
	}
	return rt
}

// storedAttrType is the type of the stored values of an attribute declared as t.
func (c *InMemory) storedAttrType(cat *SearchPathCatalog, t Type, dbOid uint32) Type {
	if t.Name == "text" || TypeNameToOID(t.Name) != OIDText {
		t.Class = c.TypeClass(t, dbOid) // of a range
		return t
	}
	for _, db := range sameDatabase(dbOid) {
		if base, ok := c.DomainBaseType(t.Name, db); ok {
			if t.IsArray && base.IsArray {
				base.Name += "[]"
			}
			base.IsArray = base.IsArray || t.IsArray
			t = base
			break
		}
	}
	if t.Class = c.TypeClass(t, dbOid); t.Class == 0 && t.Name != "text" && TypeNameToOID(t.Name) == OIDText {
		if tbl, ok := cat.LookupTable(parser.ObjectName{Name: t.Name}, dbOid); ok && c.UserTypeOID(t.Name, dbOid) == 0 {
			if t.RowTypeOID = relTypeOf(tbl); t.RowTypeOID != 0 {
				t.Class = ClassComposite
			}
		}
	}
	return t
}

// UsedRowType is the name of a composite type, or of the row type of a relation that a
// column has, in any database; "" if there is none.
func (c *InMemory) UsedRowType() string {
	for _, ct := range c.AllCompositeTypes() {
		if ct.Base == nil {
			return ct.Name
		}
	}
	return c.columnTypeWith(func(class byte) bool { return class == ClassComposite })
}

// UsedRangeType is the same for the range and multirange types.
func (c *InMemory) UsedRangeType() string {
	return c.columnTypeWith(IsRangeClass)
}

func (c *InMemory) columnTypeWith(want func(class byte) bool) string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	for _, ns := range c.namespaces {
		for _, t := range ns.tables {
			for i := range t.Columns {
				if want(t.Columns[i].Type.Class) {
					return t.Columns[i].Type.Name
				}
			}
		}
	}
	return ""
}

// rangeCollation is the name of the collation of a range type, "" for the default one.
func (c *InMemory) rangeCollation(rt *RangeType) string {
	if rt.CollationOID == 0 || rt.CollationOID == 100 {
		return ""
	}
	if name, ok := builtinCollationNameByOID(rt.CollationOID); ok {
		return name
	}
	for _, uc := range c.ListUserCollations() {
		if uc.OID == rt.CollationOID {
			return uc.Name
		}
	}
	return "?" // no known order
}

// StoredRange is what the stored form of a range type and of its multirange type needs.
type StoredRange struct {
	Name                    string // of the range type
	Subtype                 string // as declared
	OID, MultirangeOID      uint32
	ArrayOID, MultiArrayOID uint32
	Sub                     Column // the subtype below domains
}

// builtinRangeSubtypes are the subtypes of the range types of the system.
var builtinRangeSubtypes = map[string]string{
	"int4range": "int4", "int8range": "int8", "numrange": "numeric", "daterange": "date", "tsrange": "timestamp", "tstzrange": "timestamptz",
}

// builtinRangeOf splits the name of a built-in range or multirange type.
func builtinRangeOf(name string) (rng string, multi, ok bool) {
	if _, ok := builtinRangeSubtypes[name]; ok {
		return name, false, true
	}
	if head, tail, found := strings.Cut(name, "multirange"); found && tail == "" {
		rng = head + "range"
		_, ok = builtinRangeSubtypes[rng]
	}
	return rng, true, ok
}

func rangeClass(doubleAligned, multi bool) byte {
	switch {
	case multi && doubleAligned:
		return ClassMultirange8
	case multi:
		return ClassMultirange
	case doubleAligned:
		return ClassRange8
	}
	return ClassRange
}

// rangeClassLocked is the class of a range type of a user, or 0.
func (c *InMemory) rangeClassLocked(name string, dbOid uint32) byte {
	for _, db := range sameDatabase(dbOid) {
		if rt := c.rangeTypeLocked(name, []uint32{db}); rt != nil {
			return rangeClass(c.rangeAlign(rt) == 8, false)
		}
		if rt := c.rangeOfMultirangeLocked(name, []uint32{db}); rt != nil {
			return rangeClass(c.rangeAlign(rt) == 8, true)
		}
	}
	return 0
}

// RangeTypeName is the range or multirange type with the OID, or the array of it.
func (c *InMemory) RangeTypeName(oid uint32) (Type, bool) {
	t := Type{}
	base := oid
	if base, t.IsArray = BaseOIDForArray(oid); !t.IsArray {
		base = oid
	}
	if t.Name = OIDToTypeName(base); IsBuiltinRangeType(t.Name) {
		t.Class = c.TypeClass(t, 0)
		return t, true
	}
	rt, ok := c.LookupRangeTypeByOID(oid)
	if t.IsArray = !ok; !ok {
		rt, ok = c.LookupRangeTypeByArrayOID(oid)
	}
	if ok {
		t.Name, t.Class = c.TypeReference(rt.NamespaceOID, rt.Name), rangeClass(c.rangeAlign(rt) == 8, false)
		return t, true
	}
	rt, ok = c.LookupRangeTypeByMultirangeOID(oid)
	if t.IsArray = !ok; !ok {
		rt, ok = c.LookupRangeTypeByMultirangeArrayOID(oid)
	}
	if ok {
		t.Name, t.Class = c.TypeReference(rt.MultirangeNamespaceOID, rt.MultirangeName), rangeClass(c.rangeAlign(rt) == 8, true)
	}
	return t, ok
}

// rangeAlign is range_typalign in DefineRange.
func (c *InMemory) rangeAlign(rt *RangeType) int {
	if rt.Align == 'd' || rt.Align == 0 && PhysicalTypeAlignName(Type{Name: OIDToTypeName(rt.SubtypeOID)}) == 8 {
		return 8
	}
	return 4
}

// RangeOf resolves a range or multirange type, or the element type of an array of one; nil
// if t is none.
func (c *InMemory) RangeOf(t Type, dbOid uint32) (def *StoredRange, multi bool) {
	if rng, multi, ok := builtinRangeOf(t.Name); ok {
		return builtinStoredRange(rng), multi
	}
	for _, db := range sameDatabase(dbOid) {
		rt, ok := c.LookupRangeType(t.Name, db)
		if multi = !ok; multi {
			rt, ok = c.LookupRangeTypeByMultirangeName(t.Name, db)
		}
		if ok {
			cat := &SearchPathCatalog{Catalog: c, DBOid: dbOid}
			sub := Column{Name: "bound", Type: c.storedAttrType(cat, compositeColumnType(cat, rt.SubtypeName), dbOid)}
			sub.Collation = c.rangeCollation(rt)
			return &StoredRange{Name: c.TypeReference(rt.NamespaceOID, rt.Name), Subtype: rt.SubtypeName, OID: rt.OID, MultirangeOID: rt.MultirangeOID,
				ArrayOID: rt.ArrayOID, MultiArrayOID: rt.MultirangeArrayOID, Sub: sub}, multi
		}
	}
	return nil, false
}

var builtinStoredRanges sync.Map

func builtinStoredRange(name string) *StoredRange {
	if r, ok := builtinStoredRanges.Load(name); ok {
		return r.(*StoredRange)
	}
	multi := strings.TrimSuffix(name, "range") + "multirange"
	r := &StoredRange{Name: name, Subtype: builtinRangeSubtypes[name], OID: builtinRangeTypeOIDs[name], MultirangeOID: builtinRangeTypeOIDs[multi],
		Sub: Column{Name: "bound", Type: Type{Name: builtinRangeSubtypes[name]}}}
	r.ArrayOID, _ = rangeTypeOID(name + "[]")
	r.MultiArrayOID, _ = rangeTypeOID(multi + "[]")
	builtinStoredRanges.Store(name, r)
	return r
}
