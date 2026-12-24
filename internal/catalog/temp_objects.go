package catalog

import (
	"strings"

	"github.com/goopg/goopg/internal/parser"
)

// Objects other than relations in a temporary schema. The registries of types
// and aggregates have no schema in their keys: such an object is kept under a
// key of its session, where only a handle of that session (ForSession) finds
// it. Routines and domains have the schema in the key.
//
// As in namespace.c, a type is found there without a schema, before all others;
// a function, aggregate or operator only by a name with the schema, so that a
// temporary one cannot take the place of another in a call.

// IsTempSchemaName reports whether schema is a temporary schema: pg_temp or
// the pg_temp_N of some session.
func IsTempSchemaName(schema string) bool {
	return schema == "pg_temp" || strings.HasPrefix(schema, "pg_temp_")
}

// RealSchemaName is schema, with pg_temp replaced by the name of the temporary
// schema of the handle's session when that exists.
func (c *InMemory) RealSchemaName(schema string) string {
	if schema != "pg_temp" {
		return schema
	}
	if own := c.OwnTempSchema(); own != "" {
		return own
	}
	return schema
}

// OwnTempSchema is the temporary schema of the handle's session, "" when it has
// none.
func (c *InMemory) OwnTempSchema() string {
	if c.TempNamespaceOID(c.tempOwner) == 0 {
		return ""
	}
	return TempSchemaName(c.tempOwner)
}

// tempObjectKey is the key of an object of session owner; key is what its
// registry would use otherwise.
func tempObjectKey(owner, key string) string { return "\x00temp:" + owner + "\x00" + key }

// sessionTypeKey is the key under which the handle's session finds the type
// that the registry m has under key. Caller holds c.mu.
func sessionTypeKey[T any](c *InMemory, m map[string]T, key string) string {
	if c.tempOwner != "" && len(c.tempNamespaces) > 0 {
		if k := tempObjectKey(c.tempOwner, key); hasKey(m, k) && !c.permanentTypeLocked(key) {
			return k
		}
	}
	return key
}

// permanentTypeLocked reports a type outside of the temporary schemas under a
// name; key is its enumKey, which compositeKey and rangeKey equal. In
// PostgreSQL the temporary type hides it. Here a column has the name of its
// type and not the OID, so that the values of a permanent table would be read
// as, and checked against, the temporary type. For this reason such a name is
// not accepted for a new temporary type (HasPermanentType), and a permanent
// type made later wins. Caller holds c.mu.
func (c *InMemory) permanentTypeLocked(key string) bool {
	if hasKey(c.enumTypes, key) || hasKey(c.compositeTypeNames, key) || hasKey(c.rangeTypes, key) {
		return true
	}
	for _, d := range c.domains {
		if d.TempOwner == "" && enumKey(d.DBOid, d.Name) == key {
			return true
		}
	}
	for _, r := range c.rangeTypes {
		if r.TempOwner == "" && enumKey(r.DBOid, r.MultirangeName) == key {
			return true
		}
	}
	return false
}

// HasPermanentType reports a type or relation outside of the temporary schemas
// with this name in the database.
func (c *InMemory) HasPermanentType(name string, dbOid uint32) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	dbOid = resolveDBOid([]uint32{dbOid})
	if c.permanentTypeLocked(enumKey(dbOid, name)) {
		return true
	}
	for _, t := range c.ns(dbOid).tables {
		if !t.Temp && !t.Virtual && strings.EqualFold(t.Name, name) {
			return true
		}
	}
	return false
}

func hasKey[T any](m map[string]T, k string) bool {
	_, ok := m[k]
	return ok
}

// foreignTemp reports a type in the temporary schema of another session, which
// a search by the bare name passes over.
func (c *InMemory) foreignTemp(owner string) bool { return owner != "" && owner != c.tempOwner }

// newTypeKey is the key for a new type in schema nsOID and the session it
// belongs to, "" for none. Caller holds c.mu.
func (c *InMemory) newTypeKey(key string, nsOID uint32) (k, owner string) {
	if owner = c.tempOwnerOfLocked(nsOID); owner != "" {
		return tempObjectKey(owner, key), owner
	}
	return key, ""
}

// tempOwnerOfLocked is the session whose temporary schema nsOID is, "" for
// other schemas.
func (c *InMemory) tempOwnerOfLocked(nsOID uint32) string {
	if nsOID != 0 {
		for owner, oid := range c.tempNamespaces {
			if oid == nsOID {
				return owner
			}
		}
	}
	return ""
}

// IsTempNamespace reports whether oid is the temporary schema of a session.
func (c *InMemory) IsTempNamespace(oid uint32) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.tempOwnerOfLocked(oid) != ""
}

// AggregateLookupName is the name for LookupUserAggregateByName and its
// siblings, which know a schema only when it is a temporary one.
func AggregateLookupName(name parser.ObjectName) string {
	if IsTempSchemaName(name.Schema) {
		return name.Schema + "." + name.Name
	}
	return name.Name
}

// aggregateKey is the key of AggregateLookupName's result. Caller holds c.mu.
func (c *InMemory) aggregateKey(name string) string {
	key := strings.ToLower(name)
	schema, bare, ok := strings.Cut(key, ".")
	if !ok || !IsTempSchemaName(schema) {
		return key
	}
	owner := c.tempOwner
	if id, ok := strings.CutPrefix(schema, "pg_temp_"); ok {
		owner = "s" + id
	}
	return tempObjectKey(owner, bare)
}

// dropSessionTempTypesLocked forgets the types and aggregates of a session that
// ended. Caller holds c.mu.
func (c *InMemory) dropSessionTempTypesLocked(owner string) {
	prefix := tempObjectKey(owner, "")
	for k := range c.compositeTypeNames {
		if strings.HasPrefix(k, prefix) {
			delete(c.compositeTypeNames, k)
			delete(c.compositeTypeFields, k)
			delete(c.compositeTypes, k)
		}
	}
	for k := range c.rangeTypes {
		if strings.HasPrefix(k, prefix) {
			delete(c.rangeTypes, k)
		}
	}
	for k, d := range c.domains {
		if d.TempOwner == owner {
			delete(c.domains, k)
		}
	}
	for k := range c.userAggregates {
		if strings.HasPrefix(k, prefix) {
			delete(c.userAggregates, k)
		}
	}
	ns := c.tempNamespaces[owner]
	for k, op := range c.userOperators {
		if ns != 0 && op.NamespaceOID == ns {
			delete(c.userOperators, k)
		}
	}
}

// SessionTempObjects are the types, operators and aggregates in the temporary
// schema of session owner.
func (c *InMemory) SessionTempObjects(owner string) (out []ObjectAddress) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	ns := c.tempNamespaces[owner]
	if ns == 0 {
		return nil
	}
	for _, t := range c.enumTypes {
		if t.TempOwner == owner {
			out = append(out, ObjectAddress{TypeRelationId, t.OID})
		}
	}
	for _, t := range c.domains {
		if t.TempOwner == owner {
			out = append(out, ObjectAddress{TypeRelationId, t.OID})
		}
	}
	for _, t := range c.compositeTypes {
		if t.TempOwner == owner {
			out = append(out, ObjectAddress{TypeRelationId, t.OID})
		}
	}
	for _, t := range c.rangeTypes {
		if t.TempOwner == owner {
			out = append(out, ObjectAddress{TypeRelationId, t.OID})
		}
	}
	for _, op := range c.userOperators {
		if op.NamespaceOID == ns {
			out = append(out, ObjectAddress{classPgOperator, op.OID})
		}
	}
	for _, a := range c.userAggregates {
		if a.NamespaceOID == ns {
			out = append(out, ObjectAddress{depClassPgProc, a.OID})
		}
	}
	return out
}

// TypeTempOwner is the session whose temporary schema has the type, "" for
// others.
func (c *InMemory) TypeTempOwner(oid uint32) string {
	if et, ok := c.LookupEnumByOID(oid); ok {
		return et.TempOwner
	}
	if d, ok := c.LookupDomainByOID(oid); ok {
		return d.TempOwner
	}
	if ct, ok := c.LookupCompositeTypeByOID(oid); ok {
		return ct.TempOwner
	}
	if rt, ok := c.LookupRangeTypeByOID(oid); ok {
		return rt.TempOwner
	}
	return ""
}
