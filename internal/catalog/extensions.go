package catalog

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"

	"github.com/goopg/goopg/internal/extension"
)

// Extension is a pg_extension row. pg_extension is a per-database catalog;
// Database names the one the row belongs to, "" for every database (tests).
type Extension struct {
	OID, Owner, NamespaceOID uint32
	Name, Version, Database  string
	Relocatable              bool
}

// ObjectAddress names an object by its catalog and OID.
type ObjectAddress struct{ Class, OID uint32 }

const (
	classPgExtension = 3079
	classPgLanguage  = 2612
	classPgNamespace = 2615

	// publicNamespaceOID is PG_PUBLIC_NAMESPACE.
	publicNamespaceOID = 2200

	// plpgsql as initdb installs it.
	plpgsqlExtensionOID = 13623
	plpgsqlLanguageOID  = 13627
)

// initdb runs plpgsql--1.0.sql, whose functions pg_proc.dat does not have.
func init() {
	pgProcNamesByOID[13624], pgProcArgTypeNamesByOID[13624] = "plpgsql_call_handler", nil
	pgProcNamesByOID[13625], pgProcArgTypeNamesByOID[13625] = "plpgsql_inline_handler", []string{"internal"}
	pgProcNamesByOID[13626], pgProcArgTypeNamesByOID[13626] = "plpgsql_validator", []string{"oid"}
}

type extensionKey struct{ database, name string }

type extensionMemberKey struct {
	dbOid uint32
	ObjectAddress
}

// extensionVisibleLocked reports whether e belongs to database; "" stands for
// any. The template databases share the bootstrap catalog of postgres, but only
// what initdb installed is taken to be in them. Caller holds c.mu.
func (c *InMemory) extensionVisibleLocked(e *Extension, database string) bool {
	return e.Database == "" || database == "" || e.Database == database ||
		e.OID < FirstUserOID && e.Database == "postgres" && NamespaceDBOid(c.databaseOid[database]) == DefaultDBOid
}

func (c *InMemory) extensionLocked(name, database string) *Extension {
	if e := c.extensions[extensionKey{database, name}]; e != nil {
		return e
	}
	for _, e := range c.extensions {
		if e.Name == name && c.extensionVisibleLocked(e, database) {
			return e
		}
	}
	return nil
}

func (c *InMemory) extensionByOIDLocked(oid uint32, database string) *Extension {
	for _, e := range c.extensions {
		if e.OID == oid && c.extensionVisibleLocked(e, database) {
			return e
		}
	}
	return nil
}

// CreateExtension adds a pg_extension row. A zero OID is assigned; startup
// passes the one it read.
func (c *InMemory) CreateExtension(e Extension) (uint32, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.extensionLocked(e.Name, e.Database) != nil {
		return 0, fmt.Errorf("extension \"%s\" already exists", e.Name)
	}
	if e.OID == 0 {
		e.OID = c.allocOIDLocked()
	} else if e.OID >= c.nextOID {
		c.nextOID = e.OID + 1
	}
	c.extensions[extensionKey{e.Database, e.Name}] = &e
	return e.OID, nil
}

// UpdateExtension applies change to an extension's row and returns the result.
func (c *InMemory) UpdateExtension(oid uint32, database string, change func(*Extension)) (Extension, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	old := c.extensionByOIDLocked(oid, database)
	if old == nil {
		return Extension{}, false
	}
	e := *old
	change(&e)
	c.extensions[extensionKey{old.Database, old.Name}] = &e
	return e, true
}

// DropExtension removes an extension and what records its members. The members
// are the caller's.
func (c *InMemory) DropExtension(oid uint32, database string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.extensionByOIDLocked(oid, database)
	if e == nil {
		return false
	}
	delete(c.extensions, extensionKey{e.Database, e.Name})
	for k, ext := range c.extensionMembers {
		if ext == oid {
			delete(c.extensionMembers, k)
		}
	}
	return true
}

// LookupExtension finds an extension of a database by name.
func (c *InMemory) LookupExtension(name, database string) (Extension, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if e := c.extensionLocked(name, database); e != nil {
		return *e, true
	}
	return Extension{}, false
}

// ExtensionByOID finds an extension of a database by OID.
func (c *InMemory) ExtensionByOID(oid uint32, database string) (Extension, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if e := c.extensionByOIDLocked(oid, database); e != nil {
		return *e, true
	}
	return Extension{}, false
}

// ExtensionOID is get_extension_oid with missing_ok.
func (c *InMemory) ExtensionOID(name, database string) uint32 {
	e, _ := c.LookupExtension(name, database)
	return e.OID
}

// ListExtensions returns the extensions of a database, every one for "", by OID.
func (c *InMemory) ListExtensions(database string) []Extension {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.listExtensionsLocked(database)
}

func (c *InMemory) listExtensionsLocked(database string) []Extension {
	var out []Extension
	for _, e := range c.extensions {
		if c.extensionVisibleLocked(e, database) {
			out = append(out, *e)
		}
	}
	slices.SortFunc(out, func(a, b Extension) int {
		return cmp.Or(cmp.Compare(a.OID, b.OID), cmp.Compare(a.Database, b.Database))
	})
	return out
}

// SetExtensionMember records or, with ext 0, removes the pg_depend entry of
// type 'e' that makes obj a member of an extension.
func (c *InMemory) SetExtensionMember(dbOid uint32, obj ObjectAddress, ext uint32) {
	c.mu.Lock()
	defer c.mu.Unlock()
	k := extensionMemberKey{dbOid, obj}
	if ext == 0 {
		delete(c.extensionMembers, k)
	} else {
		c.extensionMembers[k] = ext
	}
}

// ExtensionOf is getExtensionOfObject: the extension obj is a member of, or 0.
func (c *InMemory) ExtensionOf(dbOid uint32, obj ObjectAddress) uint32 {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if ext := c.extensionMembers[extensionMemberKey{dbOid, obj}]; ext != 0 {
		return ext
	}
	// initdb's members of plpgsql: its three functions and the language.
	if obj.Class == classPgLanguage && obj.OID == plpgsqlLanguageOID ||
		obj.Class == depClassPgProc && obj.OID > plpgsqlExtensionOID && obj.OID < plpgsqlLanguageOID {
		if c.extensionByOIDLocked(plpgsqlExtensionOID, c.databaseNameLocked(dbOid)) != nil {
			return plpgsqlExtensionOID
		}
	}
	return 0
}

// ExtensionMembers lists an extension's members, by OID.
func (c *InMemory) ExtensionMembers(dbOid, ext uint32) []ObjectAddress {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.extensionMembersLocked(dbOid, ext)
}

func (c *InMemory) extensionMembersLocked(dbOid, ext uint32) []ObjectAddress {
	var out []ObjectAddress
	for k, e := range c.extensionMembers {
		if e == ext && k.dbOid == dbOid {
			out = append(out, k.ObjectAddress)
		}
	}
	slices.SortFunc(out, func(a, b ObjectAddress) int { return cmp.Or(cmp.Compare(a.OID, b.OID), cmp.Compare(a.Class, b.Class)) })
	return out
}

// DatabaseNameForOID is the name of the database whose catalogs dbOid means.
func (c *InMemory) DatabaseNameForOID(dbOid uint32) string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.databaseNameLocked(dbOid)
}

// databaseNameLocked names a database by namespace OID.
func (c *InMemory) databaseNameLocked(dbOid uint32) string {
	if ns := NamespaceDBOid(dbOid); ns != DefaultDBOid {
		for name, oid := range c.databaseOid {
			if NamespaceDBOid(oid) == ns {
				return name
			}
		}
	}
	return "postgres"
}

// copyBuiltinExtensionsLocked gives a new database the extensions initdb put
// into its template.
func (c *InMemory) copyBuiltinExtensionsLocked(database string) {
	for _, e := range c.listExtensionsLocked("template1") {
		if e.OID < FirstUserOID && e.Database != "" {
			e.Database = database
			c.extensions[extensionKey{database, e.Name}] = &e
		}
	}
}

func (c *InMemory) dropDatabaseExtensionsLocked(database string, dbOid uint32) {
	for k := range c.extensions {
		if k.database == database {
			delete(c.extensions, k)
		}
	}
	for k := range c.extensionMembers {
		if k.dbOid == dbOid {
			delete(c.extensionMembers, k)
		}
	}
}

func (c *InMemory) renameDatabaseExtensionsLocked(oldName, newName string) {
	for k, old := range c.extensions {
		if k.database == oldName {
			e := *old
			e.Database = newName
			delete(c.extensions, k)
			c.extensions[extensionKey{newName, e.Name}] = &e
		}
	}
}

// ExtensionRowsForDB is pg_extension as a connection to database sees it.
func (c *InMemory) ExtensionRowsForDB(database string) [][]string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.extensionRowsLocked(database)
}

func (c *InMemory) extensionRowsLocked(database string) [][]string {
	var out [][]string
	for _, e := range c.listExtensionsLocked(database) {
		out = append(out, []string{
			foreignOIDText(e.OID), e.Name, foreignOIDText(foreignOwner(e.Owner)), foreignOIDText(e.NamespaceOID),
			boolText(e.Relocatable), e.Version,
			"", // extconfig: goopg has no pg_extension_config_dump
			"", // extcondition
		})
	}
	return out
}

// availableExtensionRows is the pg_available_extensions view.
func (c *InMemory) availableExtensionRows(dbOid uint32) [][]string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	db := c.databaseNameLocked(dbOid)
	var out [][]string
	for _, x := range extension.All() {
		installed := VirtualNull
		if e := c.extensionLocked(x.Name, db); e != nil {
			installed = e.Version
		}
		out = append(out, []string{x.Name, x.DefaultVersion, installed, x.Comment})
	}
	return out
}

// availableExtensionVersionRows is the pg_available_extension_versions view.
func (c *InMemory) availableExtensionVersionRows(dbOid uint32) [][]string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	db := c.databaseNameLocked(dbOid)
	var out [][]string
	for _, x := range extension.All() {
		e := c.extensionLocked(x.Name, db)
		schema, requires := VirtualNull, VirtualNull
		if x.Schema != "" {
			schema = x.Schema
		}
		if len(x.Requires) > 0 {
			requires = ArrayTextLiteral(x.Requires)
		}
		for _, v := range x.AvailableVersions() {
			out = append(out, []string{x.Name, v, boolText(e != nil && e.Version == v), boolText(x.Superuser),
				boolText(x.Trusted), boolText(x.Relocatable), schema, requires, x.Comment})
		}
	}
	return out
}

func (c *InMemory) isUserAggregateLocked(oid uint32) bool {
	for _, a := range c.userAggregates {
		if a.OID == oid {
			return true
		}
	}
	return false
}

// extensionDependRowsLocked is what CREATE EXTENSION puts into pg_depend: the
// extension's schema and prerequisites, and its members. The members that
// initdb gave to plpgsql are listed elsewhere. Caller holds c.mu.
func (c *InMemory) extensionDependRowsLocked(dbOid uint32) [][]string {
	var out [][]string
	add := func(obj, ref ObjectAddress, deptype string) {
		out = append(out, []string{foreignOIDText(obj.Class), foreignOIDText(obj.OID), "0",
			foreignOIDText(ref.Class), foreignOIDText(ref.OID), "0", deptype})
	}
	db := c.databaseNameLocked(dbOid)
	for _, e := range c.listExtensionsLocked(db) {
		self := ObjectAddress{classPgExtension, e.OID}
		// The schema public is the one bootstrap object that is not pinned.
		if e.NamespaceOID >= firstUnpinnedObjectID || e.NamespaceOID == publicNamespaceOID {
			add(self, ObjectAddress{classPgNamespace, e.NamespaceOID}, "n")
		}
		if x, ok := extension.Find(e.Name); ok {
			for _, name := range x.Requires {
				if req := c.extensionLocked(name, db); req != nil {
					add(self, ObjectAddress{classPgExtension, req.OID}, "n")
				}
			}
		}
		for _, m := range c.extensionMembersLocked(dbOid, e.OID) {
			if m.Class == depClassPgProc && c.routines != nil && c.routines.LookupByOID(m.OID) == nil && !c.isUserAggregateLocked(m.OID) {
				continue // dropped by a statement that does not know extensions
			}
			add(m, self, "e")
		}
	}
	slices.SortStableFunc(out, func(a, b []string) int {
		x, _ := strconv.ParseUint(a[1], 10, 32)
		y, _ := strconv.ParseUint(b[1], 10, 32)
		return cmp.Compare(x, y)
	})
	return out
}
