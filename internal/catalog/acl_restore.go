package catalog

import "strings"

// ACLObjectKind selects an object class's privilege letters and the owner's
// default set when an ACL is read back from its catalog heap.
type ACLObjectKind int

const (
	ACLKindTable ACLObjectKind = iota
	ACLKindSequence
	ACLKindSchema
	ACLKindFunction
	ACLKindType
	ACLKindForeignDataWrapper
	ACLKindForeignServer
)

// ACLEntry is one aclitem with its role names resolved. An empty Grantee is
// PUBLIC; Privileges is aclitemout's letter string, "*" for a grant option.
type ACLEntry struct {
	Grantee, Grantor, Privileges string
}

func aclKindLetters(kind ACLObjectKind) (order []aclPrivLetter, ownerDefault string) {
	switch kind {
	case ACLKindSequence:
		return sequenceACLPrivOrder, ownerSequenceACLString
	case ACLKindSchema:
		return schemaACLPrivOrder, ownerSchemaACLString
	case ACLKindFunction:
		return functionACLPrivOrder, ownerFunctionACLString
	case ACLKindType:
		return typeACLPrivOrder, ownerTypeACLString
	case ACLKindForeignDataWrapper:
		return foreignDataWrapperACLPrivOrder, ownerForeignDataWrapperACLString
	case ACLKindForeignServer:
		return foreignServerACLPrivOrder, ownerForeignServerACLString
	}
	return tableACLPrivOrder, ownerTableACLString
}

// parseACLLetters is renderACLLetters reversed; unknown letters are skipped.
func parseACLLetters(letters string, order []aclPrivLetter) map[string]bool {
	privs := map[string]bool{}
	for i := 0; i < len(letters); i++ {
		for _, p := range order {
			if p.letter == letters[i] {
				privs[p.keyword] = i+1 < len(letters) && letters[i+1] == '*'
			}
		}
	}
	return privs
}

// noteACLRoleNameLocked returns name's key in the ACL store and keeps its
// spelling when that differs. Caller holds c.mu.
func (c *InMemory) noteACLRoleNameLocked(name string) string {
	key := strings.ToLower(name)
	if key != name {
		c.roleACLDisplay[key] = name
	}
	return key
}

// RestoreObjectACL replaces oid's ACL with the non-NULL one stored in its
// catalog row (pg_class.relacl, pg_namespace.nspacl, ...). owner is the
// object's owner: the store keeps the owner's entry and its grants under the
// key "postgres", and leaves out an entry that still holds the full default,
// which IsOwnerACLRevoked tells apart from one a REVOKE has touched.
//
// On an object that postgres does not own, an entry granted to postgres has
// no place in the store and is skipped; a superuser does not need it.
// M0146-0161.
func (c *InMemory) RestoreObjectACL(oid uint32, kind ACLObjectKind, owner string, entries []ACLEntry) {
	order, ownerDefault := aclKindLetters(kind)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.forgetACLLocked(oid)
	byRole := map[string]map[string]bool{}
	grantors := map[string]string{}
	var grantOrder []string
	ownerHeld := false
	for _, e := range entries {
		if strings.EqualFold(e.Grantee, owner) {
			ownerHeld = true
			if e.Privileges != ownerDefault || len(entries) == 1 {
				byRole[aclOwnerRole] = parseACLLetters(e.Privileges, order)
			}
			continue
		}
		role := publicPseudoRole
		if e.Grantee != "" {
			role = c.noteACLRoleNameLocked(e.Grantee)
		}
		if role == aclOwnerRole {
			continue
		}
		privs := parseACLLetters(e.Privileges, order)
		if len(privs) == 0 {
			continue
		}
		if byRole[role] == nil {
			byRole[role] = map[string]bool{}
			grantOrder = append(grantOrder, role)
		}
		for p, withGrantOption := range privs {
			byRole[role][p] = byRole[role][p] || withGrantOption
		}
		grantors[role] = aclOwnerRole
		if !strings.EqualFold(e.Grantor, owner) {
			grantors[role] = c.noteACLRoleNameLocked(e.Grantor)
		}
	}
	if !ownerHeld {
		c.relACLOwnerRevoked[oid] = true
		c.relACLEmptied[oid] = len(byRole) == 0
	}
	if len(byRole) == 0 {
		return
	}
	c.tableACLs[oid] = byRole
	if len(grantOrder) > 0 {
		c.tableACLOrder[oid] = grantOrder
		c.tableACLGrantor[oid] = grantors
	}
}

// RestoreColumnACL is RestoreObjectACL for pg_attribute.attacl, which has no
// owner default. M0146-0161.
func (c *InMemory) RestoreColumnACL(relOID uint32, attNum int16, entries []ACLEntry) {
	key := attrACLKey{relOID: relOID, attNum: attNum}
	c.mu.Lock()
	delete(c.attrACLs, key)
	delete(c.attrACLOrder, key)
	delete(c.attrACLGrantor, key)
	c.mu.Unlock()
	for _, e := range entries {
		grantee := e.Grantee
		if grantee == "" {
			grantee = "PUBLIC"
		}
		for p, withGrantOption := range parseACLLetters(e.Privileges, tableACLPrivOrder) {
			c.GrantColumnPrivilegeAs(relOID, attNum, grantee, p, withGrantOption, e.Grantor)
		}
	}
}

// forgetACLLocked drops everything the store records for oid.
func (c *InMemory) forgetACLLocked(oid uint32) {
	delete(c.tableACLs, oid)
	delete(c.tableACLGrantor, oid)
	delete(c.tableACLOrder, oid)
	delete(c.relACLEmptied, oid)
	delete(c.relACLOwnerRevoked, oid)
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
