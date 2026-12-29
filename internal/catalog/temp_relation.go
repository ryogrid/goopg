package catalog

import (
	"cmp"
	"strings"

	"github.com/goopg/goopg/internal/parser"
)

// ForSession returns a handle on the same catalog that resolves names as the
// session owner ("s<id>", executor.sessionTempOwner) does: its temporary
// relations come before all others, and pg_temp is its temporary schema
// (namespace.c). Those of other sessions are found under pg_temp_<id> only.
func (c *InMemory) ForSession(owner string) *InMemory {
	if owner == c.tempOwner {
		return c
	}
	return c.session(owner)
}

// ToRead returns a handle for looking at objects that the statement has no lock on.
// What another session does to them meanwhile is not taken for a change by the
// statement (TrackRelations).
func (c *InMemory) ToRead() *InMemory {
	if c.touched == nil {
		return c
	}
	v := c.session(c.tempOwner)
	v.viewer, v.bareTypes = c.viewer, c.bareTypes
	v.mu.reader = c.reads(&v.inMemoryState, v.viewer)
	v.touched = nil
	return v
}

func (c *InMemory) session(owner string) *InMemory {
	v := &InMemory{inMemoryState: c.live, catalogCommon: c.catalogCommon, touched: c.touched, atEnd: c.atEnd, tempOwner: owner, viewer: cmp.Or(owner, c.viewer), database: c.database}
	v.mu = catalogLock{rw: c.mu.rw, captures: c.mu.captures, record: c.mu.record, version: c.mu.version, writer: c.mu.writer}
	v.mu.reader = c.reads(&v.inMemoryState, v.viewer)
	return v
}

// TempSchemaName is the temporary schema of the session owner, "" for none.
func TempSchemaName(owner string) string {
	if owner == "" {
		return ""
	}
	return TempNamespaceName(owner)
}

// tempName is name in the temporary schema of the handle's session. only says
// that name can mean nothing else.
func (c *InMemory) tempName(name parser.ObjectName) (k string, only bool) {
	if name.Schema != "" && name.Schema != "pg_temp" {
		return "", false
	}
	if c.tempOwner == "" {
		return "", false
	}
	return TempNamespaceName(c.tempOwner) + "." + name.Name, name.Schema != ""
}

// tempSchemaOIDLocked is the OID of a temporary schema.
func (c *InMemory) tempSchemaOIDLocked(name string) (uint32, bool) {
	owner := c.tempOwner
	if name != "pg_temp" {
		id, ok := strings.CutPrefix(name, "pg_temp_")
		if !ok {
			return 0, false
		}
		owner = "s" + id
	}
	oid, ok := c.tempNamespaces[owner]
	return oid, ok
}

// ExplicitName is the name of a relation the catalog knows in schema, for a
// lookup: a name without a schema, as the catalog stores it for public, would
// find a temporary relation first.
func ExplicitName(schema, name string) parser.ObjectName {
	if schema == "" {
		schema = "public"
	}
	return parser.ObjectName{Schema: schema, Name: name}
}

// ExplicitName is ExplicitName for the table.
func (t *Table) ExplicitName() parser.ObjectName { return ExplicitName(t.Schema, t.Name) }

// ExplicitName is ExplicitName for the index.
func (idx *Index) ExplicitName() parser.ObjectName { return ExplicitName(idx.Schema, idx.Name) }

// TempVisibility reports whether schema is the session's temporary schema,
// and whether a temporary relation of the session hides the relation name of
// another schema.
func (c *InMemory) TempVisibility(schema, name string, dbOid ...uint32) (own, hidden bool) {
	if c.tempOwner == "" {
		return false, false
	}
	temp := TempNamespaceName(c.tempOwner)
	if schema == temp {
		return true, false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	ns := c.ns(resolveDBOid(dbOid))
	_, table := ns.tables[temp+"."+name]
	_, index := ns.indexes[temp+"."+name]
	return false, table || index
}
