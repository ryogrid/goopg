package catalog

import (
	"strconv"
	"strings"
)

// PostgreSQL stores the expressions of views, defaults and constraints as node
// trees that hold OIDs. goopg stores SQL. A name in it that was looked up at
// CREATE gets a schema that is no schema but holds the OID, so that neither
// search_path nor a rename changes what it means. The name behind it is that of
// the time of CREATE, by which the rest of the SQL refers to the object.

// storedMark cannot start the name of a schema that a client can write by
// accident; statements of users that do so are refused (checkSchemaRefs).
const storedMark = "\x01"

// StoredName is the schema that stands for the object oid.
func StoredName(oid uint32) string { return storedMark + strconv.FormatUint(uint64(oid), 10) }

// StoredNameWithColumns is StoredName for a relation whose alias list was not in
// the query: it has the names that the columns had at CREATE.
func StoredNameWithColumns(oid uint32) string { return StoredName(oid) + ownColumns }

const ownColumns = "*"

// IsStoredName reports whether schema has the form of a StoredName.
func IsStoredName(schema string) bool { return strings.HasPrefix(schema, storedMark) }

// HasOwnColumns recognizes a StoredNameWithColumns.
func HasOwnColumns(schema string) bool {
	return IsStoredName(schema) && strings.HasSuffix(schema, ownColumns)
}

// StoredOID is the object of a StoredName.
func StoredOID(schema string) (uint32, bool) {
	text, ok := strings.CutPrefix(schema, storedMark)
	if !ok {
		return 0, false
	}
	oid, err := strconv.ParseUint(strings.TrimSuffix(text, ownColumns), 10, 32)
	return uint32(oid), err == nil && oid != 0
}

// LaterColumn is the name under which a stored query has the column number n
// that its table got later: one that the query cannot mean. ref is the FROM item,
// so that NATURAL JOIN does not match two of them.
func LaterColumn(n, ref int) string {
	return storedMark + "c" + strconv.Itoa(n) + "." + strconv.Itoa(ref)
}

// IsLaterColumn reports a name made by LaterColumn.
func IsLaterColumn(name string) bool { return strings.HasPrefix(name, storedMark+"c") }
