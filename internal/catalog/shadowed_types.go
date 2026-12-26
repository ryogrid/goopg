package catalog

import (
	"strings"

	"github.com/goopg/goopg/internal/parser/sqlkeywords"
)

// A type of the user can have the name of a built-in one. The name without a schema
// is the built-in type, as pg_catalog is searched first (namespace.c), and the
// type of the user is "schema.name" (sqlkeywords.QualifyTypeName).

// typeNameLocked splits the name of a type for the registries, which have names
// without a schema. ns is the schema that the type must be in, 0 for any. It is
// not ok if the name cannot mean a type of the user.
func (c *InMemory) typeNameLocked(name string, dbOid []uint32) (bare string, ns uint32, ok bool) {
	i := strings.LastIndexByte(name, '.')
	if i <= 0 {
		return name, 0, c.bareTypes || !sqlkeywords.IsBuiltinTypeName(name)
	}
	if !sqlkeywords.IsBuiltinTypeName(name[i+1:]) {
		return name, 0, true
	}
	ns, ok = c.schemaOIDLocked(name[:i], dbOid)
	return name[i+1:], ns, ok
}

// ByBareTypeName returns a handle on the same catalog that finds a type of the
// user by its name without the schema, also if a built-in type has it. It is for
// a caller that has the schema apart, such as DDL of the type itself.
func (c *InMemory) ByBareTypeName() *InMemory {
	if c.bareTypes {
		return c
	}
	v := c.session(c.tempOwner)
	v.bareTypes = true
	return v
}

// TypeReference is the name of a type of the user in the schema ns, as the rest of
// goopg uses it.
func (c *InMemory) TypeReference(ns uint32, name string) string {
	if !sqlkeywords.IsBuiltinTypeName(name) {
		return name
	}
	schema := c.SchemaNameForOID(ns)
	if schema == "" {
		schema = "public"
	}
	return schema + "." + name
}
