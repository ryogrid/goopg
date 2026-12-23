package catalog

import (
	"maps"
	"slices"
	"sort"
	"strings"
)

// PostgreSQL's DEFACLOBJ_* object-type letters (pg_default_acl.h); all six
// are stored and rendered. LARGE OBJECTS joined the other five once
// pg_largeobject_metadata became real (M0149-0001h1a). M0110-0001 (DU-002
// slice 438 follow-up).
const (
	DefaultACLObjTypeRelation    byte = 'r' // TABLES
	DefaultACLObjTypeSequence    byte = 'S' // SEQUENCES
	DefaultACLObjTypeFunction    byte = 'f' // FUNCTIONS / ROUTINES
	DefaultACLObjTypeType        byte = 'T' // TYPES
	DefaultACLObjTypeNamespace   byte = 'n' // SCHEMAS
	DefaultACLObjTypeLargeObject byte = 'L' // LARGE OBJECTS
)

// defaultACLKey identifies one pg_default_acl row: the target role, the
// target schema (0 = no IN SCHEMA, a global default), and the object type.
// Mirrors pg_default_acl's own (defaclrole, defaclnamespace, defaclobjtype)
// uniqueness. M0110-0001 (DU-002 slice 438 follow-up).
type defaultACLKey struct {
	RoleOID   uint32
	SchemaOID uint32
	ObjType   byte
}

// DefaultACLEntry is one row DefaultACLEntries returns, for pg_default_acl's
// VirtualRows.
type DefaultACLEntry struct {
	OID       uint32
	RoleOID   uint32
	SchemaOID uint32 // 0 = global
	ObjType   byte
}

// defaultACLPrivInfo returns the canonical aclitemout privilege-letter order
// for objType, reusing the exact same tables pg_class/pg_proc/pg_type/
// pg_namespace ACL rendering already uses (tableACLPrivOrder etc — a default
// ACL for TABLES grants the identical privilege set a real table does, and
// so on for the other four modeled object types). ok is false for an
// unrecognized objType.
func defaultACLPrivInfo(objType byte) (privOrder []aclPrivLetter, ok bool) {
	switch objType {
	case DefaultACLObjTypeRelation:
		return tableACLPrivOrder, true
	case DefaultACLObjTypeSequence:
		return sequenceACLPrivOrder, true
	case DefaultACLObjTypeFunction:
		return functionACLPrivOrder, true
	case DefaultACLObjTypeType:
		return typeACLPrivOrder, true
	case DefaultACLObjTypeNamespace:
		return schemaACLPrivOrder, true
	case DefaultACLObjTypeLargeObject:
		return largeObjectACLPrivOrder, true
	}
	return nil, false
}

// DefaultACLObjTypeFromParserObjType maps the parser's
// AlterDefaultPrivilegesStmt.ObjType string ("table"/"sequence"/"function"/
// "type"/"schema"/"largeobject") to the DEFACLOBJ_* byte pg_default_acl
// stores. ok is false for an unrecognized string (should not happen — the
// parser only ever produces one of the six).
func DefaultACLObjTypeFromParserObjType(objType string) (byte, bool) {
	switch objType {
	case "table":
		return DefaultACLObjTypeRelation, true
	case "sequence":
		return DefaultACLObjTypeSequence, true
	case "function":
		return DefaultACLObjTypeFunction, true
	case "type":
		return DefaultACLObjTypeType, true
	case "schema":
		return DefaultACLObjTypeNamespace, true
	case "largeobject":
		return DefaultACLObjTypeLargeObject, true
	}
	return 0, false
}

// DefaultACLNormalizePriv maps a parsed ALTER DEFAULT PRIVILEGES privilege
// keyword to its canonical form — "ALL"/"ALL PRIVILEGES" expands to every
// right modeled for objType. An unrecognized keyword, or an objType this
// package does not model, yields nil; the
// caller silently skips it, matching normalizeParameterPriv/
// normalizeDatabasePriv's existing convention elsewhere in this codebase.
func DefaultACLNormalizePriv(objType byte, priv string) []string {
	privOrder, ok := defaultACLPrivInfo(objType)
	if !ok {
		return nil
	}
	priv = strings.ToUpper(strings.TrimSpace(priv))
	if priv == "ALL" || priv == "ALL PRIVILEGES" {
		out := make([]string, len(privOrder))
		for i, pl := range privOrder {
			out[i] = pl.keyword
		}
		return out
	}
	for _, pl := range privOrder {
		if pl.keyword == priv {
			return []string{priv}
		}
	}
	return nil
}

// defaultACLOwnerString returns the owner's full privilege-letter set for
// objType (the baseline a fresh *global* default-ACL entry seeds from —
// see DefaultACLText), reusing the same owner-string constants relacl/typacl/
// proacl/nspacl rendering already uses.
func defaultACLOwnerString(objType byte) string {
	switch objType {
	case DefaultACLObjTypeRelation:
		return ownerTableACLString
	case DefaultACLObjTypeSequence:
		return ownerSequenceACLString
	case DefaultACLObjTypeFunction:
		return ownerFunctionACLString
	case DefaultACLObjTypeType:
		return ownerTypeACLString
	case DefaultACLObjTypeNamespace:
		return ownerSchemaACLString
	case DefaultACLObjTypeLargeObject:
		return ownerLargeObjectACLString
	}
	return ""
}

// DefaultACLOID returns the synthetic pg_default_acl.oid for the
// (roleOID, schemaOID, objType) triple, minting one from the shared nextOID
// counter on first use — mirrors ParameterACLOID's lazy-create pattern (real
// PostgreSQL likewise only rows a pg_default_acl tuple once a GRANT
// materializes one, ParameterAclCreate/SetDefaultACL). schemaOID 0 means "no
// IN SCHEMA" (a global default); this is recorded per-OID so DefaultACLText
// can select the right rendering (a global entry has an implicit
// acldefault() baseline, a schema-scoped one does not — aclchk.c's
// SetDefaultACL). M0110-0001 (DU-002 slice 438 follow-up).
func (c *InMemory) DefaultACLOID(roleOID, schemaOID uint32, objType byte) uint32 {
	key := defaultACLKey{RoleOID: roleOID, SchemaOID: schemaOID, ObjType: objType}
	c.mu.Lock()
	defer c.mu.Unlock()
	if oid, ok := c.defaultACLOIDs[key]; ok {
		return oid
	}
	oid := c.allocOIDLocked()
	c.defaultACLOIDs[key] = oid
	c.defaultACLKeys[oid] = key
	c.defaultACLGlobal[oid] = schemaOID == 0
	return oid
}

// HasDefaultACL reports whether the (roleOID, schemaOID, objType) triple
// currently has a materialized, non-empty pg_default_acl row, without
// minting one — mirrors HasParameterACL. REVOKE against a triple that either
// never had a row or whose ACL has already returned to its implicit default
// (at which point real PostgreSQL deletes the row) is a no-op; callers gate
// on this before calling RevokeDefaultACLPrivilege so a bare REVOKE never
// mints a hollow entry.
func (c *InMemory) HasDefaultACL(roleOID, schemaOID uint32, objType byte) bool {
	key := defaultACLKey{RoleOID: roleOID, SchemaOID: schemaOID, ObjType: objType}
	c.mu.RLock()
	defer c.mu.RUnlock()
	oid, ok := c.defaultACLOIDs[key]
	if !ok {
		return false
	}
	return len(c.tableACLs[oid]) > 0
}

// GrantDefaultACLPrivilege records that grantee ("public" for PUBLIC) is
// granted priv on the default-ACL entry aclOID (minted by DefaultACLOID).
// This is a thin alias for GrantTablePrivilegeWithGrantOption: a default-ACL
// entry shares the exact same synthetic-OID-keyed store every other
// virtual-only ACL class (parameter, and — for the global-entry case — the
// owner-injection rendering) already uses, so no new storage engine is
// needed, only a dedicated renderer (DefaultACLText). M0110-0001 (DU-002
// slice 438 follow-up).
func (c *InMemory) GrantDefaultACLPrivilege(aclOID uint32, grantee, priv string, withGrantOption bool) {
	c.GrantTablePrivilegeWithGrantOption(aclOID, grantee, priv, withGrantOption)
}

// RevokeDefaultACLPrivilege is GrantDefaultACLPrivilege's inverse.
func (c *InMemory) RevokeDefaultACLPrivilege(aclOID uint32, grantee, priv string) {
	c.RevokeTablePrivilege(aclOID, grantee, priv)
}

// DefaultACLText renders the pg_default_acl.defaclacl aclitem[] text for the
// default-ACL entry aclOID, or "" (SQL NULL) once no grant survives.
//
// A *global* entry (no IN SCHEMA) reuses relaclTextLockedFor's owner-
// injection engine as-is: PostgreSQL's SetDefaultACL (aclchk.c) seeds a fresh
// global entry's baseline from acldefault(objtype, roleid) — the exact same
// "owner implicitly holds full rights until explicitly touched" rule
// pg_class.relacl/pg_proc.proacl/pg_type.typacl/pg_namespace.nspacl already
// implement here — under the simplifying assumption shared by every other
// ACL store in this package that the owning role is always "postgres"
// (goopg's current_user resolves to "postgres" unconditionally; a
// `FOR ROLE <other>` target's *implicit* baseline is not separately modeled,
// though grants explicitly naming that role as a grantee still render
// correctly — see the deferral ledger).
//
// A *schema-scoped* entry (IN SCHEMA given) has no implicit baseline at all
// (aclchk.c's make_empty_acl() branch for a valid nspid), so it is rendered
// with no synthetic owner line — every grantee, including "postgres" if
// explicitly granted, appears uniformly.
func (c *InMemory) DefaultACLText(aclOID uint32, objType byte) string {
	privOrder, ok := defaultACLPrivInfo(objType)
	if !ok {
		return ""
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.defaultACLGlobal[aclOID] {
		// A global pg_default_acl row's baseline is acldefault(objtype, owner)
		// (aclchk.c's SetDefaultACL), so the PUBLIC item leads the array for
		// exactly the classes whose world default is non-zero — FUNCTION
		// (EXECUTE) and TYPE (USAGE). Relations, sequences, schemas and large
		// objects have none (acl.c:804).
		world := aclNoWorldDefault
		if objType == 'f' || objType == 'T' {
			world = aclHasWorldDefault
		}
		return c.relaclTextLockedFor(aclOID, privOrder, defaultACLOwnerString(objType), world)
	}
	return c.defaultACLTextNoOwnerLocked(aclOID, privOrder)
}

// defaultACLTextNoOwnerLocked renders aclOID's grantees with no owner
// injection at all — the schema-scoped counterpart of relaclTextLockedFor's
// tail (grantee ordering/quoting/PUBLIC-mapping logic is identical; only the
// leading implicit-owner item is omitted). Caller must hold c.mu.
func (c *InMemory) defaultACLTextNoOwnerLocked(aclOID uint32, privOrder []aclPrivLetter) string {
	byRole := c.tableACLs[aclOID]
	if len(byRole) == 0 {
		return ""
	}
	roles := make([]string, 0, len(byRole))
	seen := make(map[string]bool, len(byRole))
	for _, role := range c.tableACLOrder[aclOID] {
		if seen[role] {
			continue
		}
		if _, ok := byRole[role]; !ok {
			continue
		}
		seen[role] = true
		roles = append(roles, role)
	}
	var missing []string
	for role := range byRole {
		if seen[role] {
			continue
		}
		missing = append(missing, role)
	}
	sort.Strings(missing)
	roles = append(roles, missing...)
	var items []string
	for _, role := range roles {
		letters := renderACLLetters(byRole[role], privOrder)
		if letters == "" {
			continue
		}
		grantee := role
		if grantee == publicPseudoRole {
			grantee = ""
		} else if disp, ok := c.roleACLDisplay[role]; ok {
			grantee = disp
		}
		items = append(items, aclQuoteName(grantee)+"="+letters+"/postgres")
	}
	if len(items) == 0 {
		return ""
	}
	return "{" + strings.Join(items, ",") + "}"
}

// DefaultACLEntries returns every default-ACL triple that currently has a
// materialized, non-empty row, sorted by OID for determinism — mirrors
// ParameterACLEntries. A triple whose ACL has fully returned to its implicit
// default (its tableACLs entry emptied by RevokeTablePrivilege) is omitted,
// matching PostgreSQL's own row deletion in that case (SetDefaultACL,
// aclchk.c). M0110-0001 (DU-002 slice 438 follow-up).
func (c *InMemory) DefaultACLEntries() []DefaultACLEntry {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]DefaultACLEntry, 0, len(c.defaultACLKeys))
	for oid, key := range c.defaultACLKeys {
		if len(c.tableACLs[oid]) == 0 {
			continue
		}
		out = append(out, DefaultACLEntry{OID: oid, RoleOID: key.RoleOID, SchemaOID: key.SchemaOID, ObjType: key.ObjType})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].OID < out[j].OID })
	return out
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
// and returns a function that puts them back. ALTER DEFAULT PRIVILEGES
// records one before changing a pg_default_acl entry so a ROLLBACK restores
// it, as PG's catalog update is transactional (M0149-0001h1a).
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

// ApplyDefaultACL gives a newly created object relOID the ACL
// get_user_default_acl (aclchk.c) computes for (ownerOID, schemaOID,
// objType): the owner's global pg_default_acl entry — or acldefault when it
// has none — merged with the schema-scoped entry (aclmerge). It reports
// false, leaving relOID at its hardwired default, when neither entry exists.
// Both entries live in the same per-OID ACL maps a table's relacl does, so
// the global entry's state (grants, their order and grantors, and an
// owner-side REVOKE) is copied over and the schema entry's grants are OR-ed
// in.
func (c *InMemory) ApplyDefaultACL(relOID, ownerOID, schemaOID uint32, objType byte) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	live := func(roleOID, nsp uint32) (uint32, bool) {
		oid, ok := c.defaultACLOIDs[defaultACLKey{RoleOID: roleOID, SchemaOID: nsp, ObjType: objType}]
		return oid, ok && len(c.tableACLs[oid]) > 0
	}
	gOID, gOK := live(ownerOID, 0)
	var sOID uint32
	sOK := false
	if schemaOID != 0 {
		sOID, sOK = live(ownerOID, schemaOID)
	}
	if !gOK && !sOK {
		return false
	}
	delete(c.tableACLs, relOID)
	delete(c.tableACLOrder, relOID)
	delete(c.tableACLGrantor, relOID)
	delete(c.relACLEmptied, relOID)
	delete(c.relACLOwnerRevoked, relOID)
	merge := func(src uint32) {
		srcACL := c.tableACLs[src]
		roles := append([]string(nil), c.tableACLOrder[src]...)
		seen := map[string]bool{}
		for _, r := range roles {
			seen[r] = true
		}
		var rest []string
		for r := range srcACL {
			if !seen[r] {
				rest = append(rest, r)
			}
		}
		sort.Strings(rest)
		roles = append(roles, rest...)
		dst := c.tableACLs[relOID]
		if dst == nil {
			dst = make(map[string]map[string]bool)
			c.tableACLs[relOID] = dst
		}
		for _, role := range roles {
			privs, ok := srcACL[role]
			if !ok {
				continue
			}
			d := dst[role]
			if d == nil {
				d = make(map[string]bool, len(privs))
				dst[role] = d
				if role != aclOwnerRole {
					c.tableACLOrder[relOID] = append(c.tableACLOrder[relOID], role)
				}
			}
			for p, wgo := range privs {
				d[p] = d[p] || wgo
			}
			if g, ok := c.tableACLGrantor[src][role]; ok {
				if c.tableACLGrantor[relOID] == nil {
					c.tableACLGrantor[relOID] = make(map[string]string)
				}
				c.tableACLGrantor[relOID][role] = g
			}
		}
	}
	if gOK {
		merge(gOID)
		if v, ok := c.relACLEmptied[gOID]; ok {
			c.relACLEmptied[relOID] = v
		}
		if v, ok := c.relACLOwnerRevoked[gOID]; ok {
			c.relACLOwnerRevoked[relOID] = v
		}
	}
	if sOK {
		merge(sOID)
	}
	return true
}
