package catalog

import (
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/port/gls"
)

// Temporary enum types (CREATE TYPE pg_temp.name AS ENUM ...). M0095-0004i1.
//
// In PostgreSQL a type created in pg_temp lives in the creating backend's own
// pg_temp_N namespace, so two sessions can each have a pg_temp.e. Type lookup
// searches that namespace first (namespace.c: myTempNamespace leads
// activeSearchPath for types), and the type is dropped with the namespace at
// backend exit (RemoveTempRelations). goopg's enum registry is one shared
// map, so a temp enum is keyed by its owning session ("s<id>",
// executor.sessionTempOwner) and records the creating backend's id (the
// goroutine label gls.SetBackendID stamps on every connection). LookupEnum
// and DropEnum consult the calling backend's temp enum before the permanent
// one.

// tempEnumKey is the registry key of owner's temp enum name in dbOid.
func tempEnumKey(dbOid uint32, owner, lowerName string) string {
	return enumKey(dbOid, "\x00temp:"+owner+":"+lowerName)
}

// RegisterTempEnum is RegisterEnum for an enum created in owner's pg_temp
// namespace (namespaceOID). Two sessions may register the same name; within a
// session the name must be free ("type %q already exists").
func (c *InMemory) RegisterTempEnum(name string, values []string, owner string, namespaceOID uint32, dbOid ...uint32) (*EnumType, error) {
	k := strings.ToLower(name)
	db := resolveDBOid(dbOid)
	key := tempEnumKey(db, owner, k)
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.enumTypes[key]; exists {
		return nil, fmt.Errorf("type %q already exists", name)
	}
	et := &EnumType{
		Name:         k,
		OID:          c.nextOID,
		ArrayOID:     c.nextOID + 1,
		DBOid:        db,
		NamespaceOID: namespaceOID,
		TempOwner:    owner,
		TempBackend:  -1,
	}
	if id, ok := gls.BackendID(); ok {
		et.TempBackend = id
	}
	c.nextOID += 2
	et.Values = make([]EnumValue, len(values))
	for i, v := range values {
		et.Values[i] = EnumValue{Label: v, SortOrder: float64(i + 1), OID: c.nextOID}
		c.nextOID++
	}
	c.enumTypes[key] = et
	c.tempEnumCount++
	return et, nil
}

// visibleTempEnum reports whether temp enum et belongs to the calling
// backend. Without a backend id (gls unavailable, or a session-less caller)
// every temp enum counts as visible, the single-session behaviour goopg had
// before temp enums were keyed per session.
func visibleTempEnum(et *EnumType) bool {
	id, ok := gls.BackendID()
	if !ok || et.TempBackend < 0 {
		return true
	}
	return et.TempBackend == id
}

// callerTempEnumKeyLocked returns the registry key of the calling backend's
// temp enum lowerName in dbOid, or "" when it has none. Caller holds c.mu.
func (c *InMemory) callerTempEnumKeyLocked(dbOid uint32, lowerName string) string {
	if c.tempEnumCount == 0 {
		return ""
	}
	for key, et := range c.enumTypes {
		if et.TempOwner != "" && et.Name == lowerName && et.DBOid == dbOid && visibleTempEnum(et) {
			if c.permanentTypeLocked(enumKey(dbOid, lowerName)) {
				return ""
			}
			return key
		}
	}
	return ""
}

// callerEnumKeyLocked is the registry key of the enum that name means for the
// calling backend. Caller holds c.mu.
func (c *InMemory) callerEnumKeyLocked(dbOid uint32, name string) string {
	if k := c.callerTempEnumKeyLocked(dbOid, strings.ToLower(name)); k != "" {
		return k
	}
	return enumKey(dbOid, name)
}

// dropSessionTempEnumsLocked removes owner's temp enums (backend exit).
// Caller holds c.mu.
func (c *InMemory) dropSessionTempEnumsLocked(owner string) {
	if c.tempEnumCount == 0 || owner == "" {
		return
	}
	for key, et := range c.enumTypes {
		if et.TempOwner == owner {
			delete(c.enumTypes, key)
			c.tempEnumCount--
		}
	}
}

// HasCallerTempEnum reports whether the calling backend has a temp enum
// named name in dbOid.
func (c *InMemory) HasCallerTempEnum(name string, dbOid ...uint32) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.callerTempEnumKeyLocked(resolveDBOid(dbOid), strings.ToLower(name)) != ""
}
