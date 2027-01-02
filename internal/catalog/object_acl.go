package catalog

import (
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/goopg/goopg/internal/utils/adt/aclitem"
)

// The ACL columns of pg_class, pg_attribute, pg_namespace, pg_proc, pg_type,
// pg_foreign_data_wrapper, pg_foreign_server and pg_database: aclitem lists
// with role OIDs, so that they stay right when a role is renamed.

// ACLKey names an object with an ACL, or with Col a column of a relation. OIDs
// are unique in a database only: CREATE DATABASE copies the template's. DB is 0
// for a shared object.
type ACLKey struct {
	DB, OID uint32
	Col     int16
}

// ObjectACLKey is the key of an object of a database.
func ObjectACLKey(dbOid, oid uint32) ACLKey { return ACLKey{DB: NamespaceDBOid(dbOid), OID: oid} }

func ColumnACLKey(dbOid, relOID uint32, attNum int16) ACLKey {
	return ACLKey{DB: NamespaceDBOid(dbOid), OID: relOID, Col: attNum}
}

// ObjectACL returns the ACL, which the caller must not change; ok is false if
// it is NULL, which stands for acldefault.
func (c *InMemory) ObjectACL(k ACLKey) (items []ACLItem, ok bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.objectACLLocked(k)
}

func (c *InMemory) objectACLLocked(k ACLKey) ([]ACLItem, bool) {
	if items, ok := c.objectACLs[k]; ok {
		return items, true
	}
	if k.OID >= FirstUserOID || k.Col != 0 || k.DB == 0 {
		return nil, false
	}
	items, ok := initdbACLs()[k.OID]
	return items, ok
}

// SetObjectACL replaces the ACL; one without items is not NULL.
func (c *InMemory) SetObjectACL(k ACLKey, items []ACLItem) {
	c.mu.Lock()
	defer c.mu.Unlock()
	noteEntry(&c.mu, &c.objectACLs, k)
	c.objectACLs[k] = items
}

// ResetObjectACL makes the ACL NULL, or initdb's.
func (c *InMemory) ResetObjectACL(k ACLKey) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.resetACLLocked(k)
}

func (c *InMemory) resetACLLocked(k ACLKey) {
	if _, ok := c.objectACLs[k]; ok {
		noteEntry(&c.mu, &c.objectACLs, k)
		delete(c.objectACLs, k)
	}
}

// ForgetACL removes the ACL of a dropped object and of its columns.
func (c *InMemory) ForgetACL(k ACLKey) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.forgetACLLocked(k)
}

func (c *InMemory) forgetACLLocked(k ACLKey) {
	c.resetACLLocked(k)
	for _, col := range c.columnACLsLocked(k) {
		c.resetACLLocked(col)
	}
}

// columnACLsLocked lists the columns of a relation that have an ACL.
func (c *InMemory) columnACLsLocked(rel ACLKey) []ACLKey {
	var out []ACLKey
	for k := range c.objectACLs {
		if k.OID == rel.OID && k.DB == rel.DB && k.Col != 0 {
			out = append(out, k)
		}
	}
	slices.SortFunc(out, func(a, b ACLKey) int { return int(a.Col) - int(b.Col) })
	return out
}

// ColumnACLs is columnACLsLocked.
func (c *InMemory) ColumnACLs(rel ACLKey) []ACLKey {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.columnACLsLocked(rel)
}

// ChangeACLOwner is aclnewowner: the old owner's entries become the new one's,
// and those that then have the same grantee and grantor are merged. The ACLs of
// a relation's columns change with it (change_owner_fix_column_acls).
func (c *InMemory) ChangeACLOwner(k ACLKey, from, to uint32) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.changeACLOwnerLocked(k, from, to)
}

func (c *InMemory) changeACLOwnerLocked(k ACLKey, from, to uint32) {
	if from == to {
		return
	}
	for _, k := range append(c.columnACLsLocked(k), k) {
		if items, ok := c.objectACLLocked(k); ok {
			noteEntry(&c.mu, &c.objectACLs, k)
			c.objectACLs[k] = ACLNewOwner(items, from, to)
		}
	}
}

// ACLNewOwner is aclnewowner.
func ACLNewOwner(items []ACLItem, from, to uint32) []ACLItem {
	out := make([]ACLItem, 0, len(items))
	for _, it := range items {
		if it.Grantee == from {
			it.Grantee = to
		}
		if it.Grantor == from {
			it.Grantor = to
		}
		i := slices.IndexFunc(out, func(m ACLItem) bool { return m.Grantee == it.Grantee && m.Grantor == it.Grantor })
		if i < 0 {
			out = append(out, it)
		} else {
			out[i].Mode |= it.Mode
		}
	}
	return out
}

// RemoveColumnACL forgets the privileges on column gone of a table and moves
// those of the columns behind it, up to last, to the number before theirs.
func (c *InMemory) RemoveColumnACL(dbOid, relOID uint32, gone, last int16) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.resetACLLocked(ColumnACLKey(dbOid, relOID, gone))
	for n := gone + 1; n <= last; n++ {
		from, to := ColumnACLKey(dbOid, relOID, n), ColumnACLKey(dbOid, relOID, n-1)
		items, ok := c.objectACLs[from]
		if !ok {
			continue
		}
		noteEntry(&c.mu, &c.objectACLs, to)
		c.objectACLs[to] = items
		c.resetACLLocked(from)
	}
}

// CopyObjectACL gives a copied object the privileges of the original.
func (c *InMemory) CopyObjectACL(from, to ACLKey) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.copyACLLocked(from, to)
}

func (c *InMemory) copyACLLocked(from, to ACLKey) {
	if items, ok := c.objectACLs[from]; ok {
		c.objectACLs[to] = items
	}
	for _, k := range c.columnACLsLocked(from) {
		c.objectACLs[ACLKey{to.DB, to.OID, k.Col}] = c.objectACLs[k]
	}
}

// copyInitdbACLs copies the ACLs of the objects that every database has.
func (c *InMemory) copyInitdbACLs(from, to uint32) {
	c.mu.Lock()
	defer c.mu.Unlock()
	from, to = NamespaceDBOid(from), NamespaceDBOid(to)
	for k, items := range maps.Clone(c.objectACLs) {
		if k.DB == from && k.OID < FirstUserOID {
			c.objectACLs[ACLKey{to, k.OID, k.Col}] = items
		}
	}
}

func (c *InMemory) dropDatabaseACLsLocked(db uint32) {
	maps.DeleteFunc(c.objectACLs, func(k ACLKey, _ []ACLItem) bool { return k.DB == NamespaceDBOid(db) })
	delete(c.objectACLs, ACLKey{OID: db})
}

// ObjectACLText is the ACL as aclitem[] text, "" for NULL.
func (c *InMemory) ObjectACLText(k ACLKey) string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.objectACLTextLocked(k)
}

func (c *InMemory) objectACLTextLocked(k ACLKey) string {
	items, ok := c.objectACLLocked(k)
	if !ok {
		return ""
	}
	return c.aclItemsTextLocked(items)
}

// initdbACLs are those that GRANT and REVOKE of initdb leave on schemas and
// functions, by OID. Those of relations are not kept (relationACLObject).
var initdbACLs = sync.OnceValue(func() map[uint32][]ACLItem {
	out := map[uint32][]ACLItem{}
	for _, r := range PGInitdbInitPrivs {
		if r.ClassOID == ProcedureRelationId {
			out[r.ObjOID] = parseInitdbACL(r.InitPrivs)
		}
	}
	const usage, create = 1 << 8, 1 << 9
	schema := func(owner uint32) []ACLItem {
		return []ACLItem{{Grantee: owner, Grantor: owner, Mode: usage | create}, {Grantor: owner, Mode: usage}}
	}
	out[11], out[13273] = schema(BootstrapSuperuserOID), schema(BootstrapSuperuserOID)
	out[publicSchemaOID] = schema(pgDatabaseOwnerRoleOID)
	return out
})

// InitdbRelationACL is the relacl that PG 18.3's initdb leaves on a system
// relation (its pg_init_privs row); ok is false for a relation initdb does
// not list there. The ACL store does not hold these: a relation's stored ACL
// is one a GRANT or REVOKE made (relationACLObject). M0110-0001s.
func InitdbRelationACL(oid uint32) ([]ACLItem, bool) {
	items, ok := initdbRelationACLs()[oid]
	return items, ok
}

var initdbRelationACLs = sync.OnceValue(func() map[uint32][]ACLItem {
	out := map[uint32][]ACLItem{}
	for _, r := range PGInitdbInitPrivs {
		if r.ClassOID == RelationRelationId && r.ObjSubID == 0 {
			out[r.ObjOID] = parseInitdbACL(r.InitPrivs)
		}
	}
	return out
})

// parseInitdbACL reads the generated form, in which B is the bootstrap
// superuser and other roles are predefined ones.
func parseInitdbACL(text string) []ACLItem {
	role := func(name string) uint32 {
		if i := slices.IndexFunc(predefinedRoleSeeds, func(s predefinedRoleSeed) bool { return s.name == name }); i >= 0 {
			return predefinedRoleSeeds[i].oid
		}
		return BootstrapSuperuserOID
	}
	var items []ACLItem
	for _, item := range strings.Split(strings.Trim(text, "{}"), ",") {
		grantee, rest, _ := strings.Cut(item, "=")
		letters, grantor, _ := strings.Cut(rest, "/")
		it := ACLItem{Grantor: role(grantor), Mode: aclitem.MustMode(letters)}
		if grantee != "" {
			it.Grantee = role(grantee)
		}
		items = append(items, it)
	}
	return items
}
