package catalog

import (
	"slices"

	"github.com/goopg/goopg/internal/parser"
)

// The Class of a type that is stored in a form of its own.
const (
	ClassEnum      = 'e' // the OID of the label
	ClassComposite = 'c' // a composite type or the row type of a relation: a tuple
)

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
	case t.Name == "text" || TypeNameToOID(t.Name) != OIDText:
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
	return 0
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
	c.mu.RLock()
	defer c.mu.RUnlock()
	for _, ns := range c.namespaces {
		for _, t := range ns.tables {
			for i := range t.Columns {
				if t.Columns[i].Type.Class == ClassComposite {
					return t.Columns[i].Type.Name
				}
			}
		}
	}
	return ""
}
