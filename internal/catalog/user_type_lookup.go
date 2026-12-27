package catalog

import (
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/parser/sqlkeywords"
)

// NamedTypeOID is the OID of a built-in type, or of a user's type of one database;
// 0 if there is none of the name.
func (c *InMemory) NamedTypeOID(t Type, dbOid uint32) uint32 {
	name := t.Name
	if t.IsArray && !strings.HasSuffix(name, "[]") {
		name += "[]"
	}
	if oid, ok := BuiltinTypeOID(name); ok {
		return oid
	}
	return c.UserTypeOID(name, dbOid)
}

// UserTypeOID finds a user-defined type of one database by name, or the array
// type over it for `name[]`; 0 when there is none.
func (c *InMemory) UserTypeOID(name string, dbOid uint32) uint32 {
	elem, isArray := strings.CutSuffix(name, "[]")
	pick := func(oid, array uint32) uint32 {
		if isArray {
			return array
		}
		return oid
	}
	db := NamespaceDBOid(dbOid)
	if d, ok := c.LookupDomain(elem, db); ok && d != nil {
		return pick(d.OID, d.ArrayOID)
	}
	if i := strings.LastIndexByte(elem, '.'); i >= 0 && !sqlkeywords.IsBuiltinTypeName(elem[i+1:]) {
		elem = elem[i+1:]
	}
	if e, ok := c.LookupEnum(elem, db); ok && e != nil {
		return pick(e.OID, e.ArrayOID)
	}
	if t := c.LookupCompositeType(elem, db); t != nil {
		return pick(t.OID, t.ArrayOID)
	}
	if r, ok := c.LookupRangeType(elem, db); ok && r != nil {
		return pick(r.OID, r.ArrayOID)
	}
	return 0
}

// dropDatabaseTypesLocked forgets a dropped database's types and collations:
// the lookups by OID and by bare name search every database. Caller holds c.mu.
func (c *InMemory) dropDatabaseTypesLocked(db uint32) {
	c.userCollations = slices.DeleteFunc(slices.Clone(c.userCollations), func(u *UserCollation) bool { return u.DBOid == db })
	for k, t := range c.enumTypes {
		if t.DBOid == db {
			delete(c.enumTypes, k)
		}
	}
	for k, t := range c.domains {
		if t.DBOid == db {
			delete(c.domains, k)
		}
	}
	for k, t := range c.rangeTypes {
		if t.DBOid == db {
			delete(c.rangeTypes, k)
		}
	}
	for k, t := range c.compositeTypes {
		if t.DBOid == db {
			delete(c.compositeTypes, k)
			delete(c.compositeTypeNames, k)
			delete(c.compositeTypeFields, k)
		}
	}
}
