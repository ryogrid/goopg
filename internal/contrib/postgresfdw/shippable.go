// Package postgresfdw is the planner-facing half of the built-in postgres_fdw:
// deciding which expressions a remote PostgreSQL server may evaluate and
// writing the SQL sent to it. It follows contrib/postgres_fdw function by
// function; expressions arrive as rexpr nodes (docs/design/postgres-fdw/07).
package postgresfdw

import (
	"slices"

	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// Catalog classes of objects an expression can refer to (pg_*_d.h).
const (
	TypeRelationID           = 1247
	ProcedureRelationID      = 1255
	OperatorRelationID       = 2617
	OperatorFamilyRelationID = 2753
	RelationRelationID       = 1259
	AuthIDRelationID         = 1260
	NamespaceRelationID      = 2615
	CollationRelationID      = 3456
	TSDictionaryRelationID   = 3600
	TSConfigRelationID       = 3602
)

// ServerInfo is what shippability needs to know about a foreign server.
type ServerInfo struct {
	// ShippableExtensions are the OIDs the `extensions` option names.
	ShippableExtensions []uint32
	// ExtensionOf is getExtensionOfObject: the extension an object belongs to,
	// 0 for none. Nil means that no object belongs to one.
	ExtensionOf func(classID, objectID uint32) uint32
}

// IsBuiltin is is_builtin: hand-assigned OIDs are the same on every server.
func IsBuiltin(oid uint32) bool { return oid < parsefunc.FirstGenbkiObjectID }

// IsShippable is is_shippable: built-in objects, and members of the extensions
// the server's owner declared to be the same on both sides. ShippableCacheHash
// has no counterpart; the membership lookup is a map access.
func (s *ServerInfo) IsShippable(oid, classID uint32) bool {
	if IsBuiltin(oid) {
		return true
	}
	if s == nil || len(s.ShippableExtensions) == 0 || s.ExtensionOf == nil {
		return false
	}
	ext := s.ExtensionOf(classID, oid)
	return ext != 0 && slices.Contains(s.ShippableExtensions, ext)
}
