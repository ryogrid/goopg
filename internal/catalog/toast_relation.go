package catalog

import (
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/access/transam/multixact"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage"
)

// toastTupleThreshold is TOAST_TUPLE_THRESHOLD (heaptoast.h).
const toastTupleThreshold = 2032

// fixedTypeSizes are the typlen of the types that are no varlena in PostgreSQL.
var fixedTypeSizes = map[string]int{
	"bool": 1, "boolean": 1, "int2": 2, "smallint": 2, "smallserial": 2, "serial2": 2,
	"int4": 4, "integer": 4, "int": 4, "serial": 4, "serial4": 4,
	"int8": 8, "bigint": 8, "bigserial": 8, "serial8": 8,
	"float4": 4, "real": 4, "float8": 8, "double precision": 8, "double": 8,
	"oid": 4, "regproc": 4, "regprocedure": 4, "regclass": 4, "regtype": 4, "regrole": 4,
	"regcollation": 4, "regnamespace": 4, "regoper": 4, "regoperator": 4, "regconfig": 4, "regdictionary": 4,
	"cid": 4, "xid": 4, "xid8": 8, "pg_lsn": 8, "tid": 6, "name": 64,
	"date": 4, "time": 8, "timetz": 12, "timestamp": 8, "timestamptz": 8, "interval": 16,
	"time without time zone": 8, "time with time zone": 12,
	"timestamp without time zone": 8, "timestamp with time zone": 8,
	"uuid": 16, "money": 8, "macaddr": 6, "macaddr8": 8, "aclitem": 16,
	"point": 16, "lseg": 32, "box": 32, "line": 24, "circle": 24,
}

// tableNeedsToastRelation is needs_toast_table (toasting.c): a column can be
// stored out of line and the longest row does not fit without that.
func tableNeedsToastRelation(t *Table) bool {
	size, unknown, toastable := 0, false, false
	for _, c := range t.Columns {
		if c.Dropped || c.GeneratedExpr != "" && c.GeneratedVirtual {
			continue
		}
		size = alignPhysical(size, PhysicalTypeAlignName(c.Type))
		n := fixedTypeSizes[c.Type.Name]
		if c.Type.Class == ClassEnum {
			n = 4
		}
		if c.Type.Name == "char" && len(c.Type.Args) == 0 {
			n = 1
		}
		if n == 0 || c.Type.IsArray {
			n = typeMaximumSize(c.Type)
			toastable = toastable || c.Storage != "plain" && c.Type.Name != "int2vector" && c.Type.Name != "oidvector"
		}
		if n < 0 {
			unknown = true
		} else {
			size += n
		}
	}
	if !toastable || unknown {
		return toastable
	}
	header := alignPhysical(23+(len(t.Columns)+7)/8, 8)
	return header+alignPhysical(size, 8) > toastTupleThreshold
}

// typeMaximumSize is type_maximum_size (format_type.c) for a varlena type: -1
// if there is no limit. A character takes up to 4 bytes, as in UTF8.
func typeMaximumSize(t Type) int {
	if t.IsArray || len(t.Args) == 0 {
		return -1
	}
	n := int(t.Args[0])
	switch t.Name {
	case "varchar", "character varying", "bpchar", "char", "character":
		return 4*n + 4
	case "bit", "varbit", "bit varying":
		return (n+7)/8 + 8
	case "numeric", "decimal":
		return 8 + (n+6)/4*2
	}
	return -1
}

// IsSyntheticToastOID reports whether oid is in the ranges of the numbers that
// TOAST relations and their indexes get from those of their tables.
func IsSyntheticToastOID(oid uint32) bool {
	return oid >= toastRelidOffset && oid < toastIndexOidOffset+(toastIndexOidOffset-toastRelidOffset)
}

// ToastCatalogRows are the rows that the system catalogs have of a TOAST
// relation and its index: their OIDs and what the rows say.
type ToastCatalogRows struct {
	RelOID, IndexOID uint32
	State            string
}

// ToastRelNames are the names of t's TOAST relation and of its index, without
// the schema.
func (c *InMemory) ToastRelNames(t *Table) (rel, index string) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	base := "pg_toast_" + strconv.Itoa(int(t.OID))
	return c.toastDisplayNameLocked(t.ToastOID(), base), c.toastDisplayNameLocked(t.ToastIndexOID(), base+"_index")
}

// ToastCols are the columns of every TOAST relation.
var ToastCols = []Column{
	{Name: "chunk_id", Type: Type{Name: "oid"}, Ordinal: 0},
	{Name: "chunk_seq", Type: Type{Name: "int4"}, Ordinal: 1},
	{Name: "chunk_data", Type: Type{Name: "bytea"}, Ordinal: 2, Storage: "plain"},
}

// ToastTable describes t's TOAST relation as a table.
func (c *InMemory) ToastTable(t *Table) *Table {
	name, _ := c.ToastRelNames(t)
	return ToastTableNamed(t, name)
}

// ToastTableNamed is ToastTable with the name known.
func ToastTableNamed(t *Table, name string) *Table {
	toast := &Table{
		OID: t.ToastOID(), RelFileNodeOID: t.ToastFileOID(), Schema: "pg_toast", Name: name, Columns: ToastCols,
		DBOid: t.DBOid, Owner: t.OwnerOID(), Tablespace: t.Tablespace,
		Temp: t.Temp, TempOwner: t.TempOwner, Unlogged: t.Unlogged,
		RelFrozenXID: t.Toast.RelFrozenXID, RelMinMXID: t.Toast.RelMinMXID, Stats: t.Toast.Stats,
	}
	if toast.RelFrozenXID == storage.InvalidTransactionID { // it began with the table
		toast.RelFrozenXID, toast.RelMinMXID = t.RelFrozenXID, t.RelMinMXID
	}
	if len(t.ToastReloptions) > 0 {
		ApplyTableReloptions(toast, "{"+strings.Join(t.ToastReloptions, ",")+"}")
	}
	return toast
}

// ToastState is what a VACUUM leaves in the pg_class row of a TOAST relation.
type ToastState struct {
	Stats        *TableStats
	RelFrozenXID storage.TransactionID
	RelMinMXID   multixact.MultiXactId
}

// SetToastState keeps the state of toast, which ToastTable has made for t.
func (c *InMemory) SetToastState(t, toast *Table) {
	c.mu.Lock()
	defer c.mu.Unlock()
	t.Toast = ToastState{Stats: toast.Stats, RelFrozenXID: toast.RelFrozenXID, RelMinMXID: toast.RelMinMXID}
}

// ToastIndexRelFileNode is the file of the index of the TOAST relation that
// the table with the file parent has.
func (c *InMemory) ToastIndexRelFileNode(parent storage.RelFileNode) (storage.RelFileNode, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	t, ok := c.tableByOID(c.RelidByRelfilenumber(parent), NamespaceDBOid(parent.DBOid))
	if !ok || !tableHasToastRelation(t) {
		return storage.RelFileNode{}, false
	}
	parent.RelOid, parent.Fork = t.ToastIndexFileOID(), storage.MainFork
	c.NoteRelfilenumber(parent.DBOid, parent.RelOid, t.ToastIndexOID())
	return parent, true
}

// LookupToastTable finds a TOAST relation by its name, which LookupTable does not:
// the catalog has it only as a part of its table.
func LookupToastTable(cat Catalog, name parser.ObjectName) (*Table, bool) {
	if name.Schema != "pg_toast" {
		return nil, false
	}
	db := uint32(0)
	for {
		switch c := cat.(type) {
		case *InMemory:
			oid, index, ok := c.LookupToastRel(name.Schema, name.Name, NamespaceDBOid(db))
			if !ok || index {
				return nil, false
			}
			t, ok := c.ToastParentTable(oid, NamespaceDBOid(db))
			if !ok {
				return nil, false
			}
			return c.ToastTable(t), true
		case *SearchPathCatalog:
			db = c.DBOid
		}
		u, ok := cat.(interface{ Unwrap() Catalog })
		if !ok {
			return nil, false
		}
		cat = u.Unwrap()
	}
}
