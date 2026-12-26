package catalog

import "sync"

// RightsKey names a role and an object whose rights are kept: a schema by its
// name, a relation by its OID with the owner, which changes in place.
type RightsKey struct {
	Schema               string
	Role, DB, Rel, Owner uint32
}

// rightsCache keeps what a role may do until the next change of the catalog,
// which GRANT, a membership and an owner are part of, as PostgreSQL does in the
// syscache and with the roles of roles_is_member_of.
type rightsCache struct {
	mu      sync.RWMutex
	version uint64
	rights  map[RightsKey]uint64
}

const rightsCacheMax = 1 << 16

// Rights returns what compute answered for key since the catalog changed.
// compute must read the catalog only through its methods.
func (c *InMemory) Rights(key RightsKey, compute func() uint64) uint64 {
	r := c.state().rights
	// Read first: a change whose version compute does not know yet makes the
	// answer too old, never too new.
	version := c.Version()
	r.mu.RLock()
	rights, ok := r.rights[key]
	ok = ok && r.version == version
	r.mu.RUnlock()
	if ok {
		return rights
	}
	rights = compute()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.version > version {
		return rights
	}
	if r.version < version || r.rights == nil || len(r.rights) >= rightsCacheMax {
		r.version, r.rights = version, map[RightsKey]uint64{}
	}
	r.rights[key] = rights
	return rights
}
