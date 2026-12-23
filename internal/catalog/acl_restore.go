package catalog

import "strings"

// noteRoleSpellingLocked keeps the spelling of a role, whose key in the
// registry is folded. Caller holds c.mu.
func (c *InMemory) noteRoleSpellingLocked(name string) {
	key := strings.ToLower(name)
	delete(c.roleACLDisplay, key)
	if key != name {
		c.roleACLDisplay[key] = name
	}
}

// NoteRoleSpelling keeps the case a GRANT spelled a role in: the role registry
// folds names. M0146-0161a.
func (c *InMemory) NoteRoleSpelling(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if strings.ToLower(name) != name {
		c.noteRoleSpellingLocked(name)
	}
}

// SetTableOwnerDuringReplay sets a relation's owner on a running standby, whose
// catalog refresh leaves relations it already knows as they are. M0146-0161.
func (c *InMemory) SetTableOwnerDuringReplay(relOID uint32, owner string) {
	if strings.EqualFold(owner, aclOwnerRole) {
		owner = ""
	}
	tbl, _, ok := c.LookupTableByOIDAllDBs(relOID)
	if !ok || relOID < FirstUserOID {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if tbl.Owner != owner {
		tbl.Owner = owner
	}
}
