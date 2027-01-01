package catalog

import "sort"

// BootstrapSchemaChange is one bootstrap schema (pg_catalog, pg_toast,
// public, information_schema) whose pg_namespace row a database has changed:
// dropped (Hidden, NewName empty), renamed (Hidden, NewName set, the row keeps
// OID), or given another owner (not Hidden). Owner is the row's owner after
// the change. M0150-0108.
type BootstrapSchemaChange struct {
	Name    string
	OID     uint32
	Hidden  bool
	NewName string
	Owner   uint32
}

// bootstrapSchemaChangesLocked lists db's changes to the bootstrap schemas,
// in OID order. Must be called with c.mu held.
func (c *InMemory) bootstrapSchemaChangesLocked(db uint32) []BootstrapSchemaChange {
	n := c.ns(db)
	var out []BootstrapSchemaChange
	for name, oid := range c.schemas {
		ch := BootstrapSchemaChange{Name: name, OID: oid, Hidden: n.hiddenBootstrap[name]}
		if ch.Hidden {
			for other, o := range n.schemas {
				if o == oid {
					ch.NewName = other
					ch.Owner = c.schemaOwnerOIDLocked(other, []uint32{db})
				}
			}
		} else if owner, ok := n.schemaOwners[name]; ok && owner != bootstrapSchemaOwner(name) {
			// The restart reload records every bootstrap row's owner; only
			// one that differs from pg_namespace.dat's is a change.
			ch.Owner = owner
		} else {
			continue
		}
		out = append(out, ch)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].OID < out[j].OID })
	return out
}

// BootstrapSchemaChanges lists the changes database dbOid made to the
// bootstrap schemas' pg_namespace rows (see BootstrapSchemaChange).
func (c *InMemory) BootstrapSchemaChanges(dbOid uint32) []BootstrapSchemaChange {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.bootstrapSchemaChangesLocked(NamespaceDBOid(dbOid))
}

// CopyBootstrapSchemaChanges gives database dst the template src's changes
// to the bootstrap schemas — createdb copies the template's pg_namespace, so
// a template without public makes a database without public. A renamed
// bootstrap schema's new name is a user-schema entry CopyUserSchemas copies;
// this copies the hidden old names and the owners. Returns the changes so
// the caller can rewrite dst's heap rows. M0150-0108.
func (c *InMemory) CopyBootstrapSchemaChanges(src, dst uint32) []BootstrapSchemaChange {
	c.mu.Lock()
	defer c.mu.Unlock()
	changes := c.bootstrapSchemaChangesLocked(NamespaceDBOid(src))
	if len(changes) == 0 {
		return nil
	}
	to := c.getOrCreateNS(NamespaceDBOid(dst))
	for _, ch := range changes {
		if ch.Hidden {
			to.hiddenBootstrap[ch.Name] = true
			delete(to.schemaOwners, ch.Name)
			continue
		}
		to.schemaOwners[ch.Name] = ch.Owner
	}
	return changes
}

// bootstrapSchemaOwner is a bootstrap schema's owner in pg_namespace.dat:
// pg_database_owner for public, the bootstrap superuser for the others.
func bootstrapSchemaOwner(name string) uint32 {
	if name == "public" {
		return pgDatabaseOwnerRoleOID
	}
	return 10
}
