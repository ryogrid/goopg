package executor

import (
	"encoding/binary"
	"slices"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/nodes"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/partition"
	"github.com/goopg/goopg/internal/storage"
)

// pgPartitionedTableRelOID is pg_partitioned_table's OID (and its
// relfilenode in base/<db>/).
const pgPartitionedTableRelOID = 3350

func init() { catalog.PartitionedTableRow = partitionedTableText }

// PGPartitionedTableColumnsPG18 mirrors FormData_pg_partitioned_table
// (partrelid, partstrat, partnatts, partdefid, partattrs, partclass,
// partcollation, partexprs). Exported for the initdb heap reload.
func PGPartitionedTableColumnsPG18() []catalog.Column {
	return []catalog.Column{
		{Name: "partrelid", Type: catalog.Type{Name: "oid"}, Ordinal: 0},
		{Name: "partstrat", Type: catalog.Type{Name: "char"}, Ordinal: 1},
		{Name: "partnatts", Type: catalog.Type{Name: "int2"}, Ordinal: 2},
		{Name: "partdefid", Type: catalog.Type{Name: "oid"}, Ordinal: 3},
		{Name: "partattrs", Type: catalog.Type{Name: "int2vector"}, Ordinal: 4},
		{Name: "partclass", Type: catalog.Type{Name: "oidvector"}, Ordinal: 5},
		{Name: "partcollation", Type: catalog.Type{Name: "oidvector"}, Ordinal: 6},
		{Name: "partexprs", Type: catalog.Type{Name: "pg_node_tree"}, Ordinal: 7},
	}
}

// partitionedTableRow is a row of pg_partitioned_table (StorePartitionKey,
// heap.c).
type partitionedTableRow struct {
	strategy   string
	defid      uint32
	attnums    []int16
	class      []uint32
	collation  []uint32
	exprs      string // node list, or the text of PartitionKeyDef
	exprsIsSet bool
}

func partitionedTableRowOf(im *catalog.InMemory, tbl *catalog.Table) partitionedTableRow {
	n := max(len(tbl.PartitionKey), len(tbl.PartitionKeyExprs))
	r := partitionedTableRow{strategy: "r", attnums: make([]int16, n), class: make([]uint32, n), collation: make([]uint32, n)}
	method := uint32(403)
	switch strings.ToUpper(tbl.PartitionMethod) {
	case "LIST":
		r.strategy = "l"
	case "HASH":
		r.strategy, method = "h", 405
	}
	var exprs []parser.Expr
	for i := range r.attnums {
		if i < len(tbl.PartitionKeyExprs) && tbl.PartitionKeyExprs[i] != nil {
			exprs = append(exprs, tbl.PartitionKeyExprs[i])
			continue
		}
		for _, c := range tbl.Columns {
			if !c.Dropped && strings.EqualFold(c.Name, tbl.PartitionKey[i]) {
				r.attnums[i] = int16(c.Ordinal + 1)
				break
			}
		}
	}
	key, err := partition.ResolveKey(im, tbl, false)
	complete := err == nil
	if err == nil {
		for i := range key.Cols {
			t, err := partitionKeyTypeOf(im, tbl, key, i)
			if err != nil {
				complete = false
				continue
			}
			name := ""
			if i < len(tbl.PartitionKeyOpClasses) {
				name = tbl.PartitionKeyOpClasses[i]
			}
			r.collation[i] = t.collation
			if r.class[i] = partitionOpclassOID(im, name, method, t, key.Cols[i].Type.IsArray); r.class[i] == 0 {
				complete = false
			}
		}
	}
	for _, c := range im.PartitionChildren(tbl.OID, catalog.NamespaceDBOid(tbl.DBOid)) {
		if b := partition.OwnBound(c); b != nil && b.IsDefault {
			r.defid = c.OID
		}
	}
	if complete && len(exprs) == 0 {
		return r
	}
	// What cannot be written as nodes stays the text of the whole key, as it was
	// for every table before.
	r.exprsIsSet = true
	if complete {
		var ok bool
		if r.exprs, ok = nodes.EncodeKeyExprs(exprs, relationOfNodes(im, tbl), attributeNames(tbl)); ok {
			return r
		}
	}
	r.exprs = PartitionKeyDef(tbl)
	return r
}

// relationOfNodes is tbl for the writer of expression nodes, with the columns
// that it can write.
func relationOfNodes(im *catalog.InMemory, tbl *catalog.Table) *nodes.RelationInfo {
	rel := &nodes.RelationInfo{Relid: tbl.OID, Relname: tbl.Name, Relkind: 'r'}
	if tbl.PartitionMethod != "" {
		rel.Relkind = 'p'
	}
	for _, col := range tbl.Columns {
		if oid, typmod, coll, ok := viewColumnCanonicalType(im, tbl, col); ok && !col.Dropped && (coll == 0 || coll == nodes.DefaultCollationOid) {
			// The nodes of functions and operators get the default collation.
			rel.Columns = append(rel.Columns, nodes.ColumnInfo{Name: col.Name, Attno: int32(col.Ordinal + 1), TypeOID: oid, Typmod: typmod, Collation: coll})
		}
	}
	return rel
}

// attributeNames are tbl's column names by attribute number.
func attributeNames(tbl *catalog.Table) []string {
	names := make([]string, len(tbl.Columns))
	for _, c := range tbl.Columns {
		if c.Ordinal < len(names) {
			names[c.Ordinal] = c.Name
		}
	}
	return names
}

// writePartitionedTableRow journals partitioned tbl's pg_partitioned_table row.
func writePartitionedTableRow(ctx *Context, tbl *catalog.Table) error {
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok {
		return partition.KeyError(tbl)
	}
	r := partitionedTableRowOf(im, tbl)
	row := Row{
		NewIntDatum(int64(tbl.OID)),
		NewStringDatum(r.strategy),
		NewIntDatum(int64(len(r.attnums))),
		NewIntDatum(int64(r.defid)),
		NewBytesDatum(pgInt2VectorBytes(r.attnums)),
		NewBytesDatum(pgOIDVectorBytes(r.class)),
		NewBytesDatum(pgOIDVectorBytes(r.collation)),
		NullDatum,
	}
	if r.exprsIsSet {
		row[7] = NewStringDatum(r.exprs)
	}
	rel := storage.RelFileNode{DBOid: tableCatalogHeapDBOid(ctx), RelOid: pgPartitionedTableRelOID, Fork: storage.MainFork}
	_, err := writeHeapRowCanonical(ctx, rel, PGPartitionedTableColumnsPG18(), row)
	return err
}

func isDefaultPartition(tbl *catalog.Table) bool {
	b := partition.OwnBound(tbl)
	return b != nil && b.IsDefault
}

// updateDefaultPartition writes parent's row again after its default partition
// came or went (update_default_partition_oid, partition.c).
func updateDefaultPartition(ctx *Context, parent *catalog.Table) error {
	if !catalogHeapSyncAvailable(ctx) {
		return nil
	}
	if err := ctx.MaterializeWriterXID(); err != nil {
		return err
	}
	for _, db := range tableCatalogDBOids(ctx) {
		rel := storage.RelFileNode{DBOid: db, RelOid: pgPartitionedTableRelOID, Fork: storage.MainFork}
		stampCatalogRows(ctx, rel, ctx.Tx.XID, func(data []byte) bool {
			return len(data) >= 4 && binary.LittleEndian.Uint32(data) == parent.OID
		})
	}
	return writePartitionedTableRow(ctx, parent)
}

// partitionedTableText is the row SQL reads.
func partitionedTableText(im *catalog.InMemory, tbl *catalog.Table) []string {
	r := partitionedTableRowOf(im, tbl)
	ids := func(v []uint32) string {
		s := make([]string, len(v))
		for i, x := range v {
			s[i] = strconv.FormatUint(uint64(x), 10)
		}
		return strings.Join(s, " ")
	}
	atts := make([]string, len(r.attnums))
	for i, a := range r.attnums {
		atts[i] = strconv.Itoa(int(a))
	}
	exprs := catalog.VirtualNull
	if r.exprsIsSet {
		exprs = r.exprs
	}
	return []string{strconv.FormatUint(uint64(tbl.OID), 10), r.strategy, strconv.Itoa(len(r.attnums)),
		strconv.FormatUint(uint64(r.defid), 10), strings.Join(atts, " "), ids(r.class), ids(r.collation), exprs}
}

// partitionOpclass is an operator class of PostgreSQL a key can have.
type partitionOpclass struct {
	name        string
	btree, hash uint32
	types       []uint32 // whose default it is
}

// The types are those of pg_opclass.opcintype, with cidr and the reg types,
// which are binary coercible to them; polymorphic classes have none.
var partitionOpclasses = []partitionOpclass{
	{"array_ops", 10000, 10001, nil}, {"enum_ops", 10069, 10070, nil}, {"record_ops", 10034, 10035, nil},
	{"range_ops", 10076, 10077, nil}, {"multirange_ops", 10080, 10081, nil},
	{"bool_ops", 10003, 10048, []uint32{16}}, {"bytea_ops", 10006, 10049, []uint32{17}},
	{"char_ops", 10007, 10008, []uint32{18}}, {"name_ops", 10028, 10029, []uint32{19}},
	{"int8_ops", 3124, 10021, []uint32{20}}, {"int2_ops", 1979, 10019, []uint32{21}},
	{"int4_ops", 1978, 10020, []uint32{23}}, {"text_ops", 3126, 10037, []uint32{25, 1043}},
	{"oid_ops", 1981, 10031, []uint32{26, 24, 2202, 2203, 2204, 2205, 2206, 3734, 3769, 4089, 4096, 4191}},
	{"tid_ops", 10050, 10055, []uint32{27}}, {"xid_ops", 0, 10051, []uint32{28}}, {"cid_ops", 0, 10054, []uint32{29}},
	{"oidvector_ops", 10032, 10033, []uint32{30}}, {"float4_ops", 10012, 10013, []uint32{700}},
	{"float8_ops", 3123, 10014, []uint32{701}}, {"money_ops", 10047, 0, []uint32{790}},
	{"macaddr_ops", 10024, 10025, []uint32{829}}, {"macaddr8_ops", 10026, 10027, []uint32{774}},
	{"inet_ops", 10015, 10016, []uint32{869, 650}}, {"aclitem_ops", 0, 10059, []uint32{1033}},
	{"bpchar_ops", 10004, 10005, []uint32{1042}}, {"date_ops", 3122, 10011, []uint32{1082}},
	{"time_ops", 10038, 10039, []uint32{1083}}, {"timestamp_ops", 3128, 10046, []uint32{1114}},
	{"timestamptz_ops", 3127, 10040, []uint32{1184}}, {"interval_ops", 10022, 10023, []uint32{1186}},
	{"timetz_ops", 10041, 10042, []uint32{1266}}, {"bit_ops", 10002, 0, []uint32{1560}},
	{"varbit_ops", 10043, 0, []uint32{1562}}, {"numeric_ops", 3125, 10030, []uint32{1700}},
	{"uuid_ops", 10065, 10066, []uint32{2950}}, {"pg_lsn_ops", 10067, 10068, []uint32{3220}},
	{"tsvector_ops", 10071, 0, []uint32{3614}}, {"tsquery_ops", 10074, 0, []uint32{3615}},
	{"jsonb_ops", 10088, 10089, []uint32{3802}}, {"xid8_ops", 10053, 10052, []uint32{5069}},
	{"cidr_ops", 10009, 10010, nil}, {"varchar_ops", 10044, 10045, nil},
	{"text_pattern_ops", 4217, 10056, nil}, {"varchar_pattern_ops", 4218, 10057, nil}, {"bpchar_pattern_ops", 4219, 10058, nil},
	{"record_image_ops", 10036, 0, nil},
}

func (o *partitionOpclass) oid(method uint32) uint32 {
	if method == 405 {
		return o.hash
	}
	return o.btree
}

// partitionOpclassOID is ComputePartitionAttrs' choice of the operator class
// for a key column, 0 when goopg does not know it.
func partitionOpclassOID(im *catalog.InMemory, name string, method uint32, t partitionKeyType, array bool) uint32 {
	if i := strings.LastIndexByte(name, '.'); i >= 0 {
		name = name[i+1:]
	}
	if name != "" {
		for _, c := range im.ListUserOperatorClasses() {
			if c.Method == method && c.Name == name {
				return c.OID
			}
		}
	}
	typ := t.oid
	if t.opcintype != 0 {
		typ = t.opcintype
	}
	if name == "" {
		if _, ok := im.LookupEnumByOID(typ); ok {
			name = "enum_ops"
		} else if _, ok := im.LookupRangeTypeByOID(typ); ok || slices.Contains([]uint32{3904, 3906, 3908, 3910, 3912, 3926}, typ) {
			name = "range_ops"
		}
		switch {
		case array:
			name = "array_ops"
		case t.composite:
			name = "record_ops"
		}
	}
	for i := range partitionOpclasses {
		if c := &partitionOpclasses[i]; c.name == name || name == "" && slices.Contains(c.types, typ) {
			return c.oid(method)
		}
	}
	return 0
}

// partitionOpclassName is the name a key has for an operator class: empty for
// the default one of its type.
func partitionOpclassName(im *catalog.InMemory, oid, method uint32, t partitionKeyType, array bool) string {
	if oid == 0 || oid == partitionOpclassOID(im, "", method, t, array) {
		return ""
	}
	for _, c := range im.ListUserOperatorClasses() {
		if c.OID == oid {
			return c.Name
		}
	}
	for i := range partitionOpclasses {
		if partitionOpclasses[i].oid(method) == oid {
			return partitionOpclasses[i].name
		}
	}
	return ""
}

// partitionOpclassAccepts reports whether an operator class exists and takes a
// key column of a type (ResolveOpClass, IsBinaryCoercible).
func partitionOpclassAccepts(im *catalog.InMemory, name string, method uint32, t partitionKeyType, array bool) (known, accepts bool) {
	typ := t.oid
	if t.opcintype != 0 {
		typ = t.opcintype
	}
	for _, c := range im.ListUserOperatorClasses() {
		if c.Method == method && c.Name == name {
			return true, c.InTypeOID == typ || c.InTypeOID == t.oid
		}
	}
	for i := range partitionOpclasses {
		c := &partitionOpclasses[i]
		if c.name != name || c.oid(method) == 0 {
			continue
		}
		types := c.types
		switch name {
		case "varchar_ops", "text_pattern_ops", "varchar_pattern_ops":
			types = []uint32{catalog.OIDText}
		case "bpchar_pattern_ops":
			types = []uint32{1042}
		case "cidr_ops":
			types = []uint32{869}
		}
		if types != nil && !array {
			return true, slices.Contains(types, typ)
		}
		return true, c.oid(method) == partitionOpclassOID(im, "", method, t, array)
	}
	return false, false
}
