package catalog

import (
	"maps"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/utils/adt/aclitem"
)

// PostgreSQL's DEFACLOBJ_* object-type letters (pg_default_acl.h).
const (
	DefaultACLObjTypeRelation    byte = 'r' // TABLES
	DefaultACLObjTypeSequence    byte = 'S' // SEQUENCES
	DefaultACLObjTypeFunction    byte = 'f' // FUNCTIONS / ROUTINES
	DefaultACLObjTypeType        byte = 'T' // TYPES
	DefaultACLObjTypeNamespace   byte = 'n' // SCHEMAS
	DefaultACLObjTypeLargeObject byte = 'L' // LARGE OBJECTS
)

// ACLItem is one AclItem: Grantee 0 is PUBLIC, Mode holds the privilege bits
// and, 32 bits further up, their grant options.
type ACLItem struct {
	Grantee, Grantor uint32
	Mode             uint64
}

// ACLItemsText renders items as aclitem[] text.
func (c *InMemory) ACLItemsText(items []ACLItem) string {
	texts := make([]string, len(items))
	for i, it := range items {
		texts[i] = aclitem.Text(c.RoleNameForOID(it.Grantee), aclitem.PrivLetters(it.Mode), c.RoleNameForOID(it.Grantor))
	}
	return aclitem.Array(texts)
}

// DefaultACL is a row of pg_default_acl. SchemaOID 0 is a default for the whole
// database, which stands in for acldefault; one of a schema is added to that.
// The items are not modified in place.
type DefaultACL struct {
	OID, DBOid, RoleOID, SchemaOID uint32
	ObjType                        byte
	Items                          []ACLItem
}

type defaultACLKey struct {
	db, role, schema uint32
	objType          byte
}

func (d DefaultACL) key() defaultACLKey {
	return defaultACLKey{NamespaceDBOid(d.DBOid), d.RoleOID, d.SchemaOID, d.ObjType}
}

// DefaultACL looks up a row by its unique key.
func (c *InMemory) DefaultACL(dbOid, role, schema uint32, objType byte) (DefaultACL, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	d, ok := c.defaultACLs[defaultACLKey{NamespaceDBOid(dbOid), role, schema, objType}]
	return d, ok
}

// DefaultACLs returns the rows of a database by OID.
func (c *InMemory) DefaultACLs(dbOid uint32) []DefaultACL {
	c.mu.RLock()
	defer c.mu.RUnlock()
	var out []DefaultACL
	for k, d := range c.defaultACLs {
		if k.db == NamespaceDBOid(dbOid) {
			out = append(out, d)
		}
	}
	slices.SortFunc(out, func(a, b DefaultACL) int { return int(int64(a.OID) - int64(b.OID)) })
	return out
}

// SetDefaultACL inserts or replaces a row and returns it with its OID.
func (c *InMemory) SetDefaultACL(d DefaultACL) DefaultACL {
	c.mu.Lock()
	defer c.mu.Unlock()
	d.DBOid = NamespaceDBOid(d.DBOid)
	if d.OID == 0 {
		d.OID = c.allocOIDLocked()
	}
	c.defaultACLs[d.key()] = d
	return d
}

// DropDefaultACL removes a row.
func (c *InMemory) DropDefaultACL(d DefaultACL) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.defaultACLs, d.key())
}

// ReplaceDefaultACLs makes rows, read from its heap, the whole pg_default_acl
// of a database.
func (c *InMemory) ReplaceDefaultACLs(dbOid uint32, rows []DefaultACL) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.dropDefaultACLsLocked(dbOid)
	for _, d := range rows {
		d.DBOid = NamespaceDBOid(dbOid)
		c.defaultACLs[d.key()] = d
		c.advanceNextOIDLocked(d.OID)
	}
}

func (c *InMemory) dropDefaultACLsLocked(dbOid uint32) {
	maps.DeleteFunc(c.defaultACLs, func(k defaultACLKey, _ DefaultACL) bool { return k.db == NamespaceDBOid(dbOid) })
}

func (c *InMemory) defaultACLRows(dbOid uint32) [][]string {
	var rows [][]string
	for _, d := range c.DefaultACLs(dbOid) {
		rows = append(rows, []string{foreignOIDText(d.OID), foreignOIDText(d.RoleOID), foreignOIDText(d.SchemaOID), string(d.ObjType), c.ACLItemsText(d.Items)})
	}
	return rows
}

// ParameterACL is a row of pg_parameter_acl. The items are not modified in
// place.
type ParameterACL struct {
	OID   uint32
	Name  string
	Items []ACLItem
}

// ParameterACL looks up a parameter's row. Names are folded
// (convert_GUC_name_for_parameter_acl).
func (c *InMemory) ParameterACL(name string) (ParameterACL, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	p, ok := c.parameterACLs[strings.ToLower(name)]
	return p, ok
}

// ParameterACLs returns all rows by name.
func (c *InMemory) ParameterACLs() []ParameterACL {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return slices.SortedFunc(maps.Values(c.parameterACLs), func(a, b ParameterACL) int { return strings.Compare(a.Name, b.Name) })
}

// SetParameterACL inserts or replaces a row and returns it with its OID.
func (c *InMemory) SetParameterACL(p ParameterACL) ParameterACL {
	c.mu.Lock()
	defer c.mu.Unlock()
	p.Name = strings.ToLower(p.Name)
	if p.OID == 0 {
		p.OID = c.allocOIDLocked()
	}
	c.parameterACLs[p.Name] = p
	return p
}

// DropParameterACL removes a parameter's row.
func (c *InMemory) DropParameterACL(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.parameterACLs, strings.ToLower(name))
}

// ReplaceParameterACLs makes rows, read from its heap, the whole
// pg_parameter_acl.
func (c *InMemory) ReplaceParameterACLs(rows []ParameterACL) {
	c.mu.Lock()
	defer c.mu.Unlock()
	clear(c.parameterACLs)
	for _, p := range rows {
		c.parameterACLs[p.Name] = p
		c.advanceNextOIDLocked(p.OID)
	}
}

func (c *InMemory) parameterACLRows() [][]string {
	var rows [][]string
	for _, p := range c.ParameterACLs() {
		rows = append(rows, []string{foreignOIDText(p.OID), p.Name, c.ACLItemsText(p.Items)})
	}
	return rows
}

// SnapshotColumnACL is SnapshotACLEntry for pg_attribute.attacl.
// M0146-0161a.
func (c *InMemory) SnapshotColumnACL(relOID uint32, attNum int16) func() {
	key := attrACLKey{relOID: relOID, attNum: attNum}
	c.mu.RLock()
	defer c.mu.RUnlock()
	acls := map[string]map[string]bool{}
	for role, privs := range c.attrACLs[key] {
		acls[role] = maps.Clone(privs)
	}
	order := slices.Clone(c.attrACLOrder[key])
	grantors := maps.Clone(c.attrACLGrantor[key])
	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		delete(c.attrACLs, key)
		delete(c.attrACLOrder, key)
		delete(c.attrACLGrantor, key)
		if len(acls) > 0 {
			c.attrACLs[key], c.attrACLOrder[key] = acls, order
		}
		if len(grantors) > 0 {
			c.attrACLGrantor[key] = grantors
		}
	}
}

// RemoveColumnACL forgets the privileges on column gone of a table and moves
// those of the columns behind it, up to last, to the number before theirs. It
// returns the function that takes both back.
func (c *InMemory) RemoveColumnACL(relOID uint32, gone, last int16) func() {
	undos := make([]func(), 0, last-gone+1)
	for n := gone; n <= last; n++ {
		undos = append(undos, c.SnapshotColumnACL(relOID, n))
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for n := gone; n <= last; n++ {
		to, from := attrACLKey{relOID: relOID, attNum: n}, attrACLKey{relOID: relOID, attNum: n + 1}
		moveEntry(c.attrACLs, to, from, n < last)
		moveEntry(c.attrACLOrder, to, from, n < last)
		moveEntry(c.attrACLGrantor, to, from, n < last)
	}
	return func() {
		for _, undo := range undos {
			undo()
		}
	}
}

func moveEntry[K comparable, V any](m map[K]V, to, from K, have bool) {
	v, ok := m[from]
	delete(m, to)
	if ok && have {
		m[to] = v
		delete(m, from)
	}
}

// SnapshotACLEntry captures every per-OID ACL map entry for aclOID (the
// privileges, their order, grantors and the owner-revoked / emptied flags)
// and returns a function that puts them back, for a ROLLBACK (M0149-0001h1a).
func (c *InMemory) SnapshotACLEntry(aclOID uint32) func() {
	c.mu.RLock()
	var acls map[string]map[string]bool
	if m, ok := c.tableACLs[aclOID]; ok {
		acls = make(map[string]map[string]bool, len(m))
		for role, privs := range m {
			cp := make(map[string]bool, len(privs))
			for p, v := range privs {
				cp[p] = v
			}
			acls[role] = cp
		}
	}
	var grantor map[string]string
	if m, ok := c.tableACLGrantor[aclOID]; ok {
		grantor = make(map[string]string, len(m))
		for k, v := range m {
			grantor[k] = v
		}
	}
	items, hasItems := c.aclItems[aclOID]
	order, hasOrder := c.tableACLOrder[aclOID]
	order = append([]string(nil), order...)
	emptied, hasEmptied := c.relACLEmptied[aclOID]
	revoked, hasRevoked := c.relACLOwnerRevoked[aclOID]
	c.mu.RUnlock()
	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if acls != nil {
			c.tableACLs[aclOID] = acls
		} else {
			delete(c.tableACLs, aclOID)
		}
		if grantor != nil {
			c.tableACLGrantor[aclOID] = grantor
		} else {
			delete(c.tableACLGrantor, aclOID)
		}
		if hasItems {
			c.aclItems[aclOID] = items
		} else {
			delete(c.aclItems, aclOID)
		}
		if hasOrder {
			c.tableACLOrder[aclOID] = order
		} else {
			delete(c.tableACLOrder, aclOID)
		}
		if hasEmptied {
			c.relACLEmptied[aclOID] = emptied
		} else {
			delete(c.relACLEmptied, aclOID)
		}
		if hasRevoked {
			c.relACLOwnerRevoked[aclOID] = revoked
		} else {
			delete(c.relACLOwnerRevoked, aclOID)
		}
	}
}
