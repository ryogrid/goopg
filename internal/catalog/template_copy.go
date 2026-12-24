package catalog

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
)

// TemplateObjects are the objects CREATE DATABASE copies from its template
// besides relations and schemas, as registered in the new database.
//
// PostgreSQL copies the catalogs file by file, so the objects keep their OIDs.
// goopg finds routines, operators, wrappers, servers and extensions by OID
// without asking for the database, so the copies get new ones; OIDs maps the
// old address to the new OID.
type TemplateObjects struct {
	Routines   []*Routine
	Operators  []*UserOperator
	Wrappers   []*ForeignDataWrapper
	Servers    []*ForeignServer
	Mappings   []*UserMapping
	Extensions []Extension
	// DefaultACLs are the rows of pg_default_acl, not registered yet.
	DefaultACLs []DefaultACL
	// Members maps the new address of a member to the new OID of its extension.
	// Relations and types are missing until AddRelationMembers.
	Members map[ObjectAddress]uint32
	// DroppedExtensions were removed from the template after initdb.
	DroppedExtensions []Extension

	OIDs map[ObjectAddress]uint32
	src  uint32
}

const (
	classPgOperator      = 2617
	classPgFdw           = 2328
	classPgForeignServer = 1417
)

// HasTemplateObjects reports whether database dbOid has something that
// CopyTemplateObjects or CopyUserSchemas copies.
func (c *InMemory) HasTemplateObjects(dbOid uint32, name string) bool {
	db := NamespaceDBOid(dbOid)
	if slices.ContainsFunc(c.routines.List(), func(r *Routine) bool { return r.DBOid == db }) ||
		len(c.ListUserOperators(db)) > 0 || len(c.ListForeignDataWrappers(db)) > 0 ||
		len(c.ListForeignServers(db)) > 0 || len(c.DefaultACLs(db)) > 0 || len(c.UserSchemasInDB(db)) > 0 {
		return true
	}
	return !slices.EqualFunc(c.ListExtensions(name), c.ListExtensions("template0"), sameExtension)
}

func sameExtension(a, b Extension) bool {
	a.Database = b.Database
	return a == b
}

// CopyTemplateObjects registers copies of the routines, operators, foreign-data
// objects and extensions of database src in database dst. Schemas keep their
// OIDs (CopyUserSchemas). Storing the rows is the caller's, and so is removing
// what was registered if this fails: DropDatabase does it.
func (c *InMemory) CopyTemplateObjects(src, dst uint32, srcName, dstName string) (*TemplateObjects, error) {
	src, dst = NamespaceDBOid(src), NamespaceDBOid(dst)
	t := &TemplateObjects{OIDs: make(map[ObjectAddress]uint32), Members: make(map[ObjectAddress]uint32), src: src}

	for _, r := range c.routines.List() {
		if r.DBOid != src || IsTempSchemaName(r.Schema) {
			continue
		}
		n := *r
		n.OID, n.DBOid = 0, dst
		n.Config = slices.Clone(r.Config)
		created, err := c.routines.Create(&n, false)
		if err != nil {
			return nil, err
		}
		t.copied(c, depClassPgProc, r.OID, created.OID, dst)
		t.Routines = append(t.Routines, created)
	}
	for _, r := range t.Routines {
		r.RoutineCallOIDs = slices.Clone(r.RoutineCallOIDs)
		for i, oid := range r.RoutineCallOIDs {
			r.RoutineCallOIDs[i] = t.oid(depClassPgProc, oid)
		}
	}

	c.copyOperators(t, dst)

	for _, f := range c.ListForeignDataWrappers(src) {
		n := *f
		n.OID, n.DBOid, n.Options = 0, dst, slices.Clone(f.Options)
		n.HandlerOID, n.ValidatorOID = t.oid(depClassPgProc, f.HandlerOID), t.oid(depClassPgProc, f.ValidatorOID)
		created, ok := c.AddForeignDataWrapper(n)
		if !ok {
			return nil, fmt.Errorf("foreign-data wrapper \"%s\" already exists", f.Name)
		}
		t.copied(c, classPgFdw, f.OID, created.OID, dst)
		t.Wrappers = append(t.Wrappers, created)
	}
	for _, s := range c.ListForeignServers(src) {
		n := *s
		n.OID, n.DBOid, n.Options = 0, dst, slices.Clone(s.Options)
		created, ok := c.AddForeignServer(n)
		if !ok {
			return nil, fmt.Errorf("server \"%s\" already exists", s.Name)
		}
		t.copied(c, classPgForeignServer, s.OID, created.OID, dst)
		t.Servers = append(t.Servers, created)
	}
	for _, m := range c.ListUserMappings(src) {
		n := *m
		n.OID, n.DBOid, n.Options = 0, dst, slices.Clone(m.Options)
		created, ok := c.AddUserMapping(n)
		if !ok {
			return nil, fmt.Errorf("user mapping for \"%s\" already exists for server \"%s\"", c.MappingUserName(m.UserOID), m.SrvName)
		}
		t.Mappings = append(t.Mappings, created)
	}
	for _, d := range c.DefaultACLs(src) {
		d.OID, d.DBOid = 0, dst
		t.DefaultACLs = append(t.DefaultACLs, d)
	}
	return t, c.copyExtensions(t, dst, srcName, dstName)
}

// copyOperators copies the operators, whose links among each other need every
// new OID first.
func (c *InMemory) copyOperators(t *TemplateObjects, dst uint32) {
	olds := slices.DeleteFunc(c.ListUserOperators(t.src), func(op *UserOperator) bool { return c.IsTempNamespace(op.NamespaceOID) })
	c.mu.Lock()
	for _, op := range olds {
		n := *op
		n.OID, n.DBOid = c.allocOIDLocked(), dst
		t.OIDs[ObjectAddress{classPgOperator, op.OID}] = n.OID
		for key, o := range c.userOperators {
			if o == op {
				// The key is the database, a NUL and the signature.
				_, signature, _ := strings.Cut(key, "\x00")
				c.userOperators[strconv.FormatUint(uint64(dst), 10)+"\x00"+signature] = &n
				break
			}
		}
		t.Operators = append(t.Operators, &n)
	}
	for _, op := range t.Operators {
		op.FuncOID = t.oid(depClassPgProc, op.FuncOID)
		op.RestrictOID, op.JoinOID = t.oid(depClassPgProc, op.RestrictOID), t.oid(depClassPgProc, op.JoinOID)
		op.CommutatorOID, op.NegatorOID = t.oid(classPgOperator, op.CommutatorOID), t.oid(classPgOperator, op.NegatorOID)
	}
	c.mu.Unlock()
	for _, op := range olds {
		t.copied(c, classPgOperator, op.OID, t.OIDs[ObjectAddress{classPgOperator, op.OID}], dst)
	}
}

func (c *InMemory) copyExtensions(t *TemplateObjects, dst uint32, srcName, dstName string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	src := c.listExtensionsLocked(srcName)
	for _, old := range c.listExtensionsLocked(dstName) {
		if !slices.ContainsFunc(src, func(e Extension) bool { return e.OID == old.OID }) {
			delete(c.extensions, extensionKey{old.Database, old.Name})
			t.DroppedExtensions = append(t.DroppedExtensions, old)
		}
	}
	for _, e := range src {
		if e.Database == "" {
			continue // already in every database
		}
		oldOID := e.OID
		e.Database = dstName
		if e.OID >= FirstUserOID {
			e.OID = c.allocOIDLocked()
		}
		// initdb's extensions are in the new database already, maybe altered here.
		if have := c.extensions[extensionKey{dstName, e.Name}]; have == nil || *have != e {
			c.extensions[extensionKey{dstName, e.Name}] = &e
			t.Extensions = append(t.Extensions, e)
		}
		t.OIDs[ObjectAddress{classPgExtension, oldOID}] = e.OID
		c.copyCommentLocked(classPgExtension, oldOID, e.OID, t.src, dst)
		for _, m := range c.extensionMembersLocked(t.src, oldOID) {
			switch m.Class {
			case RelationRelationId, TypeRelationId:
				continue
			case classPgNamespace, classPgLanguage:
			case depClassPgProc, classPgOperator, classPgFdw, classPgForeignServer:
				n, ok := t.OIDs[m]
				if !ok {
					return memberNotCopied(e.Name, m)
				}
				m.OID = n
			default:
				return memberNotCopied(e.Name, m)
			}
			t.Members[m] = e.OID
			c.extensionMembers[extensionMemberKey{dst, m}] = e.OID
		}
	}
	return nil
}

// AddRelationMembers makes the copied relations and their row types members of
// the copied extensions; newOID gives the OID an object of the template has in
// the copy, 0 for one that was not copied.
func (c *InMemory) AddRelationMembers(t *TemplateObjects, dst uint32, newOID func(old ObjectAddress) uint32) error {
	dst = NamespaceDBOid(dst)
	for old, ext := range t.OIDs {
		if old.Class != classPgExtension {
			continue
		}
		for _, m := range c.ExtensionMembers(t.src, old.OID) {
			if m.Class != RelationRelationId && m.Class != TypeRelationId {
				continue
			}
			oid := newOID(m)
			if oid == 0 {
				e, _ := c.ExtensionByOID(ext, "")
				return memberNotCopied(e.Name, m)
			}
			m.OID = oid
			t.Members[m] = ext
			c.SetExtensionMember(dst, m, ext)
		}
	}
	return nil
}

func memberNotCopied(ext string, m ObjectAddress) error {
	return fmt.Errorf("extension \"%s\" has a member that cannot be copied (catalog %d, OID %d)", ext, m.Class, m.OID)
}

// oid is the new OID of an object, or oid itself for one that every database
// has.
func (t *TemplateObjects) oid(class, oid uint32) uint32 {
	if n, ok := t.OIDs[ObjectAddress{class, oid}]; ok {
		return n
	}
	return oid
}

// copied notes an object's new OID and gives it the privileges and the comment
// of the old one.
func (t *TemplateObjects) copied(c *InMemory, class, old, oid, dst uint32) {
	t.OIDs[ObjectAddress{class, old}] = oid
	c.mu.Lock()
	defer c.mu.Unlock()
	c.copyACLLocked(old, oid)
	c.copyCommentLocked(class, old, oid, t.src, dst)
}

func (c *InMemory) copyCommentLocked(class, old, oid, src, dst uint32) {
	if s := c.comments[commentKey{DBOid: src, ClassOID: class, ObjOID: old}]; s != "" {
		c.comments[commentKey{DBOid: dst, ClassOID: class, ObjOID: oid}] = s
	}
}

// CopyObjectACL gives a copied object the privileges of the original.
func (c *InMemory) CopyObjectACL(old, oid uint32) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.copyACLLocked(old, oid)
}

// copyACLLocked copies what forgetACLLocked forgets.
func (c *InMemory) copyACLLocked(old, oid uint32) {
	if acl, ok := c.tableACLs[old]; ok {
		byRole := make(map[string]map[string]bool, len(acl))
		for role, privileges := range acl {
			byRole[role] = maps.Clone(privileges)
		}
		c.tableACLs[oid] = byRole
	}
	copyEntry(c.tableACLGrantor, old, oid, maps.Clone)
	copyEntry(c.tableACLOrder, old, oid, slices.Clone)
	copyEntry(c.aclItems, old, oid, slices.Clone)
	same := func(b bool) bool { return b }
	copyEntry(c.relACLEmptied, old, oid, same)
	copyEntry(c.relACLOwnerRevoked, old, oid, same)
	copyEntry(c.aclOwnerDisplay, old, oid, func(s string) string { return s })
	for from := range maps.Clone(c.attrACLs) {
		if from.relOID != old {
			continue
		}
		to := attrACLKey{relOID: oid, attNum: from.attNum}
		byRole := make(map[string]map[string]bool, len(c.attrACLs[from]))
		for role, privileges := range c.attrACLs[from] {
			byRole[role] = maps.Clone(privileges)
		}
		c.attrACLs[to] = byRole
		copyEntry(c.attrACLOrder, from, to, slices.Clone)
		copyEntry(c.attrACLGrantor, from, to, maps.Clone)
	}
}

// CopyComments gives database dst the comments of the template, the ones on its
// relations and what belongs to them included; newOID finds the relations that
// have a new OID.
func (c *InMemory) CopyComments(t *TemplateObjects, dst uint32, newOID func(old ObjectAddress) uint32) {
	db := NamespaceDBOid(dst)
	src := make(map[commentKey]string)
	c.mu.RLock()
	for k, text := range c.comments {
		if k.DBOid == t.src {
			src[k] = text
		}
	}
	c.mu.RUnlock()
	for k, text := range src {
		k.DBOid, k.ObjOID = db, t.oid(k.ClassOID, k.ObjOID)
		if k.ClassOID == RelationRelationId {
			if oid := newOID(ObjectAddress{k.ClassOID, k.ObjOID}); oid != 0 {
				k.ObjOID = oid
			}
		}
		c.mu.Lock()
		c.comments[k] = text
		c.mu.Unlock()
	}
}

func copyEntry[K comparable, V any](m map[K]V, old, oid K, clone func(V) V) {
	if v, ok := m[old]; ok {
		m[oid] = clone(v)
	}
}

// dropDatabaseForeignLocked forgets a dropped database's foreign-data objects.
func (c *InMemory) dropDatabaseForeignLocked(db uint32) {
	maps.DeleteFunc(c.fdws, func(_ string, f *ForeignDataWrapper) bool { return f.DBOid == db })
	maps.DeleteFunc(c.foreignServers, func(_ string, s *ForeignServer) bool { return s.DBOid == db })
	maps.DeleteFunc(c.userMappings, func(_ string, m *UserMapping) bool { return m.DBOid == db })
	c.dropDefaultACLsLocked(db)
}
