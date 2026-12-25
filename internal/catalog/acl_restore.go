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
