package executor

// PG18-canonical pg_class / pg_attribute row builders for user CREATE TABLE
// (M0106-0010 batched-36 loop 8 / batched-37).
//
// The historical helpers `catalog.PGClassColumns` / `catalog.PGAttributeColumns`
// emit a goopg-native 8-column pg_class row and 6-column pg_attribute row in
// goopg-specific ordering. A PostgreSQL 18 standby attaching to a goopg
// basebackup deforms the on-disk pg_class heap with PG18's 34-column tupdesc
// and reads garbage for `relname`, `relkind`, `relfilenode`, ... — the
// `relation "public.bench_log" does not exist` failure observed at the end of
// M0106-0010 batched-36 loop 7. These builders emit the same physical row
// layout that `internal/initdb/initdb.go::pgClassRow` / `pgAttributeRow` use
// for nailed system catalogs, so an attaching PG standby reads the row with
// the canonical PG18 tupdesc and locates the user table correctly.

import (
	"encoding/binary"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// PGClassColumnsPG18 exports pgClassColumnsPG18 for initdb's
// loadUserTablesFromHeap, which needs the full 34-column schema to decode a
// pg_class physical row's varlena columns (e.g. reloptions) via
// DecodeRowIntoMctxPGTuple — the hand-written DecodePGClassPhysicalRow in
// package catalog only covers the fixed-offset prefix. M0119-0004.
func PGClassColumnsPG18() []catalog.Column { return pgClassColumnsPG18() }

// pgClassColumnsPG18 mirrors initdb.pgClassColDefs — the canonical PG18
// pg_class row layout (34 columns, matching the Form_pg_class struct in
// postgres/src/include/catalog/pg_class.h).
func pgClassColumnsPG18() []catalog.Column {
	return []catalog.Column{
		{Name: "oid", Type: catalog.Type{Name: "oid"}},
		{Name: "relname", Type: catalog.Type{Name: "name"}},
		{Name: "relnamespace", Type: catalog.Type{Name: "oid"}},
		{Name: "reltype", Type: catalog.Type{Name: "oid"}},
		{Name: "reloftype", Type: catalog.Type{Name: "oid"}},
		{Name: "relowner", Type: catalog.Type{Name: "oid"}},
		{Name: "relam", Type: catalog.Type{Name: "oid"}},
		{Name: "relfilenode", Type: catalog.Type{Name: "oid"}},
		{Name: "reltablespace", Type: catalog.Type{Name: "oid"}},
		{Name: "relpages", Type: catalog.Type{Name: "int4"}},
		{Name: "reltuples", Type: catalog.Type{Name: "float4"}},
		{Name: "relallvisible", Type: catalog.Type{Name: "int4"}},
		{Name: "relallfrozen", Type: catalog.Type{Name: "int4"}},
		{Name: "reltoastrelid", Type: catalog.Type{Name: "oid"}},
		{Name: "relhasindex", Type: catalog.Type{Name: "bool"}},
		{Name: "relisshared", Type: catalog.Type{Name: "bool"}},
		{Name: "relpersistence", Type: catalog.Type{Name: "char"}},
		{Name: "relkind", Type: catalog.Type{Name: "char"}},
		{Name: "relnatts", Type: catalog.Type{Name: "int2"}},
		{Name: "relchecks", Type: catalog.Type{Name: "int2"}},
		{Name: "relhasrules", Type: catalog.Type{Name: "bool"}},
		{Name: "relhastriggers", Type: catalog.Type{Name: "bool"}},
		{Name: "relhassubclass", Type: catalog.Type{Name: "bool"}},
		{Name: "relrowsecurity", Type: catalog.Type{Name: "bool"}},
		{Name: "relforcerowsecurity", Type: catalog.Type{Name: "bool"}},
		{Name: "relispopulated", Type: catalog.Type{Name: "bool"}},
		{Name: "relreplident", Type: catalog.Type{Name: "char"}},
		{Name: "relispartition", Type: catalog.Type{Name: "bool"}},
		{Name: "relrewrite", Type: catalog.Type{Name: "oid"}},
		{Name: "relfrozenxid", Type: catalog.Type{Name: "xid"}},
		{Name: "relminmxid", Type: catalog.Type{Name: "xid"}},
		{Name: "relacl", Type: catalog.Type{Name: "aclitem[]"}},
		{Name: "reloptions", Type: catalog.Type{Name: "text[]"}},
		{Name: "relpartbound", Type: catalog.Type{Name: "pg_node_tree"}},
	}
}

// pgAttributeColumnsPG18 mirrors initdb.pgAttrColDefs — the goopg pg_attribute
// row layout (25 columns), in PG18-canonical order since M0131-S14.1 —
// attstattarget at #21, between attcollation and attacl. See
// catalog.PGAttributeColumns for why that position is not cosmetic.
// PGAttributeColumnsPG18 is exported for the initdb reload.
func PGAttributeColumnsPG18() []catalog.Column { return pgAttributeColumnsPG18() }

func pgAttributeColumnsPG18() []catalog.Column {
	return []catalog.Column{
		{Name: "attrelid", Type: catalog.Type{Name: "oid"}},
		{Name: "attname", Type: catalog.Type{Name: "name"}},
		{Name: "atttypid", Type: catalog.Type{Name: "oid"}},
		{Name: "attlen", Type: catalog.Type{Name: "int2"}},
		{Name: "attnum", Type: catalog.Type{Name: "int2"}},
		{Name: "atttypmod", Type: catalog.Type{Name: "int4"}},
		{Name: "attndims", Type: catalog.Type{Name: "int2"}},
		{Name: "attbyval", Type: catalog.Type{Name: "bool"}},
		{Name: "attalign", Type: catalog.Type{Name: "char"}},
		{Name: "attstorage", Type: catalog.Type{Name: "char"}},
		{Name: "attcompression", Type: catalog.Type{Name: "char"}},
		{Name: "attnotnull", Type: catalog.Type{Name: "bool"}},
		{Name: "atthasdef", Type: catalog.Type{Name: "bool"}},
		{Name: "atthasmissing", Type: catalog.Type{Name: "bool"}},
		{Name: "attidentity", Type: catalog.Type{Name: "char"}},
		{Name: "attgenerated", Type: catalog.Type{Name: "char"}},
		{Name: "attisdropped", Type: catalog.Type{Name: "bool"}},
		{Name: "attislocal", Type: catalog.Type{Name: "bool"}},
		{Name: "attinhcount", Type: catalog.Type{Name: "int2"}},
		{Name: "attcollation", Type: catalog.Type{Name: "oid"}},
		{Name: "attstattarget", Type: catalog.Type{Name: "int2"}},
		{Name: "attacl", Type: catalog.Type{Name: "aclitem[]"}},
		{Name: "attoptions", Type: catalog.Type{Name: "text[]"}},
		{Name: "attfdwoptions", Type: catalog.Type{Name: "text[]"}},
		// attmissingval is `anyarray` (OID 2277), NOT text: PG stores the
		// fast-default value as a one-element ArrayType built by
		// StoreAttrMissingVal (postgres/src/backend/catalog/heap.c:2030) and
		// reads it back with deconstruct_array, so a text varlena here would
		// be dereferenced as ArrayType*. anyarray also carries typalign='d'
		// (postgres/src/include/catalog/pg_type.dat:573), which is why
		// physicalPGTypeAlign pads it to 8 rather than 4. M0131-S14.2.
		{Name: "attmissingval", Type: catalog.Type{Name: "anyarray"}},
	}
}

// userTypeAttrs captures the four pg_type-derived properties needed to write
// a PG18-canonical pg_attribute row: typlen (attlen), typbyval (attbyval),
// typalign (attalign), typstorage (attstorage).
type userTypeAttrs struct {
	TypLen       int16 // -1 == variable-length
	TypByVal     bool
	TypAlign     byte // 'c' | 's' | 'i' | 'd'
	TypStorage   byte // 'p' | 'e' | 'x' | 'm'
	TypCollation uint32
}

// userTypeAttrsForOID returns the PG18 pg_type attributes for the OIDs that
// user CREATE TABLE can produce. Values match
// postgres/src/include/catalog/pg_type.dat. Unknown OIDs default to a varlena
// text-shaped descriptor so PG can still parse the tuple, even if it has the
// wrong type — preferable to a 4-byte by-val descriptor that would dereference
// inline bytes as a pointer.
func userTypeAttrsForOID(oid uint32) userTypeAttrs {
	// Built-in ranges, multiranges and their arrays: varlena, extended,
	// non-collatable, aligned to the subtype (pg_type.dat). M0149-0099.
	if align, ok := catalog.BuiltinRangeTypeAlign(oid); ok {
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: align, TypStorage: 'x'}
	}
	switch oid {
	case catalog.OIDBool: // 16
		return userTypeAttrs{TypLen: 1, TypByVal: true, TypAlign: 'c', TypStorage: 'p'}
	case catalog.OIDBytea: // 17
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'i', TypStorage: 'x'}
	case 18: // "char"
		return userTypeAttrs{TypLen: 1, TypByVal: true, TypAlign: 'c', TypStorage: 'p'}
	case 19: // name -- pg_type.dat: typcollation => 'C' (C_COLLATION_OID = 950)
		return userTypeAttrs{TypLen: 64, TypByVal: false, TypAlign: 'c', TypStorage: 'p', TypCollation: cCollationOID}
	case catalog.OIDInt8: // 20
		return userTypeAttrs{TypLen: 8, TypByVal: true, TypAlign: 'd', TypStorage: 'p'}
	case catalog.OIDInt2: // 21
		return userTypeAttrs{TypLen: 2, TypByVal: true, TypAlign: 's', TypStorage: 'p'}
	case catalog.OIDInt4: // 23
		return userTypeAttrs{TypLen: 4, TypByVal: true, TypAlign: 'i', TypStorage: 'p'}
	case catalog.OIDText: // 25 -- pg_type.dat: typcollation => 'default'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'i', TypStorage: 'x', TypCollation: defaultCollationOID}
	case catalog.OIDOID: // 26
		return userTypeAttrs{TypLen: 4, TypByVal: true, TypAlign: 'i', TypStorage: 'p'}
	case catalog.OIDFloat4: // 700
		return userTypeAttrs{TypLen: 4, TypByVal: true, TypAlign: 'i', TypStorage: 'p'}
	case catalog.OIDFloat8: // 701
		return userTypeAttrs{TypLen: 8, TypByVal: true, TypAlign: 'd', TypStorage: 'p'}
	case catalog.OIDBpChar: // 1042 -- pg_type.dat: typcollation => 'default'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'i', TypStorage: 'x', TypCollation: defaultCollationOID}
	case catalog.OIDVarChar: // 1043 -- pg_type.dat: typcollation => 'default'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'i', TypStorage: 'x', TypCollation: defaultCollationOID}
	case catalog.OIDDate: // 1082
		return userTypeAttrs{TypLen: 4, TypByVal: true, TypAlign: 'i', TypStorage: 'p'}
	case catalog.OIDTime: // 1083
		return userTypeAttrs{TypLen: 8, TypByVal: true, TypAlign: 'd', TypStorage: 'p'}
	case catalog.OIDTimeTZ: // 1266 timetz -- pg_type.dat: typlen 12, typbyval f, typalign 'd', typstorage 'p'
		return userTypeAttrs{TypLen: 12, TypByVal: false, TypAlign: 'd', TypStorage: 'p'}
	case catalog.OIDTimestamp: // 1114
		return userTypeAttrs{TypLen: 8, TypByVal: true, TypAlign: 'd', TypStorage: 'p'}
	case catalog.OIDTimestampTZ: // 1184
		return userTypeAttrs{TypLen: 8, TypByVal: true, TypAlign: 'd', TypStorage: 'p'}
	case catalog.OIDNumeric: // 1700
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'i', TypStorage: 'm'}
	case catalog.OIDUUID: // 2950 -- pg_type.dat: typlen 16, typbyval f, typalign 'c', typstorage 'p'
		return userTypeAttrs{TypLen: 16, TypByVal: false, TypAlign: 'c', TypStorage: 'p'}
	case catalog.OIDJSON: // 114 json -- pg_type.dat: typlen -1, typbyval f, typalign 'i', typstorage 'x'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'i', TypStorage: 'x'}
	case catalog.OIDJsonb: // 3802 jsonb -- pg_type.dat: typlen -1, typbyval f, typalign 'i', typstorage 'x'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'i', TypStorage: 'x'}
	case catalog.OIDJsonpath: // 4072 jsonpath -- pg_type.dat: typlen -1, typbyval f, typalign 'i', typstorage 'x'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'i', TypStorage: 'x'}
	case catalog.OIDRefcursor: // 1790 refcursor -- pg_type.dat: typlen -1, typbyval f, typalign 'i', typstorage 'x'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'i', TypStorage: 'x'}
	case catalog.OIDInterval: // 1186 interval -- pg_type.dat: typlen 16, typbyval f, typalign 'd', typstorage 'p'
		return userTypeAttrs{TypLen: 16, TypByVal: false, TypAlign: 'd', TypStorage: 'p'}
	case catalog.OIDInet: // 869 inet -- pg_type.dat: typlen -1, typbyval f, typalign 'i', typstorage 'm'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'i', TypStorage: 'm'}
	case catalog.OIDCidr: // 650 cidr -- pg_type.dat: typlen -1, typbyval f, typalign 'i', typstorage 'm'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'i', TypStorage: 'm'}
	case catalog.OIDMacaddr: // 829 macaddr -- pg_type.dat: typlen 6, typbyval f, typalign 'i', typstorage 'p'
		return userTypeAttrs{TypLen: 6, TypByVal: false, TypAlign: 'i', TypStorage: 'p'}
	case catalog.OIDMacaddr8: // 774 macaddr8 -- pg_type.dat: typlen 8, typbyval f, typalign 'i', typstorage 'p'
		return userTypeAttrs{TypLen: 8, TypByVal: false, TypAlign: 'i', TypStorage: 'p'}
	case catalog.OIDPoint: // 600 point -- pg_type.dat: typlen 16, typbyval f, typalign 'd', typstorage 'p'
		return userTypeAttrs{TypLen: 16, TypByVal: false, TypAlign: 'd', TypStorage: 'p'}
	case catalog.OIDLseg: // 601 lseg -- pg_type.dat: typlen 32, typbyval f, typalign 'd', typstorage 'p'
		return userTypeAttrs{TypLen: 32, TypByVal: false, TypAlign: 'd', TypStorage: 'p'}
	case catalog.OIDPath: // 602 path -- pg_type.dat: typlen -1, typbyval f, typalign 'd', typstorage 'x'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'd', TypStorage: 'x'}
	case catalog.OIDBox: // 603 box -- pg_type.dat: typlen 32, typbyval f, typalign 'd', typstorage 'p'
		return userTypeAttrs{TypLen: 32, TypByVal: false, TypAlign: 'd', TypStorage: 'p'}
	case catalog.OIDPolygon: // 604 polygon -- pg_type.dat: typlen -1, typbyval f, typalign 'd', typstorage 'x'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'd', TypStorage: 'x'}
	case catalog.OIDLine: // 628 line -- pg_type.dat: typlen 24, typbyval f, typalign 'd', typstorage 'p'
		return userTypeAttrs{TypLen: 24, TypByVal: false, TypAlign: 'd', TypStorage: 'p'}
	case catalog.OIDCircle: // 718 circle -- pg_type.dat: typlen 24, typbyval f, typalign 'd', typstorage 'p'
		return userTypeAttrs{TypLen: 24, TypByVal: false, TypAlign: 'd', TypStorage: 'p'}
	case catalog.OIDTsvector: // 3614 tsvector -- pg_type.dat: typlen -1, typbyval f, typalign 'i', typstorage 'x'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'i', TypStorage: 'x'}
	case catalog.OIDTsquery: // 3615 tsquery -- pg_type.dat: typlen -1, typbyval f, typalign 'i', typstorage 'p'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'i', TypStorage: 'p'}
	case catalog.OIDXML: // 142 xml -- pg_type.dat: typlen -1, typbyval f, typalign 'i', typstorage 'x'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'i', TypStorage: 'x'}
	case catalog.OIDMoney: // 790 money -- pg_type.dat: typlen 8, typbyval t, typalign 'd', typstorage 'p'
		return userTypeAttrs{TypLen: 8, TypByVal: true, TypAlign: 'd', TypStorage: 'p'}
	case catalog.OIDBit: // 1560 bit -- pg_type.dat: typlen -1, typbyval f, typalign 'i', typstorage 'x'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'i', TypStorage: 'x'}
	case catalog.OIDVarbit: // 1562 varbit -- pg_type.dat: typlen -1, typbyval f, typalign 'i', typstorage 'x'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'i', TypStorage: 'x'}
	case catalog.OIDPgLsn: // 3220 pg_lsn -- pg_type.dat: typlen 8, typbyval t, typalign 'd', typstorage 'p'
		return userTypeAttrs{TypLen: 8, TypByVal: true, TypAlign: 'd', TypStorage: 'p'}
	case catalog.OIDTxidSnapshot: // 2970 txid_snapshot -- pg_type.dat: typlen -1, typbyval f, typalign 'd', typstorage 'x'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'd', TypStorage: 'x'}
	case catalog.OIDPgSnapshot: // 5038 pg_snapshot -- pg_type.dat: typlen -1, typbyval f, typalign 'd', typstorage 'x'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'd', TypStorage: 'x'}
	case catalog.OIDXid8: // 5069 xid8 -- pg_type.dat: typlen 8, typbyval t, typalign 'd', typstorage 'p'
		return userTypeAttrs{TypLen: 8, TypByVal: true, TypAlign: 'd', TypStorage: 'p'}
	case catalog.OIDTid: // 27 tid -- pg_type.dat: typlen 6, typbyval f, typalign 's', typstorage 'p'
		return userTypeAttrs{TypLen: 6, TypByVal: false, TypAlign: 's', TypStorage: 'p'}
	case catalog.OIDXid: // 28 xid -- pg_type.dat: typlen 4, typbyval t, typalign 'i', typstorage 'p'
		return userTypeAttrs{TypLen: 4, TypByVal: true, TypAlign: 'i', TypStorage: 'p'}
	case catalog.OIDCid: // 29 cid -- pg_type.dat: typlen 4, typbyval t, typalign 'i', typstorage 'p'
		return userTypeAttrs{TypLen: 4, TypByVal: true, TypAlign: 'i', TypStorage: 'p'}
	// DU-002 slice 80: the OID-reference ("reg*") family. All share oid's shape:
	// pg_type.dat typlen 4, typbyval t, typalign 'i', typstorage 'p'.
	case catalog.OIDRegproc, // 24
		catalog.OIDRegprocedure,  // 2202
		catalog.OIDRegoper,       // 2203
		catalog.OIDRegoperator,   // 2204
		catalog.OIDRegclass,      // 2205
		catalog.OIDRegtype,       // 2206
		catalog.OIDRegconfig,     // 3734
		catalog.OIDRegdictionary, // 3769
		catalog.OIDRegnamespace,  // 4089
		catalog.OIDRegrole,       // 4096
		catalog.OIDRegcollation:  // 4191
		return userTypeAttrs{TypLen: 4, TypByVal: true, TypAlign: 'i', TypStorage: 'p'}
	// DU-002 slice 81: int2vector/oidvector -- pg_type.dat: typlen -1, typbyval f,
	// typalign 'i', typstorage 'p' (plain varlena, no compression/TOAST).
	case catalog.OIDInt2vector, // 22
		catalog.OIDOidvector: // 30
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'i', TypStorage: 'p'}
	case catalog.OIDAclitem: // 1033 aclitem -- pg_type.dat: typlen 16, typbyval f, typalign 'd', typstorage 'p'
		return userTypeAttrs{TypLen: 16, TypByVal: false, TypAlign: 'd', TypStorage: 'p'}
	case catalog.OIDArrayBool: // 1000 _bool -- pg_type.dat: typalign 'i', typstorage 'x'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'i', TypStorage: 'x'}
	case catalog.OIDArrayBytea: // 1001 _bytea -- element bytea typalign 'i', typstorage 'x'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'i', TypStorage: 'x'}
	case catalog.OIDArrayInt2: // 1005 _int2 -- pg_type.dat: typalign 'i', typstorage 'x'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'i', TypStorage: 'x'}
	case catalog.OIDArrayInt4: // 1007 _int4
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'i', TypStorage: 'x'}
	case catalog.OIDArrayText: // 1009 _text -- element collation defaults like text
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'i', TypStorage: 'x', TypCollation: defaultCollationOID}
	case catalog.OIDArrayInt8: // 1016 _int8 -- typalign 'd'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'd', TypStorage: 'x'}
	case catalog.OIDArrayNumeric: // 1231 _numeric -- element typalign 'i', typstorage 'x'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'i', TypStorage: 'x'}
	case catalog.OIDArrayFloat8: // 1022 _float8 -- element float8 typalign 'd'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'd', TypStorage: 'x'}
	case catalog.OIDArrayDate: // 1182 _date -- element date typalign 'i'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'i', TypStorage: 'x'}
	case catalog.OIDArrayTimestamp: // 1115 _timestamp -- element timestamp typalign 'd'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'd', TypStorage: 'x'}
	case catalog.OIDArrayFloat4: // 1021 _float4 -- element float4 typalign 'i'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'i', TypStorage: 'x'}
	case catalog.OIDArrayTime: // 1183 _time -- element time typalign 'd'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'd', TypStorage: 'x'}
	case catalog.OIDArrayTimeTZ: // 1270 _timetz -- element timetz typalign 'd'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'd', TypStorage: 'x'}
	case catalog.OIDArrayTimestampTZ: // 1185 _timestamptz -- element timestamptz typalign 'd'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'd', TypStorage: 'x'}
	case catalog.OIDArrayUUID: // 2951 _uuid -- element uuid typalign 'c' -> array 'i'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'i', TypStorage: 'x'}
	case catalog.OIDArrayVarChar: // 1015 _varchar -- element varchar collation defaults
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'i', TypStorage: 'x', TypCollation: defaultCollationOID}
	case catalog.OIDArrayBpChar: // 1014 _bpchar -- element bpchar collation defaults
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'i', TypStorage: 'x', TypCollation: defaultCollationOID}
	case catalog.OIDArrayChar: // 1002 _char -- element "char" typcollation 0 (no collation)
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'i', TypStorage: 'x'}
	case catalog.OIDArrayOID: // 1028 _oid -- element oid typalign 'i', no collation
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'i', TypStorage: 'x'}
	case catalog.OIDArrayJSON: // 199 _json -- element json typalign 'i', typstorage 'x'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'i', TypStorage: 'x'}
	case catalog.OIDArrayJsonb: // 3807 _jsonb -- element jsonb typalign 'i', typstorage 'x'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'i', TypStorage: 'x'}
	case catalog.OIDArrayJsonpath: // 4073 _jsonpath -- element jsonpath typalign 'i', typstorage 'x'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'i', TypStorage: 'x'}
	case catalog.OIDArrayRefcursor: // 2201 _refcursor -- element refcursor typalign 'i', typstorage 'x'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'i', TypStorage: 'x'}
	case catalog.OIDArrayInterval: // 1187 _interval -- element interval typalign 'd', typstorage 'x'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'd', TypStorage: 'x'}
	case catalog.OIDArrayInet: // 1041 _inet -- element inet typalign 'i', typstorage 'x'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'i', TypStorage: 'x'}
	case catalog.OIDArrayCidr: // 651 _cidr -- element cidr typalign 'i', typstorage 'x'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'i', TypStorage: 'x'}
	case catalog.OIDArrayMacaddr: // 1040 _macaddr -- element macaddr typalign 'i', typstorage 'x'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'i', TypStorage: 'x'}
	case catalog.OIDArrayMacaddr8: // 775 _macaddr8 -- element macaddr8 typalign 'i', typstorage 'x'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'i', TypStorage: 'x'}
	case catalog.OIDArrayPoint: // 1017 _point -- element point typalign 'd', typstorage 'x'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'd', TypStorage: 'x'}
	case catalog.OIDArrayLseg: // 1018 _lseg -- element lseg typalign 'd', typstorage 'x'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'd', TypStorage: 'x'}
	case catalog.OIDArrayPath: // 1019 _path -- element path typalign 'd', typstorage 'x'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'd', TypStorage: 'x'}
	case catalog.OIDArrayBox: // 1020 _box -- element box typalign 'd', typstorage 'x' (typdelim ';')
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'd', TypStorage: 'x'}
	case catalog.OIDArrayPolygon: // 1027 _polygon -- element polygon typalign 'd', typstorage 'x'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'd', TypStorage: 'x'}
	case catalog.OIDArrayLine: // 629 _line -- element line typalign 'd', typstorage 'x'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'd', TypStorage: 'x'}
	case catalog.OIDArrayCircle: // 719 _circle -- element circle typalign 'd', typstorage 'x'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'd', TypStorage: 'x'}
	case catalog.OIDArrayTsvector: // 3643 _tsvector -- element tsvector typalign 'i', typstorage 'x'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'i', TypStorage: 'x'}
	case catalog.OIDArrayTsquery: // 3645 _tsquery -- element tsquery typalign 'i', typstorage 'x'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'i', TypStorage: 'x'}
	case catalog.OIDArrayXML: // 143 _xml -- element xml typalign 'i', typstorage 'x'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'i', TypStorage: 'x'}
	case catalog.OIDArrayMoney: // 791 _money -- element money typalign 'd', typstorage 'x'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'd', TypStorage: 'x'}
	case catalog.OIDArrayBit: // 1561 _bit -- element bit typalign 'i', typstorage 'x'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'i', TypStorage: 'x'}
	case catalog.OIDArrayVarbit: // 1563 _varbit -- element varbit typalign 'i', typstorage 'x'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'i', TypStorage: 'x'}
	case catalog.OIDArrayPgLsn: // 3221 _pg_lsn -- element pg_lsn typalign 'd', typstorage 'x'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'd', TypStorage: 'x'}
	case catalog.OIDArrayTxidSnapshot: // 2949 _txid_snapshot -- element txid_snapshot typalign 'd', typstorage 'x'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'd', TypStorage: 'x'}
	case catalog.OIDArrayPgSnapshot: // 5039 _pg_snapshot -- element pg_snapshot typalign 'd', typstorage 'x'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'd', TypStorage: 'x'}
	case catalog.OIDArrayXid8: // 271 _xid8 -- element xid8 typalign 'd', typstorage 'x'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'd', TypStorage: 'x'}
	case catalog.OIDArrayTid: // 1010 _tid -- element tid typalign 's' -> array 'i', typstorage 'x'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'i', TypStorage: 'x'}
	case catalog.OIDArrayXid: // 1011 _xid -- element xid typalign 'i', typstorage 'x'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'i', TypStorage: 'x'}
	case catalog.OIDArrayCid: // 1012 _cid -- element cid typalign 'i', typstorage 'x'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'i', TypStorage: 'x'}
	// DU-002 slice 80: the OID-reference ("reg*") array types. Each element is a
	// 4-byte oid alias (typalign 'i'); the array is varlena typstorage 'x'.
	case catalog.OIDArrayRegproc, // 1008 _regproc
		catalog.OIDArrayRegprocedure,  // 2207 _regprocedure
		catalog.OIDArrayRegoper,       // 2208 _regoper
		catalog.OIDArrayRegoperator,   // 2209 _regoperator
		catalog.OIDArrayRegclass,      // 2210 _regclass
		catalog.OIDArrayRegtype,       // 2211 _regtype
		catalog.OIDArrayRegconfig,     // 3735 _regconfig
		catalog.OIDArrayRegdictionary, // 3770 _regdictionary
		catalog.OIDArrayRegnamespace,  // 4090 _regnamespace
		catalog.OIDArrayRegrole,       // 4097 _regrole
		catalog.OIDArrayRegcollation:  // 4192 _regcollation
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'i', TypStorage: 'x'}
	// DU-002 slice 81: _int2vector (1006) / _oidvector (1013) -- element typalign
	// 'i'; the array is varlena typstorage 'x'.
	case catalog.OIDArrayInt2vector, // 1006 _int2vector
		catalog.OIDArrayOidvector: // 1013 _oidvector
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'i', TypStorage: 'x'}
	case catalog.OIDArrayName: // 1003 _name -- element name typcollation 'C'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'i', TypStorage: 'x', TypCollation: cCollationOID}
	case catalog.OIDArrayAclitem: // 1034 _aclitem -- pg_type.dat: typalign 'd', typstorage 'x'
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'd', TypStorage: 'x'}
	}
	return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'i', TypStorage: 'x'}
}

const (
	// bootstrapSuperuserOID is the OID assigned to the bootstrap superuser
	// at initdb time — see postgres/src/include/access/transam.h:200
	// (BOOTSTRAP_SUPERUSERID). All system catalogs and (until ALTER OWNER
	// support lands) user tables list this as their relowner.
	bootstrapSuperuserOID int64 = 10

	// pgBTreeAccessMethodOID is pg_am.oid for the btree index AM.
	pgBTreeAccessMethodOID int64 = 403

	// minFrozenXID matches initdb's bootstrap value for relfrozenxid /
	// relminmxid on freshly created relations (transam.h FirstNormalTransactionId).
	minFrozenXID  int64 = 3
	minFrozenMXID int64 = 1

	// defaultCollationOID matches PG18's pg_collation_d.h::DEFAULT_COLLATION_OID
	// (100). Used for text/varchar/bpchar pg_attribute.attcollation so a
	// PG-side standby can resolve the default collation when planning
	// expressions like `WHERE textcol = 'literal'`.
	defaultCollationOID uint32 = 100
	// cCollationOID matches PG18's pg_collation_d.h::C_COLLATION_OID (950).
	// Used for the `name` type whose pg_type.dat entry pins
	// `typcollation => 'C'`.
	cCollationOID uint32 = 950
)

// IndexKeyColumnCollationOID returns the collation OID a key column of an index
// carries with no explicit `COLLATE` clause on the index itself — i.e. the heap
// column's own `pg_attribute.attcollation`: its per-column `COLLATE <name>` if
// it has one, otherwise the type's `pg_type.typcollation` (100 `default` for
// text/varchar/bpchar and their arrays, 950 `C` for `name`, 0 for everything
// non-collatable).
//
// This is the value upstream's ComputeIndexAttrs puts in `pg_index.indcollation`
// (src/backend/catalog/index.c), and both sides of goopg's persistence need it:
// buildUserPGIndexRow writes it, and the checkpointed-restart reload
// (internal/initdb/open.go) compares against it to decide whether the decoded
// OID means an EXPLICIT collation — upstream's own rule in
// pg_get_indexdef_worker, which prints a COLLATE clause only when indcollation
// differs from the column's collation. Exported for that second caller.
//
// Returns 0 for an expression key (no heap column to read) — ledgered with the
// rest of the expression-index gaps.
func IndexKeyColumnCollationOID(cat catalog.Catalog, tbl *catalog.Table, colName string) uint32 {
	if tbl == nil || colName == "" {
		return 0
	}
	col := findColumnByName(tbl, colName)
	if col == nil || col.Type.Class != 0 {
		return 0 // a type of the user is not collatable
	}
	typOID := catalog.TypeNameToOID(col.Type.Name)
	if typOID == catalog.OIDBpChar && col.Type.Name == "char" && len(col.Type.Args) == 0 {
		typOID = catalog.OIDChar
	}
	switch col.Type.Name {
	case "serial", "serial4", "bigserial", "serial8", "smallserial", "serial2":
		// The live column keeps this spelling, which TypeNameToOID takes for
		// text; read back as a collated int4 key, the index found nothing.
		return 0
	}
	base := userTypeAttrsForOID(typOID).TypCollation
	// A column of a domain takes the domain's typcollation (its COLLATE
	// clause), as buildUserPGAttributeRow's attcollation does. M0110-0001e1.
	if im, ok := cat.(*catalog.InMemory); ok && col.DeclaredTypeName != "" && base != 0 {
		var d *catalog.Domain
		if foundInDB(tbl.DBOid, func(db ...uint32) (ok bool) { d, ok = im.LookupDomain(col.DeclaredTypeName, db...); return ok }) && d.Collation != 0 {
			base = d.Collation
		}
	}
	// A per-column COLLATE shadows the type default, but only on a collatable
	// type — the same guard buildUserPGAttributeRow applies to attcollation,
	// which is the field this must agree with.
	if col.Collation != "" && base != 0 {
		if oid := collationNameToOID(col.Collation); oid != 0 {
			return oid
		}
		if cat != nil {
			if oid := cat.ResolveIndexColumnCollationOID(col.Collation); oid != 0 {
				return oid
			}
		}
	}
	return base
}

// collationNameToOID resolves a bare pg_collation.collname (as captured from a
// column's `COLLATE <name>` clause) to its BKI-pinned OID. The mapping mirrors
// the seven built-in collations populated in catalog.pgCollation.VirtualRows
// (DU-002 slice 187) and PG18's pg_collation.dat. Returns 0 for an unknown name
// so callers leave attcollation at the type default. DU-002 slice 188.
func collationNameToOID(name string) uint32 {
	switch name {
	case "default":
		return 100
	case "C":
		return 950
	case "POSIX":
		return 951
	case "pg_c_utf8":
		return 811
	case "ucs_basic":
		return 962
	case "unicode":
		return 963
	case "pg_unicode_fast":
		return 6411
	default:
		return 0
	}
}

// relamFor returns pg_class.relam per relkind: heap for table-like kinds,
// InvalidOid for sequences and views — PG's RelationInitTableAccessInfo
// ASSERTS relam == InvalidOid for RELKIND_SEQUENCE (relcache.c:1841; it
// installs the heap AM routine itself) and views have no storage at all.
func relamFor(relkind string) int64 {
	// RELKIND_HAS_TABLE_AM: only tables, TOAST tables and matviews carry
	// the heap AM. M0149-0001h1a16. The per-table form (an explicit AM) is
	// catalog.TableRelam, M0110-0001d.
	return int64(catalog.TableRelam(nil, relkind))
}

// buildUserPGClassRow constructs a 34-column PG18-canonical pg_class row for
// a user-defined table. Mirrors initdb.pgClassRow's per-column ordering and
// default values.
func buildUserPGClassRow(cat catalog.Catalog, tbl *catalog.Table, dbOid ...uint32) Row {
	relkind := "r"
	if tbl.IsSequence {
		relkind = "S" // sequence (B1.3b: sequences get real pg_class rows)
	} else if tbl.PartitionMethod != "" {
		relkind = "p" // partitioned table
	} else if tbl.IsMatView {
		relkind = "m" // materialized view (has physical storage, unlike a plain view)
	} else if tbl.View != nil {
		relkind = "v" // plain view (no physical storage — the SELECT substitutes at reference time)
	} else if tbl.ForeignServerName != "" {
		// M0122-0015: a foreign table is relkind 'f'. The heap row used to say
		// 'r', so a restart reloaded it as an ordinary table — the virtual
		// pg_class renderer in internal/catalog/catalog.go already derived 'f'
		// from ForeignServerName, and the two renderings of the same relation
		// must not disagree (the RelkindHasStorage comment below).
		relkind = "f"
	}
	// relfilenode: the relation's file number for kinds with storage, 0 otherwise. The
	// rule is catalog.RelkindHasStorage (upstream RELKIND_HAS_STORAGE), shared
	// with the two virtual pg_class builders in internal/catalog/catalog.go so
	// the heap-persisted and live renderings of the same relation cannot
	// disagree — they did before M0134-0164, when this ad-hoc 'p'/'v' check had
	// no virtual twin.
	relfilenode := int64(0)
	if catalog.RelkindHasStorage(relkind) {
		relfilenode = int64(tbl.FileOID())
	}
	im, _ := underlyingInMemory(cat)
	hasSubclass := tbl.PartitionMethod != "" || im != nil && im.HasInheritanceChildren(tbl.OID)
	isPartition := tbl.PartitionParentOID != 0
	if !isPartition {
		// ATTACH PARTITION registers the link without setting
		// PartitionParentOID (catalog sibling: partitionParentsLocked).
		// M0149-0001h1a29.
		if im, ok := cat.(*catalog.InMemory); ok {
			_, isPartition = im.PartitionParentOf(tbl.OID)
		}
	}
	// relpersistence: 'u' for UNLOGGED tables, 't' for TEMP, 'p' for
	// permanent. pg_dump keys `CREATE UNLOGGED TABLE` off relpersistence ==
	// RELPERSISTENCE_UNLOGGED, so hardcoding 'p' silently demoted an UNLOGGED
	// table to a logged one in the dump. A TEMP table does reach this heap
	// (execCreateTable syncs every table), and writing 'p' made it come back
	// after a restart as a permanent table visible to every session
	// (M0146-0039); startup skips 't' rows, as no backend owns them any more.
	relpersistence := "p"
	switch {
	case tbl.Temp:
		relpersistence = "t"
	case tbl.Unlogged:
		relpersistence = "u"
	}
	// relpartbound: a partition child carries its `FOR VALUES …` bound, which
	// pg_dump reads via pg_get_expr(relpartbound, oid) and re-emits as
	// `ALTER TABLE ONLY parent ATTACH PARTITION child <bound>`. Hardcoding ""
	// silently dropped the bound, so the restored child would attach with an
	// empty (invalid) bound. A parent partitioned table has no bound (""),
	// matching PG. Mirrors catalog.go's VirtualRows pg_class path (sibling).
	relpartbound := ""
	if isPartition && len(tbl.PartitionBounds) > 0 {
		relpartbound = tbl.PartitionBounds[0].Text()
	}
	replIdent := catalog.ReplIdentOrDefault(tbl.ReplicaIdentity) // 'd' default; FULL/NOTHING via ALTER, DU-002 slice 305
	// reloptions: shared builder with catalog.go's live VirtualRows pg_class
	// path (catalog.TableReloptionsElements) so a table/view's storage
	// parameters (fillfactor, autovacuum_*, and for views security_barrier/
	// security_invoker/check_option) survive a restart instead of being
	// silently dropped by a hardcoded "{}". The "text[]" physical column
	// must carry a real PG ArrayType blob (pgTextArrayBytes) via KindBytes —
	// encodeValuePG's "text[]" case silently discards a KindString and
	// substitutes an empty array, so NewStringDatum here would round-trip
	// as if no reloptions were ever set. M0119-0004.
	reloptionsDatum := NullDatum
	if relopts := catalog.TableReloptionsElements(tbl); len(relopts) > 0 {
		reloptionsDatum = NewBytesDatum(pgTextArrayBytes(relopts))
	}
	// relhasindex — M0130-S11.6, the last step of the PG-format-user-nbtree
	// work (S11.1..S11.5) and the close of AI-20260810-011258-003 blocker #10.
	// PG's ExecInitModifyTable only opens a result relation's indexes when
	// `rd_rel->relhasindex` is set, and plancat.c's get_relation_info gates
	// RelationGetIndexList on the same flag, so while this was hardcoded false
	// a real PG 18.3 on a goopg cluster silently did NO index maintenance for
	// its own INSERTs and never planned an index scan. It could not be flipped
	// before S11.2b/S11.3/S11.4 because goopg's USER btree files were a private
	// format (272-byte opaque, a hand-rolled metapage, a concatenated key blob)
	// that `_bt_checkpage` rejects: the flag would only have converted a silent
	// gap into `index "…" contains corrupted page at block 0` (blocker #12).
	// See pgClassRelhasindex for why it is not simply `len(indexes) > 0`.
	frozenXID, frozenMXID := PGClassFrozenIDs(relkind)
	if frozenXID != 0 {
		frozenXID, frozenMXID = max(frozenXID, int64(tbl.RelFrozenXID)), max(frozenMXID, int64(tbl.RelMinMXID))
	}
	return Row{
		NewIntDatum(int64(tbl.OID)), // oid
		NewStringDatum(tbl.Name),    // relname (name)
		NewIntDatum(int64(namespaceOIDForSchema(cat, tbl.Schema, dbOid...))), // relnamespace
		NewIntDatum(int64(tbl.RowTypeOID)),              // reltype (the relation's rowtype; 0 for a sequence, M0149-0001h1a34)
		NewIntDatum(int64(tbl.OfTypeOID)),               // reloftype (typed table `OF type`; 0 otherwise, DU-002 slice 374)
		NewIntDatum(int64(tbl.OwnerOID())),              // relowner (M0149-0001h1a26)
		NewIntDatum(int64(catalog.TableRelam(tbl, relkind))), // relam (explicit table AM, M0110-0001d; 0 for sequences/views — relcache.c:1841 asserts it)
		NewIntDatum(relfilenode),                        // relfilenode
		NewIntDatum(int64(tbl.Tablespace)),              // reltablespace (0 = default; explicit CREATE TABLE ... TABLESPACE otherwise, M0122-0007)
		NewIntDatum(0),                                  // relpages
		NewIntDatum(0),                                  // reltuples (float4 here; stored 0 == 0.0)
		NewIntDatum(0),                                  // relallvisible
		NewIntDatum(0),                                  // relallfrozen
		NewIntDatum(int64(tbl.PGToastRelOID)),           // reltoastrelid (0 for goopg's own)
		NewBoolDatum(pgClassRelhasindex(cat, tbl)),      // relhasindex (M0130-S11.6 — see the note above)
		NewBoolDatum(false),                             // relisshared
		NewStringDatum(relpersistence),                  // relpersistence
		NewStringDatum(relkind),                         // relkind
		NewIntDatum(int64(len(tbl.Columns))),            // relnatts
		NewIntDatum(pgClassRelchecks(cat, tbl)),         // relchecks
		// relhasrules only if PostgreSQL can read a rule: it takes the text that
		// goopg stores of the others for broken catalog.
		NewBoolDatum(tbl.RuleIsCanonical || slices.ContainsFunc(tbl.Rules, func(r catalog.RuleInfo) bool { return r.Tree })),
		NewBoolDatum(len(tbl.Triggers)+len(tbl.InternalTriggers) > 0), // relhastriggers
		NewBoolDatum(hasSubclass),                        // relhassubclass (PG does not look for children without it)
		NewBoolDatum(tbl.RowSecurity),                   // relrowsecurity (DU-002 slice 322)
		NewBoolDatum(tbl.ForceRowSecurity),              // relforcerowsecurity (DU-002 slice 322)
		NewBoolDatum(!tbl.IsMatView || tbl.IsPopulated), // relispopulated (02e item A: faithful for matviews; true for all else)
		NewStringDatum(replIdent),                       // relreplident ('d' default; FULL/NOTHING via ALTER, DU-002 slice 305)
		NewBoolDatum(isPartition),                       // relispartition
		NewIntDatum(0),                                  // relrewrite
		NewIntDatum(frozenXID),                          // relfrozenxid (valid only for r/t/m — PGClassFrozenIDs)
		NewIntDatum(frozenMXID),                         // relminmxid
		userRelACLDatum(cat, tbl),          // relacl: NULL (acldefault) until a GRANT, then the materialized ACL
		reloptionsDatum,                                 // reloptions (fillfactor/autovacuum_*/security_*/check_option, or NULL)
		NewStringDatum(relpartbound),                    // relpartbound (FOR VALUES … for partition children)
	}
}

// indexPersistence returns the relpersistence char an index inherits from its
// owning table ('t' on a TEMP table, 'u' on an UNLOGGED one, 'p' otherwise). An index
// always shares its table's persistence in PG, so this keeps the two pg_class
// rows consistent for a standby / pg_amcheck reading the catalog.
// pgClassRelhasindex computes the `relhasindex` a real PG 18.3 attached to this
// cluster may safely act on (M0130-S11.6).
//
// It is NOT `len(cat.IndexesOnTable(tbl)) > 0`, the value goopg's own virtual
// pg_class row reports (catalog.go's VirtualRows path). goopg's on-disk index
// key format is a per-INDEX property with nothing on disk recording it: since
// the S11.4 flip an index that `buildPGIndexKeyDesc` can describe stores real
// per-attribute PG datums — the shape upstream's `_bt_compare` orders — while
// one it refuses (expression key, explicit opclass, non-bytewise collation, a
// type with no 3b-2a comparator, and the two whose goopg heap image is not PG's,
// `numeric`/`uuid`) keeps goopg's order-preserving key BLOB. A blob-format tree
// is a structurally valid nbtree — PG-shaped pages, a PG metapage, real
// `IndexTupleData` items, so `_bt_checkpage` accepts it — but its keys are
// ordered by goopg's encoding, not by the opclass. Handing such an index to PG
// would not fail loudly: PG would descend it with the wrong comparator, return
// wrong rows, and on INSERT file entries where goopg's own descent never looks.
//
// So the flag is all-or-nothing per relation, because `relhasindex` is: PG's
// `RelationGetIndexList` reads pg_index for EVERY index once the flag is set,
// and there is no per-index way to hide one. A table carrying even one
// undescribable index therefore reports false and keeps the pre-S11.6
// behaviour — the silent no-index-maintenance gap, which is recoverable
// (goopg maintains the index itself), rather than a mis-ordered write, which
// is not. Ledgered.
//
// With the S11.4 gate off (`pgIndexTupleKeys == false`) every index is blob
// format, so this is false for every table: the pre-slice behaviour, unchanged.
func pgClassRelhasindex(cat catalog.Catalog, tbl *catalog.Table) bool {
	if !pgIndexTupleKeys || cat == nil || tbl == nil {
		return false
	}
	idxs := cat.IndexesOnTable(tbl, catalog.NamespaceDBOid(tbl.DBOid))
	if len(idxs) == 0 {
		return false
	}
	im, _ := underlyingInMemory(cat)
	for _, idx := range idxs {
		if idx == nil {
			return false
		}
		if _, inPGOrder, err := describeIndexKeys(im, idx); err != nil || !inPGOrder || strings.EqualFold(idx.Method, "hash") {
			return false
		}
	}
	return true
}

// pgClassRelchecks is the number of tbl's CHECK constraints, or 0 if one of
// them is stored as goopg's text: PostgreSQL would fail on every row then.
func pgClassRelchecks(cat catalog.Catalog, tbl *catalog.Table) int64 {
	for _, nc := range tbl.NamedChecks {
		if storedCheck(cat, tbl, nc) == "" {
			return 0
		}
	}
	return int64(len(tbl.NamedChecks))
}

func indexPersistence(idx *catalog.Index) string {
	if idx.Table != nil && idx.Table.Temp {
		return "t"
	}
	if idx.Table != nil && idx.Table.Unlogged {
		return "u"
	}
	return "p"
}

// indexRelamOID resolves pg_class.relam for a user index. A `USING hash`
// index is architecturally built on the B-tree substrate (idx.Method stays
// "btree", idx.DeclaredHash records the original clause — see
// catalog.IndexAMCapabilityByName's doc comment) so it deliberately keeps
// reporting btree's oid here too. gist/gin/spgist/brin indexes are
// catalog-only under their real Method string (no B-tree substrate
// involved), so relam must resolve from it — mirrors the fix to catalog.go's
// virtual pg_class builder (M0119-0006: pg_class.relam was defaulting every
// non-hash non-btree method to btree's oid, which made pg_amcheck's own
// `c.relam = BTREE_AM_OID` index-enumeration query wrongly match them).
func indexRelamOID(idx *catalog.Index) int64 {
	if idx == nil || idx.DeclaredHash {
		return pgBTreeAccessMethodOID
	}
	if amOID := catalog.AccessMethodOIDByName(idx.Method); amOID != 0 {
		return int64(amOID)
	}
	return pgBTreeAccessMethodOID
}

// buildUserPGClassRowForIndex constructs the 34-column PG18-canonical
// pg_class row for a user-defined index.
func buildUserPGClassRowForIndex(cat catalog.Catalog, idx *catalog.Index, dbOid ...uint32) Row {
	// Without the INCLUDE columns, unlike pg_index.indnatts: goopg does not store
	// them in the index, and PostgreSQL has to refuse such an index
	// (RelationInitIndexAccessInfo) instead of returning them from it.
	natts := int64(len(idx.Columns))
	// reloptions: shared builder with catalog.go's live VirtualRows pg_class
	// path (catalog.IndexReloptionsElements) so an index's storage parameters
	// (fillfactor, deduplicate_items, fastupdate, gin_pending_list_limit,
	// pages_per_range, autosummarize) survive a restart instead of being
	// silently dropped by a hardcoded "{}" — mirrors buildUserPGClassRow's
	// table/view fix (M0119-0004 index-reloptions follow-up).
	idxReloptionsDatum := NullDatum
	if relopts := catalog.IndexReloptionsElements(idx); len(relopts) > 0 {
		idxReloptionsDatum = NewBytesDatum(pgTextArrayBytes(relopts))
	}
	return Row{
		NewIntDatum(int64(idx.OID)),
		NewStringDatum(idx.Name),
		NewIntDatum(int64(namespaceOIDForSchema(cat, idx.Schema, dbOid...))),
		NewIntDatum(0),                        // reltype
		NewIntDatum(0),                        // reloftype
		NewIntDatum(indexOwnerOID(cat, idx)),  // relowner (the table owner's, M0149-0001h1a28)
		NewIntDatum(indexRelamOID(idx)),       // relam
		NewIntDatum(int64(catalogRelfilenodeForIndex(idx))), // relfilenode (0 for a partitioned index)
		NewIntDatum(int64(idx.Tablespace)),    // reltablespace (0 = default; explicit CREATE/ALTER INDEX ... TABLESPACE otherwise, M0122-0007)
		NewIntDatum(0),                        // relpages
		NewIntDatum(0),                        // reltuples
		NewIntDatum(0),                        // relallvisible
		NewIntDatum(0),                        // relallfrozen
		NewIntDatum(0),                        // reltoastrelid
		NewBoolDatum(false),                   // relhasindex (indexes never have indexes themselves)
		NewBoolDatum(false),                   // relisshared
		NewStringDatum(indexPersistence(idx)), // relpersistence (follows the owning table)
		NewStringDatum(catalog.IndexRelkind(idx)), // relkind ('I' on a partitioned table, M0149-0001h1a26)
		NewIntDatum(natts),                    // relnatts
		NewIntDatum(0),                        // relchecks
		NewBoolDatum(false),                   // relhasrules
		NewBoolDatum(false),                   // relhastriggers
		NewBoolDatum(catalog.IndexRelkind(idx) == "I"),          // relhassubclass
		NewBoolDatum(false),                   // relrowsecurity
		NewBoolDatum(false),                   // relforcerowsecurity
		NewBoolDatum(true),                    // relispopulated
		NewStringDatum("n"),                   // relreplident
		NewBoolDatum(idx.PartitionParentOID != 0), // relispartition (M0149-0001h1a29)
		NewIntDatum(0),                        // relrewrite
		NewIntDatum(0),                        // relfrozenxid (InvalidTransactionId: indexes have no table AM)
		NewIntDatum(0),                        // relminmxid
		NullDatum,                             // relacl: indexes have none (PG stores NULL)
		idxReloptionsDatum,                    // reloptions (fillfactor/fastupdate/… or NULL)
		NewStringDatum(""),                    // relpartbound
	}
}

// storageNameToAttCode maps a column's storage-strategy name (as recorded by
// ALTER COLUMN ... SET STORAGE: "plain"/"main"/"external"/"extended") to the
// single-char pg_attribute.attstorage code PG uses ('p'/'m'/'e'/'x', matching
// TYPSTORAGE_* in postgres/src/include/catalog/pg_type.h). Returns 0 for an
// empty or unrecognized name, signalling "no override — use the type default".
func storageNameToAttCode(name string) byte {
	switch strings.ToLower(name) {
	case "plain":
		return 'p'
	case "main":
		return 'm'
	case "external":
		return 'e'
	case "extended":
		return 'x'
	default:
		return 0
	}
}

// SetColumnStorage gives a column read from pg_attribute its attstorage, if that is
// not the default of the type, and its attcompression.
func SetColumnStorage(cat catalog.Catalog, col *catalog.Column, attstorage, attcompression byte) {
	if attstorage != columnTypeStorageCode(cat, *col) {
		col.Storage = map[byte]string{'p': "plain", 'm': "main", 'e': "external", 'x': "extended"}[attstorage]
	}
	col.Compression = map[byte]string{'p': "pglz", 'l': "lz4"}[attcompression]
}

// compressionNameToAttCode maps a column's per-column compression-method name (as
// recorded by `COMPRESSION <method>` / `ALTER COLUMN ... SET COMPRESSION`:
// "pglz"/"lz4") to the single-char pg_attribute.attcompression code PG uses
// ('p'/'l', matching TOAST_PGLZ_COMPRESSION / TOAST_LZ4_COMPRESSION in
// postgres/src/include/access/toast_compression.h). Returns 0 for an empty or
// unrecognized name, signalling "no explicit method" — encoded as '\0'
// (InvalidCompressionMethod), for which pg_dump emits no SET COMPRESSION clause.
func compressionNameToAttCode(name string) byte {
	switch strings.ToLower(name) {
	case "pglz":
		return 'p'
	case "lz4":
		return 'l'
	default:
		return 0
	}
}

// foundInDB looks a type name up in database dbOid first, then in any: two
// databases may each have a type of that name, and after a restart atttypid is
// all that says which one a column has. P0-E25.
func foundInDB(dbOid uint32, found func(dbOid ...uint32) bool) bool {
	if dbOid != 0 && dbOid != catalog.DefaultDBOid && dbOid != catalog.PostgresDBOid {
		return found(dbOid) || found()
	}
	// The default database's types are registered under either OID.
	return found(catalog.PostgresDBOid) || found(catalog.DefaultDBOid) || found()
}

// buildUserPGAttributeRow constructs a 25-column pg_attribute row for a
// user-defined column (attstattarget appended last as NULL).
func buildUserPGAttributeRow(cat catalog.Catalog, tbl *catalog.Table, col catalog.Column) Row {
	inTableDB := func(found func(dbOid ...uint32) bool) bool {
		if tbl != nil {
			return foundInDB(tbl.DBOid, found)
		}
		return foundInDB(0, found)
	}
	typOID := catalog.TypeNameToOID(col.Type.Name)
	// Disambiguate the single-byte "char" type (OID 18) from bpchar (1042):
	// both arrive as catalog type name "char", but only the bpchar-equivalent
	// unquoted `char` carries a length arg ([1]). A quoted `"char"` (the real
	// catalog type) has no args, so TypeNameToOID's name-only lookup wrongly
	// folds it to bpchar. Remap so pg_attribute reports atttypid=18 and the
	// column round-trips through pg_dump as "char". DU-002 slice 87.
	if typOID == catalog.OIDBpChar && col.Type.Name == "char" && len(col.Type.Args) == 0 {
		typOID = catalog.OIDChar
	}
	// SERIAL/BIGSERIAL/SMALLSERIAL are syntactic sugar: the stored column is a
	// plain integer with a nextval() default + an owned sequence. pg_dump never
	// emits "serial" — it renders the base integer type via format_type(atttypid)
	// and dumps the DEFAULT + CREATE SEQUENCE separately. goopg keeps the catalog
	// type name as the serial spelling (the INSERT auto-gen path keys on it), so
	// remap atttypid here (and the physical attrs derived from it below) to int4/
	// int8/int2 like upstream. DU-002 slice 121.
	switch col.Type.Name {
	case "serial", "serial4":
		typOID = catalog.OIDInt4
	case "bigserial", "serial8":
		typOID = catalog.OIDInt8
	case "smallserial", "serial2":
		typOID = catalog.OIDInt2
	}
	// A column whose declared type is a user-defined enum resolves to the text
	// fallback above (TypeNameToOID knows only built-ins). Re-resolve it to the
	// enum's dynamically-allocated pg_type OID so pg_attribute.atttypid points
	// at the enum and pg_dump's format_type(atttypid, atttypmod) renders the
	// column as the enum type rather than `text`. Only the text fallback is
	// reconsidered, so built-in columns are untouched (no enum can shadow a
	// built-in name). DU-002 slice 88 (scalar), slice 89 (array): a `mood[]`
	// column resolves to the enum's auto-generated array OID (et.ArrayOID).
	enumOID := uint32(0)
	enumArrayOID := uint32(0)
	if cat != nil && typOID == catalog.OIDText {
		var et *catalog.EnumType
		if inTableDB(func(db ...uint32) (ok bool) { et, ok = cat.LookupEnum(col.Type.Name, db...); return ok }) {
			if col.Type.IsArray {
				enumArrayOID = et.ArrayOID
			} else {
				typOID = et.OID
				enumOID = et.OID
			}
		}
	}
	// A column whose declared type is a user-defined COMPOSITE type (`CREATE TYPE
	// x AS (...)`) likewise resolves to the text fallback above (TypeNameToOID and
	// ResolveColumnType both preserve the bare composite name, which is not a
	// built-in). Re-resolve it to the composite's dynamically-allocated pg_type
	// OID so pg_attribute.atttypid points at the composite and pg_dump's
	// format_type(atttypid, atttypmod) renders the column as the schema-qualified
	// composite name (LookupCompositeTypeByOID, expr.go) rather than `text`. The
	// parser splits a schema-qualified type (`public.compt`) into Schema+Name, so
	// col.Type.Name is the bare name the composite registry is keyed on. A
	// `compt[]` column resolves to the composite's auto-generated array OID. Guard
	// on no enum match so the two user-type branches stay mutually exclusive.
	// DU-002 slice 373.
	compositeOID := uint32(0)
	compositeArrayOID := uint32(0)
	var baseType *catalog.BaseType
	if cat != nil && typOID == catalog.OIDText && enumOID == 0 && enumArrayOID == 0 {
		var ct *catalog.CompositeType
		if oid := col.Type.RowTypeOID; oid != 0 {
			ct = &catalog.CompositeType{OID: oid, ArrayOID: oid - 1}
		}
		if ct != nil || inTableDB(func(db ...uint32) bool { ct = cat.LookupCompositeType(col.Type.Name, db...); return ct != nil }) {
			if col.Type.IsArray {
				compositeArrayOID = ct.ArrayOID
			} else {
				typOID = ct.OID
				compositeOID = ct.OID
			}
			baseType = ct.Base
		}
	}
	// A column whose declared type is a user-defined DOMAIN is stored with its
	// type name already resolved to the BASE type (catalog.ResolveColumnType at
	// CREATE TABLE), with the original domain name preserved in DeclaredTypeName.
	// Re-resolve it to the domain's dynamically-allocated pg_type OID so
	// pg_attribute.atttypid points at the domain and pg_dump's format_type
	// renders the column as the domain name rather than the base type. The
	// physical attributes (attlen/attbyval/attalign/attstorage/attcollation)
	// follow the BASE type — the current typOID, since Type.Name is the resolved
	// base — because a domain stores values exactly as its base. Scalar only in
	// this slice. DU-002 slice 90.
	domainBaseOID := uint32(0)
	domainArrayOID := uint32(0)
	var colDomain *catalog.Domain // the column's domain (M0110-0001e1 typcollation)
	overArray := false            // colDomain is over an array type
	if cat != nil && col.DeclaredTypeName != "" {
		var d *catalog.Domain
		if inTableDB(func(db ...uint32) (ok bool) { d, ok = cat.LookupDomain(col.DeclaredTypeName, db...); return ok }) {
			colDomain = d
			im, _ := cat.(*catalog.InMemory)
			if col.Type.IsArray && (im == nil || im.IsArrayOfDomain(col.Type, d, tbl.DBOid)) {
				// A `d[]` column resolves to the domain's auto-generated array
				// type OID; the array element layout still follows the base type
				// (a domain stores values exactly as its base). DU-002 slice 251.
				domainBaseOID = typOID
				domainArrayOID = d.ArrayOID
			} else {
				domainBaseOID = typOID
				typOID = d.OID
				overArray = col.Type.IsArray
			}
		}
	}
	// A column whose declared type is a user-defined RANGE type (`CREATE TYPE x
	// AS RANGE (...)`) — or its auto-generated MULTIRANGE type, which a column
	// can also be declared with directly — likewise resolves to the text
	// fallback above (no built-in name collision is possible). Re-resolve it to
	// the range's/multirange's dynamically-allocated pg_type OID so
	// pg_attribute.atttypid points at it and pg_dump's format_type renders the
	// schema-qualified range/multirange name (LookupRangeTypeByOID/
	// ByMultirangeOID, expr.go) rather than `text`. A `myrange[]`/
	// `mymultirange[]` column resolves to the respective auto-generated array
	// OID. Guarded on no enum/composite match so the user-type branches stay
	// mutually exclusive. DU-002 slice 429 follow-up.
	rangeOID := uint32(0)
	rangeArrayOID := uint32(0)
	rangeTypeAlign := byte(0)
	if cat != nil && typOID == catalog.OIDText && enumOID == 0 && enumArrayOID == 0 && compositeOID == 0 && compositeArrayOID == 0 {
		var rt *catalog.RangeType
		if inTableDB(func(db ...uint32) (ok bool) { rt, ok = cat.LookupRangeType(col.Type.Name, db...); return ok }) {
			rangeTypeAlign = rangeAlign(rt)
			if col.Type.IsArray {
				rangeArrayOID = rt.ArrayOID
			} else {
				typOID = rt.OID
				rangeOID = rt.OID
			}
		} else if inTableDB(func(db ...uint32) (ok bool) { rt, ok = cat.LookupRangeTypeByMultirangeName(col.Type.Name, db...); return ok }) {
			rangeTypeAlign = rangeAlign(rt)
			if col.Type.IsArray {
				rangeArrayOID = rt.MultirangeArrayOID
			} else {
				typOID = rt.MultirangeOID
				rangeOID = rt.MultirangeOID
			}
		}
	}
	// atttypmod carries the ELEMENT typmod even for array columns; compute it
	// from the base OID before remapping typOID to the array (_typename) OID.
	typmod := pgAttTypmod(typOID, col.Type.Args)
	attndims := int64(0)
	if overArray {
		typOID = colDomain.OID
	} else if col.Type.IsArray {
		switch {
		case enumArrayOID != 0:
			// Enum array OIDs are dynamic, so ArrayOIDForBase can't case on them.
			typOID = enumArrayOID
			attndims = 1
		case domainArrayOID != 0:
			// Domain array OIDs are dynamic too. DU-002 slice 251.
			typOID, typmod = domainArrayOID, -1
			attndims = 1
		case compositeArrayOID != 0:
			// Composite array OIDs are dynamic too. DU-002 slice 373.
			typOID = compositeArrayOID
			attndims = 1
		case rangeArrayOID != 0:
			// Range/multirange array OIDs are dynamic too. DU-002 slice 429
			// follow-up.
			typOID = rangeArrayOID
			attndims = 1
		default:
			if aoid := catalog.ArrayOIDForBase(typOID); aoid != 0 {
				typOID = aoid
				attndims = 1
			}
		}
	}
	if col.NoDims {
		attndims = 0
	}
	attrs := userTypeAttrsForOID(typOID)
	switch {
	case overArray:
		_, attrs, _ = domainStorage(colDomain)
		attrs.TypCollation = domainCollation(colDomain, attrs)
	case enumOID != 0:
		// Enum OIDs are dynamic, so userTypeAttrsForOID can't case on them.
		// Mirror buildUserPGTypeRowForEnum's pg_type shape: a 4-byte,
		// int-aligned, plain-storage, non-collatable value (like oid).
		attrs = enumTypeAttrs
	case enumArrayOID != 0:
		// An enum's array type is a standard varlena array: -1 length,
		// int-aligned (matching the 4-byte enum element), extended storage.
		attrs = userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'i', TypStorage: 'x'}
	case domainArrayOID != 0:
		// A domain's array type is a standard varlena array: -1 length, extended
		// storage, alignment matching the base element (a domain inherits the
		// base's layout, and an array's alignment equals its element's). DU-002
		// slice 251.
		_, base, _ := domainStorage(colDomain)
		attrs = userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: base.TypAlign, TypStorage: 'x', TypCollation: domainCollation(colDomain, base)}
	case domainBaseOID != 0:
		// A domain inherits its base type's physical layout. DU-002 slice 90.
		_, attrs, _ = domainStorage(colDomain)
		// A column of a domain takes the domain's typcollation, which a
		// COLLATE clause may set (DefineDomain domaincoll; heap.c copies
		// typcollation into attcollation). M0110-0001e1.
		attrs.TypCollation = domainCollation(colDomain, attrs)
	case baseType != nil:
		// The heap has the text of the value, whatever length the type declares.
		attrs = userTypeAttrs{TypLen: -1, TypAlign: 'i', TypStorage: 'x', TypCollation: baseType.Collation}
		if baseType.Align == 'd' {
			attrs.TypAlign = 'd'
		}
		if baseType.Len == -1 && compositeArrayOID == 0 {
			attrs.TypStorage = baseType.Storage
		}
	case compositeOID != 0:
		// A composite type is a varlena, double-aligned, extended-storage,
		// non-collatable value (mirrors buildUserPGTypeRowForComposite). The
		// dynamic composite OID can't be cased by userTypeAttrsForOID. DU-002
		// slice 373.
		attrs = userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'd', TypStorage: 'x'}
	case compositeArrayOID != 0:
		// A composite's array type shares the composite element's layout
		// (mirrors buildUserPGTypeRowForCompositeArray). DU-002 slice 373.
		attrs = userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'd', TypStorage: 'x'}
	case rangeOID != 0, rangeArrayOID != 0:
		// A range/multirange (and its array) is always varlena, never
		// collatable, extended-storage; alignment mirrors PG's DefineRange
		// rule — double if the subtype is double-aligned, int otherwise
		// (matches buildUserPGTypeRowForRange/ForRangeArray/ForMultirange/
		// ForMultirangeArray). DU-002 slice 429 follow-up.
		attrs = userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: rangeTypeAlign, TypStorage: 'x'}
	}
	// A per-column storage override (ALTER COLUMN ... SET STORAGE) shadows the
	// type's default storage in pg_attribute.attstorage. pg_dump compares
	// attstorage against the column type's typstorage and emits an
	// `ALTER TABLE ONLY ... ALTER COLUMN ... SET STORAGE <mode>` only when the
	// two differ (pg_dump.c dumpTableSchema). attstorage echoed the type default
	// unconditionally, so a SET STORAGE was silently dropped from the dump even
	// though the executor recorded it on the catalog column. DU-002 slice 182.
	attStorageChar := attrs.TypStorage
	if c := storageNameToAttCode(col.Storage); c != 0 {
		attStorageChar = c
	}
	// A per-column compression override (COMPRESSION <method> / ALTER COLUMN ...
	// SET COMPRESSION) sets pg_attribute.attcompression to 'p' (pglz) or 'l'
	// (lz4). pg_dump re-emits a `SET COMPRESSION <method>` for either; the PG18
	// default is '\0' (encoded as "") meaning "use default_toast_compression",
	// for which pg_dump emits nothing. attcompression was hardcoded to "" so a
	// declared method was silently dropped from the dump. DU-002 slice 183.
	attCompressionStr := ""
	if c := compressionNameToAttCode(col.Compression); c != 0 {
		attCompressionStr = string(c)
	}
	// A per-column statistics target override (ALTER COLUMN ... SET STATISTICS
	// <n>) sets pg_attribute.attstattarget to the value. pg_dump emits an
	// `ALTER TABLE ONLY ... SET STATISTICS <n>` whenever attstattarget >= 0
	// (pg_dump.c dumpTableSchema); the PG18 default is NULL (encoded as -1 to
	// clients) for which pg_dump emits nothing. attstattarget was hardcoded to
	// NULL so a declared target was silently dropped from the dump. DU-002 slice 184.
	attStatTargetDatum := NullDatum
	if col.StatTarget != nil && *col.StatTarget >= 0 {
		attStatTargetDatum = NewIntDatum(int64(*col.StatTarget))
	}
	// Per-column attribute options (ALTER COLUMN ... SET (opt=value, …)) are
	// stored in pg_attribute.attoptions as a text[] array. pg_dump renders
	// `array_to_string(a.attoptions, ', ')` and emits `ALTER TABLE ONLY ...
	// ALTER COLUMN ... SET (...)` whenever the result is non-empty. goopg's
	// executor (array_to_string → parseTextArray) consumes the PG text-array
	// literal `{n_distinct=0.5,…}`; an empty list stays NULL so pg_dump skips.
	// DU-002 slice 185.
	attOptionsDatum := NullDatum
	if len(col.Options) > 0 {
		attOptionsDatum = NewBytesDatum(pgTextArrayBytes(col.Options))
	}
	// Per-column foreign-table options (`CREATE FOREIGN TABLE (col type
	// OPTIONS (name 'value', …))`) are stored in pg_attribute.attfdwoptions
	// as a text[] array. pg_dump's
	// getTableAttrs expands it via pg_options_to_table(attfdwoptions) and
	// dumpTableSchema emits `ALTER FOREIGN TABLE ONLY ... ALTER COLUMN ...
	// OPTIONS (...)` whenever it is non-empty. DU-002 slice 418.
	attFDWOptionsDatum := NullDatum
	if len(col.FDWOptions) > 0 {
		attFDWOptionsDatum = NewBytesDatum(pgTextArrayBytes(col.FDWOptions))
	}
	// A per-column explicit collation (`COLLATE <name>`) shadows the type's
	// typcollation in pg_attribute.attcollation. pg_dump's getTableAttrs query
	// reports attcollation only when `a.attcollation <> t.typcollation`, and
	// dumpTableSchema then re-emits a `COLLATE <schema>.<name>` clause inline.
	// attcollation echoed the type collation unconditionally, so a declared
	// COLLATE was silently dropped from the dump. Only override for a collatable
	// type (typcollation != 0) and a name that resolves to a known collation OID
	// — a COLLATE on a non-collatable type is a CREATE-time error in PG, so we
	// never persist a bogus OID. DU-002 slice 188.
	attCollationOID := attrs.TypCollation
	if col.Collation != "" && attrs.TypCollation != 0 {
		if oid := collationNameToOID(col.Collation); oid != 0 {
			attCollationOID = oid
		} else if im, ok := cat.(*catalog.InMemory); ok {
			// Not a built-in collation name — resolve a CREATE COLLATION (user)
			// collation's OID so a column declared `COLLATE <usercoll>` shadows the
			// type default and pg_dump re-emits `COLLATE <schema>.<name>`. DU-002 slice 394.
			if oid := im.UserCollationOIDByName(col.Collation); oid != 0 {
				attCollationOID = oid
			}
		}
	}
	// attacl carries the column's materialized pg_attribute.attacl as a PG-native
	// _aclitem ArrayType blob (KindBytes), populated from the (relOID, attnum)-keyed
	// column ACL store. A column has no acldefault('c', owner), so attacl stays NULL
	// until the first column GRANT and returns to NULL once the last privilege is
	// revoked. Filling it here (rather than only in resyncAttrACLHeapRow) keeps the
	// heap consistent across every rebuild — a later unrelated re-sync preserves the
	// grant instead of wiping it. The pg_attribute seqscan decode hook
	// (operators_storage.go) renders the blob back to canonical aclitemout text on
	// read. cat==nil (unit fixtures) leaves attacl NULL. M0119-0004-ACLHEAP.
	attaclDatum := NullDatum
	if im, ok := underlyingInMemory(cat); ok {
		attaclDatum = storedACLDatum(im, catalog.ColumnACLKey(tbl.DBOid, tbl.OID, int16(col.Ordinal+1)))
	}
	// Fast defaults (M0131-S14.2). `ALTER TABLE … ADD COLUMN … DEFAULT
	// <const>` records the evaluated default on the column as MissingValue
	// (operators_ddl.go execAlterTableAddColumn) and goopg's heap decoder
	// materialises it for rows that pre-date the ALTER. PG expresses the same
	// thing in the catalog — atthasmissing plus a one-element attmissingval
	// array (StoreAttrMissingVal, postgres/src/backend/catalog/heap.c:2030) —
	// and that is what a hosted PG reads, so writing only the in-memory half
	// made every pre-existing row read NULL there while goopg read the
	// default (measured as gap F3 by M0131-S4).
	//
	// An encode failure is not fatal: it degrades to the pre-S14.2 behaviour
	// (atthasmissing=false / attmissingval NULL) rather than failing the DDL,
	// exactly as upstream declines to store a missing value it cannot compute.
	attHasMissing := false
	attMissingValDatum := NullDatum
	switch mv := col.MissingValue.(type) {
	case storedMissing:
		attHasMissing, attMissingValDatum = true, NewBytesDatum(singletonArray(typOID, mv))
	case Datum:
		if mv.IsNull() {
			break
		}
		if blob, err := pgSingletonArrayBytes(nil, typOID, col.Type, mv); err == nil {
			attHasMissing = true
			attMissingValDatum = NewBytesDatum(blob)
		}
	}
	return Row{
		NewIntDatum(int64(tbl.OID)),            // attrelid
		NewStringDatum(col.Name),               // attname (name)
		NewIntDatum(int64(typOID)),             // atttypid
		NewIntDatum(int64(attrs.TypLen)),       // attlen
		NewIntDatum(int64(col.Ordinal + 1)),    // attnum (1-based)
		NewIntDatum(typmod),                    // atttypmod
		NewIntDatum(attndims),                  // attndims
		NewBoolDatum(attrs.TypByVal),           // attbyval
		NewStringDatum(string(attrs.TypAlign)), // attalign
		NewStringDatum(string(attStorageChar)), // attstorage
		NewStringDatum(attCompressionStr),      // attcompression ('\0' default; 'p'/'l' override)
		NewBoolDatum(col.NotNull),              // attnotnull
		NewBoolDatum(col.DefaultExpr != nil || col.GeneratedExpr != "" || catalog.IsSerialTypeName(col.Type.Name)), // atthasdef (generated cols + SERIAL nextval defaults carry their expr in pg_attrdef too)
		NewBoolDatum(attHasMissing),          // atthasmissing (M0131-S14.2)
		NewStringDatum(attIdentityFor(col)),  // attidentity
		NewStringDatum(attGeneratedFor(col)), // attgenerated
		NewBoolDatum(false),                  // attisdropped
		NewBoolDatum(!col.Inherited),         // attislocal
		func() Datum {
			if im, ok := underlyingInMemory(cat); ok {
				if n := columnParents(im, tbl, col.Name); n > 0 {
					return NewIntDatum(int64(n))
				}
			}
			if col.Inherited { // not yet linked
				return NewIntDatum(1)
			}
			return NewIntDatum(0)
		}(), // attinhcount
		NewIntDatum(int64(attCollationOID)), // attcollation (type default; per-column COLLATE override, slice 188)
		// attstattarget / attacl / attoptions / attfdwoptions / attmissingval
		// are the five nullable trailing columns; PG18 stores NULL when unset.
		// NullDatum signals EncodeRowPG to skip the column and the bitmap
		// helper to clear its bit. attstattarget leads the group (PG18-canonical
		// #21, M0131-S14.1) and is the one that is routinely NOT null — it
		// carries the per-column SET STATISTICS override (DU-002 slice 184),
		// which is exactly why its position had to be corrected.
		attStatTargetDatum, // attstattarget (NULL default; integer override)
		attaclDatum,        // attacl (NULL default; _aclitem blob after a column GRANT)
		attOptionsDatum,    // attoptions (NULL default; text[] literal when set)
		attFDWOptionsDatum, // attfdwoptions (NULL default; text[] literal when set)
		attMissingValDatum, // attmissingval (NULL default; 1-element anyarray after a fast default)
	}
}

// relKindHasSystemAttributes reports whether PG gives a relation of tbl's
// relkind the six system attributes: every kind except views and composite
// types (heap_create_with_catalog → AddNewAttributeTuples is skipped only for
// RELKIND_VIEW and RELKIND_COMPOSITE_TYPE).
func relKindHasSystemAttributes(tbl *catalog.Table) bool {
	return relkindByteForTable(tbl) != 'v'
}

// buildUserPGSystemAttributeRows returns the six system-attribute pg_attribute
// rows heap_create_with_catalog writes for every table-like relation
// (AddNewAttributeTuples over SysAtt[], postgres/src/backend/catalog/heap.c):
// ctid, xmin, cmin, xmax, cmax, tableoid at attnum -1 … -6. Without them a
// PG 18.3 node reading a goopg directory answers `SELECT ctid FROM t` with
// "column \"ctid\" does not exist" (M0149-0001e). Values checked against a
// scratch PG 18.3 initdb: attstorage 'p', attnotnull true, attislocal true,
// attcollation 0, every nullable trailing column NULL.
func buildUserPGSystemAttributeRows(im *catalog.InMemory, tbl *catalog.Table) []Row {
	sys := []struct {
		num   int64
		name  string
		typ   int64
		len   int64
		byval bool
		align string
	}{
		{-1, "ctid", 27, 6, false, "s"},
		{-2, "xmin", 28, 4, true, "i"},
		{-3, "cmin", 29, 4, true, "i"},
		{-4, "xmax", 28, 4, true, "i"},
		{-5, "cmax", 29, 4, true, "i"},
		{-6, "tableoid", 26, 4, true, "i"},
	}
	rows := make([]Row, 0, len(sys))
	for _, a := range sys {
		attacl := NullDatum
		if im != nil {
			attacl = storedACLDatum(im, catalog.ColumnACLKey(tbl.DBOid, tbl.OID, int16(a.num)))
		}
		rows = append(rows, Row{
			NewIntDatum(int64(tbl.OID)), // attrelid
			NewStringDatum(a.name),     // attname
			NewIntDatum(a.typ),         // atttypid
			NewIntDatum(a.len),         // attlen
			NewIntDatum(a.num),         // attnum
			NewIntDatum(-1),            // atttypmod
			NewIntDatum(0),             // attndims
			NewBoolDatum(a.byval),      // attbyval
			NewStringDatum(a.align),    // attalign
			NewStringDatum("p"),        // attstorage
			NewStringDatum(""),         // attcompression
			NewBoolDatum(true),         // attnotnull
			NewBoolDatum(false),        // atthasdef
			NewBoolDatum(false),        // atthasmissing
			NewStringDatum(""),         // attidentity
			NewStringDatum(""),         // attgenerated
			NewBoolDatum(false),        // attisdropped
			NewBoolDatum(true),         // attislocal
			NewIntDatum(0),             // attinhcount
			NewIntDatum(0),             // attcollation
			NullDatum,                  // attstattarget
			attacl,                     // attacl
			NullDatum,                  // attoptions
			NullDatum,                  // attfdwoptions
			NullDatum,                  // attmissingval
		})
	}
	return rows
}

// setPGAttributeCol overwrites one column of a pg_attribute row by NAME rather
// than by literal slice index, so the index-attribute overrides below survive
// any future reordering of pgAttributeColumnsPG18 / buildUserPGAttributeRow.
func setPGAttributeCol(row Row, name string, d Datum) {
	for i, c := range pgAttributeColumnsPG18() {
		if c.Name == name {
			if i < len(row) {
				row[i] = d
			}
			return
		}
	}
}

// buildUserPGAttributeRowsForIndex builds the pg_attribute rows PG's
// index_create writes for the INDEX relation itself — one per index attribute
// (key columns first, then INCLUDE columns), attnum 1..indnatts.
//
// AI-20260810-011258-003 blocker #11. An index relation is a relation: PG
// rebuilds its TupleDesc from pg_attribute like any other, and once blocker
// #10 made a goopg-created index reachable (relhasindex), a PG 18.3 on a goopg
// cluster hit `pg_attribute catalog is missing 1 attribute(s) for relation OID
// <index>` in RelationBuildTupleDesc the first time it opened the index.
// goopg's own catalog never needed these rows (it reads catalog.Index), so the
// gap was invisible from goopg's side — the recurring sibling-path failure.
//
// The per-attribute values mirror upstream ConstructTupleDescriptor
// (src/backend/catalog/index.c): the heap column's type/len/byval/align/
// storage/typmod/collation are copied verbatim, while the *relation-level*
// flags are reset — attnotnull=false, atthasdef/atthasmissing=false,
// attidentity/attgenerated='\0', attislocal=true, attinhcount=0, and
// attacl/attoptions/attfdwoptions/attmissingval/attstattarget NULL — because
// an index attribute carries none of the heap column's constraints.
//
// An EXPRESSION key column (Columns[i] == "") is named by FigureIndexColname (ChooseIndexColumnNames)
// exactly as upstream does, but its type is emitted as the parent column-less
// `text` fallback: goopg has no expression type resolver reachable from here.
// That divergence is ledgered, not silently absorbed.
func buildUserPGAttributeRowsForIndex(cat catalog.Catalog, idx *catalog.Index) ([]Row, []string) {
	if idx == nil || idx.Table == nil {
		return nil, nil
	}
	names := make([]string, 0, len(idx.Columns)+len(idx.IncludeColumns))
	names = append(names, idx.Columns...)
	names = append(names, idx.IncludeColumns...)

	// ConstructTupleDescriptor names every index attribute from
	// ChooseIndexColumnNames over all key and INCLUDE columns: a plain
	// column's name, an expression's FigureIndexColname ("expr" when it has
	// none), each conflict suffixed 1, 2, … (`(abs(a), abs(b))` is abs, abs1).
	chosen := pgDeduplicateColNames(append(indexNameColumnsPtr(idx.Columns, idx.ColExprs), idx.IncludeColumns...))

	rows := make([]Row, 0, len(names))
	attnames := make([]string, 0, len(names))
	for i, colName := range names {
		attnum := int16(i + 1)
		attname := chosen[i]
		var src catalog.Column
		if col, ok := cat.LookupColumn(idx.Table, colName); ok && colName != "" {
			src = *col
		} else {
			// Expression key column (or a column that vanished from the
			// parent): no heap column to copy from.
			src = catalog.Column{Name: attname, Type: catalog.Type{Name: "text"}}
			if key, _, ok := pgIndexExprKey((&Context{Catalog: cat}).inMemory(), idx, i); ok {
				src.Type, src.DeclaredTypeName = key.Type, key.DeclaredTypeName
			}
		}
		row := buildUserPGAttributeRow(cat, idx.Table, src)
		setPGAttributeCol(row, "attrelid", NewIntDatum(int64(idx.OID)))
		setPGAttributeCol(row, "attname", NewStringDatum(attname))
		setPGAttributeCol(row, "attnum", NewIntDatum(int64(attnum)))
		setPGAttributeCol(row, "attnotnull", NewBoolDatum(false))
		setPGAttributeCol(row, "atthasdef", NewBoolDatum(false))
		setPGAttributeCol(row, "atthasmissing", NewBoolDatum(false))
		setPGAttributeCol(row, "attidentity", NewStringDatum(""))
		setPGAttributeCol(row, "attgenerated", NewStringDatum(""))
		setPGAttributeCol(row, "attisdropped", NewBoolDatum(false))
		setPGAttributeCol(row, "attislocal", NewBoolDatum(true))
		setPGAttributeCol(row, "attinhcount", NewIntDatum(0))
		setPGAttributeCol(row, "attacl", NullDatum)
		setPGAttributeCol(row, "attoptions", NullDatum)
		setPGAttributeCol(row, "attfdwoptions", NullDatum)
		setPGAttributeCol(row, "attmissingval", NullDatum)
		setPGAttributeCol(row, "attstattarget", NullDatum)
		rows = append(rows, row)
		attnames = append(attnames, attname)
	}
	return rows, attnames
}

// TypeLengthForOID is pg_type.typlen for a built-in type; an OID it does not
// know is reported as variable-length (-1). RowDescription carries it.
func TypeLengthForOID(oid uint32) int16 { return userTypeAttrsForOID(oid).TypLen }

// TypeCollation is typcollation, as buildUserPGAttributeRow takes it for a
// column without a COLLATE clause.
func TypeCollation(cat *catalog.InMemory, oid uint32) uint32 {
	if d, ok := cat.LookupDomainByOID(oid); ok && d != nil && d.Collation != 0 {
		return d.Collation
	}
	return userTypeAttrsForOID(oid).TypCollation
}

// pgAttTypmod is catalog.AttTypmodForOID as the catalog rows store it.
func pgAttTypmod(typOID uint32, args []int64) int64 {
	return int64(catalog.AttTypmodForOID(typOID, args))
}

// attGeneratedFor returns the attgenerated discriminator: 'v' for a VIRTUAL
// generated column (`GENERATED ALWAYS AS (expr) VIRTUAL`, and the bare
// `GENERATED ALWAYS AS (expr)` form, whose PG18 default is VIRTUAL), 's' for an
// explicit STORED generated column, and '\0' (empty string, encoded by
// EncodeRowPG as a single zero byte) for an ordinary column. pg_dump reads this
// to choose between `GENERATED ALWAYS AS (expr)` (virtual) and `… STORED`.
// goopg materializes every generated column on write regardless of the declared
// strategy; the discriminator exists for catalog/dump fidelity only (DU-002
// slice 194).
func attGeneratedFor(col catalog.Column) string {
	if col.GeneratedExpr == "" {
		return ""
	}
	if col.GeneratedVirtual {
		return "v"
	}
	return "s"
}

// attIdentityFor returns the attidentity discriminator: 'a' for GENERATED ALWAYS
// AS IDENTITY columns, 'd' for GENERATED BY DEFAULT AS IDENTITY, '\0' (empty
// string) for ordinary columns. pg_dump reads attidentity to decide whether a
// column is an identity column and which keyword (ALWAYS / BY DEFAULT) to emit
// in its `ALTER TABLE ... ADD GENERATED ... AS IDENTITY` clause. The matching
// pg_depend deptype='i' row (synthesized in catalog.dependVirtualRows) is what
// makes pg_dump treat the backing sequence as an identity sequence rather than a
// plain OWNED BY sequence. M0110-0001 (DU-002 slice 120).
func attIdentityFor(col catalog.Column) string {
	if col.IdentityColumn {
		if col.IdentityAlways {
			return "a"
		}
		return "d"
	}
	return ""
}

// --- pg_index row builders (M0113) ---

// pgIndexColumnsPG18 mirrors initdb.pgIndexColDefs — the canonical PG18
// pg_index row layout (21 columns, matching FormData_pg_index in
// postgres/src/include/catalog/pg_index.h).
func pgIndexColumnsPG18() []catalog.Column {
	return []catalog.Column{
		{Name: "indexrelid", Type: catalog.Type{Name: "oid"}},
		{Name: "indrelid", Type: catalog.Type{Name: "oid"}},
		{Name: "indnatts", Type: catalog.Type{Name: "int2"}},
		{Name: "indnkeyatts", Type: catalog.Type{Name: "int2"}},
		{Name: "indisunique", Type: catalog.Type{Name: "bool"}},
		{Name: "indnullsnotdistinct", Type: catalog.Type{Name: "bool"}},
		{Name: "indisprimary", Type: catalog.Type{Name: "bool"}},
		{Name: "indisexclusion", Type: catalog.Type{Name: "bool"}},
		{Name: "indimmediate", Type: catalog.Type{Name: "bool"}},
		{Name: "indisclustered", Type: catalog.Type{Name: "bool"}},
		{Name: "indisvalid", Type: catalog.Type{Name: "bool"}},
		{Name: "indcheckxmin", Type: catalog.Type{Name: "bool"}},
		{Name: "indisready", Type: catalog.Type{Name: "bool"}},
		{Name: "indislive", Type: catalog.Type{Name: "bool"}},
		{Name: "indisreplident", Type: catalog.Type{Name: "bool"}},
		{Name: "indkey", Type: catalog.Type{Name: "int2vector"}},
		{Name: "indcollation", Type: catalog.Type{Name: "oidvector"}},
		{Name: "indclass", Type: catalog.Type{Name: "oidvector"}},
		{Name: "indoption", Type: catalog.Type{Name: "int2vector"}},
		{Name: "indexprs", Type: catalog.Type{Name: "pg_node_tree"}},
		{Name: "indpred", Type: catalog.Type{Name: "pg_node_tree"}},
	}
}

// buildUserPGIndexRow constructs the 21-column PG18-canonical pg_index row
// for a user-defined index. Column names are mapped to 1-based attnums via
// the index's parent table column list.
func buildUserPGIndexRow(cat catalog.Catalog, idx *catalog.Index) Row {
	nKey := len(idx.Columns)
	nInclude := len(idx.IncludeColumns)
	natts := int64(nKey + nInclude)
	nkeyatts := int64(nKey)

	colAttnum := func(colName string) int16 {
		if idx.Table == nil {
			return 0
		}
		for _, col := range idx.Table.Columns {
			if col.Name == colName {
				return int16(col.Ordinal + 1)
			}
		}
		return 0
	}
	colType := func(colName string) catalog.Type {
		if idx.Table == nil {
			return catalog.Type{}
		}
		for _, col := range idx.Table.Columns {
			if col.Name == colName {
				return col.Type
			}
		}
		return catalog.Type{}
	}
	// indkey: key columns first, then INCLUDE columns (M0122-0006 follow-up
	// 2 of 2) — mirrors real PG's ExecutorGetIndexAttrBitmap layout. Without
	// appending the INCLUDE attnums here, a checkpointed restart lost every
	// INCLUDE column: loadUserIndexesFromHeap could only recover as many
	// attnums as indnkeyatts reported, and indnkeyatts was (bug) always set
	// equal to indnatts, leaving no way to tell key columns from INCLUDE
	// columns apart on the read side.
	attnums := make([]int16, 0, nKey+nInclude)
	for _, colName := range idx.Columns {
		attnums = append(attnums, colAttnum(colName))
	}
	for _, colName := range idx.IncludeColumns {
		attnums = append(attnums, colAttnum(colName))
	}
	// indcollation/indclass cover only the key columns in real PG (INCLUDE
	// columns carry no opclass/collation). Per-column OID resolution goes
	// through the same catalog.Catalog resolvers the live pg_index
	// VirtualRows renderer uses (internal/catalog/catalog.go,
	// ResolveIndexColumnOpclassOID/ResolveIndexColumnCollationOID), so a
	// checkpointed restart or a real PG standby's direct heap scan sees the
	// same values a live SQL query against pg_index would. M0122-0007
	// follow-up (previously always zero, ignoring ColOpClasses/ColCollations).
	opclassMethodOID := catalog.AccessMethodOIDByName(idx.Method)
	indclassOIDs := make([]uint32, nKey)
	indcollationOIDs := make([]uint32, nKey)
	for i, colName := range idx.Columns {
		var explicitClass, explicitCollation string
		if i < len(idx.ColOpClasses) {
			explicitClass = idx.ColOpClasses[i]
		}
		if i < len(idx.ColCollations) {
			explicitCollation = idx.ColCollations[i]
		}
		keyType := colType(colName)
		exprKey, _, isExpr := pgIndexExprKey((&Context{Catalog: cat}).inMemory(), idx, i)
		if isExpr {
			keyType = exprKey.Type
		}
		indclassOIDs[i] = cat.ResolveIndexColumnOpclassOID(explicitClass, keyType, opclassMethodOID, idx.Table.DBOid)
		// An explicit `COLLATE` on the index column wins; otherwise the entry
		// is the KEY COLUMN'S OWN collation, not InvalidOid. Upstream's
		// ComputeIndexAttrs (src/backend/catalog/index.c) fills collationIds[]
		// from the heap attribute's attcollation, and `_bt_mkscankey` hands
		// that OID to the comparison function — so a zero here on a collatable
		// key made a real PG 18.3 fail every scan and every insert on the index
		// with `42P22: could not determine which collation to use for string
		// comparison`. It was invisible until M0130-S11.6 set relhasindex and
		// PG actually opened the index. Non-collatable types keep 0, which is
		// what upstream writes for them.
		collOID := cat.ResolveIndexColumnCollationOID(explicitCollation)
		if collOID == 0 {
			collOID = IndexKeyColumnCollationOID(cat, idx.Table, colName)
			if isExpr && keyType.Class == 0 {
				if oid, ok := catalog.BuiltinTypeOID(keyType.Name); ok {
					collOID = userTypeAttrsForOID(oid).TypCollation
				}
			}
		}
		if collOID == 0 && idx.OutdatedRow {
			// Another change of the row must not lose the mark by which the next
			// start of the server knows that REINDEX is due.
			collOID = 100
		}
		indcollationOIDs[i] = collOID
	}

	// indoption: per-key ASC/DESC + NULLS FIRST/LAST bitmask, mirroring
	// upstream's INDOPTION_DESC (0x1) / INDOPTION_NULLS_FIRST (0x2). Lost
	// without this (M0122-0006): pg_get_indexdef/\d/pg_dump would silently
	// render every index as plain ascending regardless of its declared
	// column ordering.
	indoption := make([]int16, nKey)
	for i := 0; i < nKey; i++ {
		var bits int16
		if i < len(idx.ColDescending) && idx.ColDescending[i] {
			bits |= 0x0001
		}
		if i < len(idx.ColNullsFirst) && idx.ColNullsFirst[i] {
			bits |= 0x0002
		}
		indoption[i] = bits
	}

	// indpred: the WHERE-clause predicate's SQL text (goopg represents
	// pg_node_tree columns as plain SQL text, not a serialized node tree —
	// same pattern as column_defaults_recovery.go's expression-as-text
	// round-trip). NULL when the index isn't partial. Without this
	// (M0122-0006 follow-up 2 of 2), a partial index's predicate silently
	// reverted to "none" on a checkpointed restart.
	indpred := NullDatum
	if idx.HasPredicate {
		indpred = NewStringDatum(idx.PredicateString)
		if tree, ok := storedIndexPredicate(cat, idx); ok {
			indpred = NewStringDatum(tree)
		}
	}

	// indexprs: deparsed expression text for expression key columns, mirroring
	// the live virtual twin PGIndexRowsForDBOid (both share catalog.IndexExprsText).
	// NULL for a plain (non-expression) index. The heap decoder
	// DecodePGIndexPhysicalRow disambiguates indexprs from indpred via the tuple
	// null bitmap, so populating this no longer corrupts a partial index's
	// indpred on restart (was M0122-0006 follow-up; unimplemented_feat #135).
	indexprs := NullDatum
	if exprsText, ok := catalog.IndexExprsText(idx); ok {
		indexprs = NewStringDatum(exprsText)
		if tree, ok := storedIndexExprs(cat, idx); ok {
			indexprs = NewStringDatum(tree)
		}
	}

	return Row{
		NewIntDatum(int64(idx.OID)),                       // indexrelid
		NewIntDatum(int64(tableOIDForIndex(idx))),         // indrelid
		NewIntDatum(natts),                                // indnatts
		NewIntDatum(nkeyatts),                             // indnkeyatts
		NewBoolDatum(idx.Unique),                          // indisunique
		NewBoolDatum(idx.NullsNotDistinct),                // indnullsnotdistinct (DU-002 slice 134)
		NewBoolDatum(idx.Primary),                         // indisprimary
		NewBoolDatum(false),                               // indisexclusion
		NewBoolDatum(idx.IsImmediate()),                   // indimmediate (M0134-0161)
		NewBoolDatum(idx.IsClustered),                     // indisclustered (DU-002 slice 320)
		NewBoolDatum(!idx.Invalid),                        // indisvalid (M0148-0001c3a8a)
		NewBoolDatum(idx.CheckXmin != 0),                  // indcheckxmin
		NewBoolDatum(!idx.NotReady),                       // indisready
		NewBoolDatum(true),                                // indislive
		NewBoolDatum(idx.IsReplicaIdentity),               // indisreplident (DU-002 slice 306)
		NewBytesDatum(pgInt2VectorBytes(attnums)),         // indkey
		NewBytesDatum(pgOIDVectorBytes(indcollationOIDs)), // indcollation
		NewBytesDatum(pgOIDVectorBytes(indclassOIDs)),     // indclass
		NewBytesDatum(pgInt2VectorBytes(indoption)),       // indoption
		indexprs, // indexprs — expr text for expression indexes, else NULL
		indpred,  // indpred
	}
}

func tableOIDForIndex(idx *catalog.Index) uint32 {
	if idx.Table != nil {
		return idx.Table.OID
	}
	return 0
}

// pgInt2VectorBytes builds the on-disk int2vector blob.
// Mirrors initdb.int2VectorBytes.
func pgInt2VectorBytes(values []int16) []byte {
	const hdrSize = 24
	total := hdrSize + 2*len(values)
	buf := make([]byte, total)
	binary.LittleEndian.PutUint32(buf[0:4], uint32(total)<<2)
	binary.LittleEndian.PutUint32(buf[4:8], 1)
	binary.LittleEndian.PutUint32(buf[8:12], 0)
	binary.LittleEndian.PutUint32(buf[12:16], 21) // INT2OID
	binary.LittleEndian.PutUint32(buf[16:20], uint32(len(values)))
	binary.LittleEndian.PutUint32(buf[20:24], 0)
	for i, v := range values {
		binary.LittleEndian.PutUint16(buf[hdrSize+2*i:hdrSize+2*i+2], uint16(v))
	}
	return buf
}

// pgOIDVectorBytes builds the on-disk oidvector blob.
// Mirrors initdb.oidVectorBytes.
func pgOIDVectorBytes(oids []uint32) []byte {
	const hdrSize = 24
	total := hdrSize + 4*len(oids)
	buf := make([]byte, total)
	binary.LittleEndian.PutUint32(buf[0:4], uint32(total)<<2)
	binary.LittleEndian.PutUint32(buf[4:8], 1)
	binary.LittleEndian.PutUint32(buf[8:12], 0)
	binary.LittleEndian.PutUint32(buf[12:16], 26) // OIDOID
	binary.LittleEndian.PutUint32(buf[16:20], uint32(len(oids)))
	binary.LittleEndian.PutUint32(buf[20:24], 0)
	for i, o := range oids {
		binary.LittleEndian.PutUint32(buf[hdrSize+4*i:hdrSize+4*i+4], o)
	}
	return buf
}

// --- pg_statistic row builders (M0112) ---

// pgStatisticColumnsPG18 mirrors the canonical PG18 pg_statistic row layout
// (31 columns, matching FormData_pg_statistic in pg_statistic.h).
func pgStatisticColumnsPG18() []catalog.Column {
	return []catalog.Column{
		{Name: "starelid", Type: catalog.Type{Name: "oid"}},
		{Name: "staattnum", Type: catalog.Type{Name: "int2"}},
		{Name: "stainherit", Type: catalog.Type{Name: "bool"}},
		{Name: "stanullfrac", Type: catalog.Type{Name: "float4"}},
		{Name: "stawidth", Type: catalog.Type{Name: "int4"}},
		{Name: "stadistinct", Type: catalog.Type{Name: "float4"}},
		{Name: "stakind1", Type: catalog.Type{Name: "int2"}},
		{Name: "stakind2", Type: catalog.Type{Name: "int2"}},
		{Name: "stakind3", Type: catalog.Type{Name: "int2"}},
		{Name: "stakind4", Type: catalog.Type{Name: "int2"}},
		{Name: "stakind5", Type: catalog.Type{Name: "int2"}},
		{Name: "staop1", Type: catalog.Type{Name: "oid"}},
		{Name: "staop2", Type: catalog.Type{Name: "oid"}},
		{Name: "staop3", Type: catalog.Type{Name: "oid"}},
		{Name: "staop4", Type: catalog.Type{Name: "oid"}},
		{Name: "staop5", Type: catalog.Type{Name: "oid"}},
		{Name: "stacoll1", Type: catalog.Type{Name: "oid"}},
		{Name: "stacoll2", Type: catalog.Type{Name: "oid"}},
		{Name: "stacoll3", Type: catalog.Type{Name: "oid"}},
		{Name: "stacoll4", Type: catalog.Type{Name: "oid"}},
		{Name: "stacoll5", Type: catalog.Type{Name: "oid"}},
		{Name: "stanumbers1", Type: catalog.Type{Name: "float4[]"}},
		{Name: "stanumbers2", Type: catalog.Type{Name: "float4[]"}},
		{Name: "stanumbers3", Type: catalog.Type{Name: "float4[]"}},
		{Name: "stanumbers4", Type: catalog.Type{Name: "float4[]"}},
		{Name: "stanumbers5", Type: catalog.Type{Name: "float4[]"}},
		{Name: "stavalues1", Type: catalog.Type{Name: "anyarray"}},
		{Name: "stavalues2", Type: catalog.Type{Name: "anyarray"}},
		{Name: "stavalues3", Type: catalog.Type{Name: "anyarray"}},
		{Name: "stavalues4", Type: catalog.Type{Name: "anyarray"}},
		{Name: "stavalues5", Type: catalog.Type{Name: "anyarray"}},
	}
}

const (
	statisticKindMCV       int16 = 1
	statisticKindHistogram int16 = 2
	// STATISTIC_KIND_CORRELATION (pg_statistic.h). goopg's ANALYZE computes
	// this and the planner consumes it (`indexCorrelationFor`, costindex.go),
	// but until this slot existed it was never PERSISTED — so it survived only
	// within the analysing session and every restarted server saw zero.
	statisticKindCorrelation int16 = 3
	// eqOp is the OID for text equality operator (used for staop1 MCV slot).
	eqOp uint32 = 98 // text =
)

// buildUserPGStatisticRow builds a 31-column PG18-canonical pg_statistic row
// for one column of a user table. MCV values are stored in slot 1
// (stakind1=1), histogram in slot 2 (stakind2=2), remaining slots empty.
func buildUserPGStatisticRow(tableOID uint32, attNum int16, stats catalog.ColumnStats) Row {
	return buildUserPGStatisticRowTyped(tableOID, attNum, catalog.Type{}, nil, stats)
}

// buildUserPGStatisticRowTyped is buildUserPGStatisticRow with the column's
// type: its stavalues slots are anyarrays of that type (pgStatValuesBytes),
// readable by a PG node, where the zero Type keeps the legacy text-element
// blob. M0149-0001j.
func buildUserPGStatisticRowTyped(tableOID uint32, attNum int16, colType catalog.Type, et *catalog.EnumType, stats catalog.ColumnStats) Row {
	// float4 columns (stanullfrac, stadistinct) are encoded as varlena text
	// by EncodeRowPG's "float4" branch; pass KindString.
	nullFracStr := strconv.FormatFloat(stats.NullFrac, 'g', -1, 32)
	// stadistinct follows PG's sign convention (selfuncs.c
	// get_variable_numdistinct): POSITIVE is an absolute count, NEGATIVE is a
	// fraction of the relation's rows. goopg previously only ever wrote the
	// positive form, so the fraction had nowhere to live on disk even though
	// internal/catalog/codec.go has always documented the negative case.
	//
	// The fraction is preferred when available because it is scale-free and so
	// survives a restart usefully — the absolute count cannot be interpreted
	// without a row count, and the row count is not restored (ledger pq-P6).
	// The reduction itself lives on `ColumnStats` (M0127-P5.6-a) so this row,
	// the pg_stats view and the planner's join estimator cannot disagree about
	// which field wins.
	distinctStr := strconv.FormatFloat(stats.StaDistinct(), 'g', -1, 32)

	var stakind1, stakind2, stakind3 int16
	var staop1 uint32
	var stanumbers1 Datum = NullDatum
	var stavalues1 Datum = NullDatum
	var stanumbers2 Datum = NullDatum
	var stavalues2 Datum = NullDatum
	var stanumbers3 Datum = NullDatum

	if len(stats.MCV) > 0 {
		stakind1 = statisticKindMCV
		staop1 = eqOp
		freqs := make([]float32, len(stats.MCV))
		vals := make([]string, len(stats.MCV))
		for i, e := range stats.MCV {
			freqs[i] = float32(e.Frequency)
			vals[i] = e.Value
		}
		stanumbers1 = NewBytesDatum(pgFloat4ArrayBytes(freqs))
		stavalues1 = NewBytesDatum(pgStatValuesBytes(colType, et, vals))
	}
	if len(stats.Histogram) > 0 {
		stakind2 = statisticKindHistogram
		stavalues2 = NewBytesDatum(pgStatValuesBytes(colType, et, stats.Histogram))
	}
	// Correlation rides in slot 3, as a one-element stanumbers array — PG's
	// layout for STATISTIC_KIND_CORRELATION, which carries no stavalues.
	//
	// Zero is skipped rather than written, matching every other slot here and
	// PG's own behaviour of not emitting a slot it has nothing for. That also
	// means a genuinely-zero correlation reads back as zero either way, which is
	// the same answer.
	if stats.Correlation != 0 {
		stakind3 = statisticKindCorrelation
		stanumbers3 = NewBytesDatum(pgFloat4ArrayBytes([]float32{float32(stats.Correlation)}))
	}

	return Row{
		NewIntDatum(int64(tableOID)), // starelid
		NewIntDatum(int64(attNum)),   // staattnum
		NewBoolDatum(false),          // stainherit
		NewStringDatum(nullFracStr),  // stanullfrac (float4 as varlena text)
		NewIntDatum(int64(stats.AvgWidth + 0.5)), // stawidth (avg col width in bytes, M0128-P3.1)
		NewStringDatum(distinctStr),  // stadistinct (float4 as varlena text)
		NewIntDatum(int64(stakind1)), // stakind1
		NewIntDatum(int64(stakind2)), // stakind2
		NewIntDatum(int64(stakind3)), // stakind3
		NewIntDatum(0),               // stakind4
		NewIntDatum(0),               // stakind5
		NewIntDatum(int64(staop1)),   // staop1
		NewIntDatum(0),               // staop2
		NewIntDatum(0),               // staop3
		NewIntDatum(0),               // staop4
		NewIntDatum(0),               // staop5
		NewIntDatum(0),               // stacoll1
		NewIntDatum(0),               // stacoll2
		NewIntDatum(0),               // stacoll3
		NewIntDatum(0),               // stacoll4
		NewIntDatum(0),               // stacoll5
		stanumbers1,                  // stanumbers1
		stanumbers2,                  // stanumbers2
		stanumbers3,                  // stanumbers3
		NullDatum,                    // stanumbers4
		NullDatum,                    // stanumbers5
		stavalues1,                   // stavalues1
		stavalues2,                   // stavalues2
		NullDatum,                    // stavalues3
		NullDatum,                    // stavalues4
		NullDatum,                    // stavalues5
	}
}

// pgFloat4ArrayBytes builds a PG _float4 ArrayType blob from a slice of float32.
func pgFloat4ArrayBytes(vals []float32) []byte {
	const hdrSize = 24
	total := hdrSize + 4*len(vals)
	buf := make([]byte, total)
	binary.LittleEndian.PutUint32(buf[0:4], uint32(total)<<2)
	binary.LittleEndian.PutUint32(buf[4:8], 1)     // ndim
	binary.LittleEndian.PutUint32(buf[8:12], 0)    // dataoffset (no nulls)
	binary.LittleEndian.PutUint32(buf[12:16], 700) // float4 OID
	binary.LittleEndian.PutUint32(buf[16:20], uint32(len(vals)))
	binary.LittleEndian.PutUint32(buf[20:24], 1) // lbound=1
	for i, v := range vals {
		binary.LittleEndian.PutUint32(buf[hdrSize+4*i:hdrSize+4*i+4], math.Float32bits(v))
	}
	return buf
}

// pgSingletonArrayBytes builds the one-element PG ArrayType blob that
// StoreAttrMissingVal (postgres/src/backend/catalog/heap.c:2030) stores in
// pg_attribute.attmissingval:
//
//	missingval = PointerGetDatum(construct_array(&missingval, 1,
//	                 attStruct->atttypid, attStruct->attlen,
//	                 attStruct->attbyval, attStruct->attalign));
//
// so elemtype is the COLUMN's atttypid (an array column's fast default is
// therefore an array-of-array, exactly as upstream builds it), ndim=1,
// dims[0]=1, lbound[0]=1 and dataoffset=0 (no null bitmap — a NULL default
// stores nothing at all; ATExecAddColumn skips StoreAttrMissingVal when
// missingIsNull, tablecmds.c:7551).
//
// No per-element alignment padding is possible with a single element:
// deconstruct_array reads element 0 straight from ARR_DATA_PTR and only
// aligns BETWEEN elements. Varlena elements are normalised to the 4-byte
// header form upstream produces — goopg's on-disk encoder prefers the 1-byte
// short header (varlenaTextBytes), which PG's VARSIZE_ANY would still read
// correctly, but matching upstream's bytes keeps the blob comparable against a
// real PG's. M0131-S14.2.
func pgSingletonArrayBytes(ctx *Context, elemTypeOID uint32, t catalog.Type, d Datum) ([]byte, error) {
	elem, err := encodeValuePGCtx(t, d, ctx, 0)
	if err != nil {
		return nil, err
	}
	if pgPhysicalTypeIsVarlena(t) {
		payload, n, derr := decodePhysicalPGVarlena(elem)
		if derr != nil {
			return nil, fmt.Errorf("attmissingval element for %q: %w", t.Name, derr)
		}
		if n != len(elem) {
			return nil, fmt.Errorf("attmissingval element for %q: %d of %d bytes consumed", t.Name, n, len(elem))
		}
		full := make([]byte, 4+len(payload))
		binary.LittleEndian.PutUint32(full[0:4], uint32(len(full))<<2)
		copy(full[4:], payload)
		elem = full
	}
	return singletonArray(elemTypeOID, elem), nil
}

func singletonArray(elemTypeOID uint32, elem []byte) []byte {
	const hdrSize = 24
	buf := make([]byte, hdrSize, hdrSize+len(elem))
	binary.LittleEndian.PutUint32(buf[4:8], 1)             // ndim
	binary.LittleEndian.PutUint32(buf[8:12], 0)            // dataoffset (0 = no nulls)
	binary.LittleEndian.PutUint32(buf[12:16], elemTypeOID) // elemtype
	binary.LittleEndian.PutUint32(buf[16:20], 1)           // dims[0]
	binary.LittleEndian.PutUint32(buf[20:24], 1)           // lbound[0]
	buf = append(buf, elem...)
	binary.LittleEndian.PutUint32(buf[0:4], uint32(len(buf))<<2)
	return buf
}

// pgSingletonArrayElement is the inverse of pgSingletonArrayBytes: it decodes
// the single element back out of an attmissingval blob against the column's
// declared type. Used by the guards, and by whichever reader eventually makes
// the heap (rather than the in-memory catalog.Column.MissingValue) the source
// of truth for goopg's own fast-default reads — see M0131-S14.3. Returns
// ok=false for anything that is not a well-formed 1-element 1-D array.
func pgSingletonArrayElement(blob []byte, t catalog.Type) (any, bool) {
	const hdrSize = 24
	if len(blob) < hdrSize {
		return Datum{}, false
	}
	ndim := binary.LittleEndian.Uint32(blob[4:8])
	dataoffset := binary.LittleEndian.Uint32(blob[8:12])
	nelems := binary.LittleEndian.Uint32(blob[16:20])
	if ndim != 1 || dataoffset != 0 || nelems != 1 {
		return Datum{}, false
	}
	if t.Class != 0 {
		return storedMissing(blob[hdrSize:]), true
	}
	d, _, err := decodePhysicalPGValueMctx(t, blob[hdrSize:], nil)
	if err != nil {
		return Datum{}, false
	}
	return d, true
}

// storedMissing is the MissingValue of a column whose type has a class, as it is
// stored: a label can get another name.
type storedMissing []byte

// MissingValueFromCatalog reads the value of a column of type t for rows older
// than the column from its pg_attribute.attmissingval, as decoded from the heap
// (the ArrayType without its varlena header). RelationBuildTupleDesc does this
// for TupleConstr.missing (relcache.c). P0-E32.
func MissingValueFromCatalog(array []byte, t catalog.Type) (any, bool) {
	// The element's bytes must outlive the catalog page they came from.
	return pgSingletonArrayElement(append(make([]byte, 4, 4+len(array)), array...), t)
}

// pgTextArrayBytes builds a PG text[] (OID 25) ArrayType blob from a slice of strings.
// Each element is a varlena with 4-byte header (total_size << 2) followed by UTF-8 bytes.
func pgTextArrayBytes(strs []string) []byte {
	if len(strs) == 0 {
		// construct_empty_array: ndim 0, no dims — the 16-byte
		// ARR_OVERHEAD_NONULLS(0) header.
		buf := make([]byte, 16)
		binary.LittleEndian.PutUint32(buf[0:4], 16<<2)
		binary.LittleEndian.PutUint32(buf[12:16], 25)
		return buf
	}
	const hdrSize = 24
	totalData := 0
	for _, s := range strs {
		n := len(s) + 4 // 4-byte header + data bytes
		// align to 4 bytes
		totalData += (n + 3) &^ 3
	}
	total := hdrSize + totalData
	buf := make([]byte, 0, total)
	hdr := make([]byte, hdrSize)
	// ndim = 1: without it PG reads the array as empty ({}) — a goopg
	// primary's proargnames / reloptions / proconfig were invisible to a PG
	// standby, which then refused the function ("proargnames must have the
	// same number of elements as the function has arguments"). M0149-0015e.
	binary.LittleEndian.PutUint32(hdr[4:8], 1)
	binary.LittleEndian.PutUint32(hdr[12:16], 25) // text OID
	binary.LittleEndian.PutUint32(hdr[16:20], uint32(len(strs)))
	binary.LittleEndian.PutUint32(hdr[20:24], 1) // lbound=1
	// vl_len_ filled after computing total
	buf = append(buf, hdr...)
	for _, s := range strs {
		raw := []byte(s)
		n := 4 + len(raw)
		elem := make([]byte, (n+3)&^3)
		binary.LittleEndian.PutUint32(elem[0:4], uint32(n)<<2)
		copy(elem[4:], raw)
		buf = append(buf, elem...)
	}
	binary.LittleEndian.PutUint32(buf[0:4], uint32(len(buf))<<2)
	return buf
}

// pgTypeColumnsPG18 mirrors initdb.pgTypeColDefs — the canonical PG18 pg_type
// row layout (32 columns, matching the Form_pg_type struct in
// postgres/src/include/catalog/pg_type.h). Used when inserting user-defined
// type rows (e.g. enum types) into the pg_type heap. M0097-0022.
func pgTypeColumnsPG18() []catalog.Column {
	return []catalog.Column{
		{Name: "oid", Type: catalog.Type{Name: "oid"}},
		{Name: "typname", Type: catalog.Type{Name: "name"}},
		{Name: "typnamespace", Type: catalog.Type{Name: "oid"}},
		{Name: "typowner", Type: catalog.Type{Name: "oid"}},
		{Name: "typlen", Type: catalog.Type{Name: "int2"}},
		{Name: "typbyval", Type: catalog.Type{Name: "bool"}},
		{Name: "typtype", Type: catalog.Type{Name: "char"}},
		{Name: "typcategory", Type: catalog.Type{Name: "char"}},
		{Name: "typispreferred", Type: catalog.Type{Name: "bool"}},
		{Name: "typisdefined", Type: catalog.Type{Name: "bool"}},
		{Name: "typdelim", Type: catalog.Type{Name: "char"}},
		{Name: "typrelid", Type: catalog.Type{Name: "oid"}},
		{Name: "typsubscript", Type: catalog.Type{Name: "regproc"}},
		{Name: "typelem", Type: catalog.Type{Name: "oid"}},
		{Name: "typarray", Type: catalog.Type{Name: "oid"}},
		{Name: "typinput", Type: catalog.Type{Name: "regproc"}},
		{Name: "typoutput", Type: catalog.Type{Name: "regproc"}},
		{Name: "typreceive", Type: catalog.Type{Name: "regproc"}},
		{Name: "typsend", Type: catalog.Type{Name: "regproc"}},
		{Name: "typmodin", Type: catalog.Type{Name: "regproc"}},
		{Name: "typmodout", Type: catalog.Type{Name: "regproc"}},
		{Name: "typanalyze", Type: catalog.Type{Name: "regproc"}},
		{Name: "typalign", Type: catalog.Type{Name: "char"}},
		{Name: "typstorage", Type: catalog.Type{Name: "char"}},
		{Name: "typnotnull", Type: catalog.Type{Name: "bool"}},
		{Name: "typbasetype", Type: catalog.Type{Name: "oid"}},
		{Name: "typtypmod", Type: catalog.Type{Name: "int4"}},
		{Name: "typndims", Type: catalog.Type{Name: "int4"}},
		{Name: "typcollation", Type: catalog.Type{Name: "oid"}},
		{Name: "typdefaultbin", Type: catalog.Type{Name: "pg_node_tree"}},
		{Name: "typdefault", Type: catalog.Type{Name: "text"}},
		{Name: "typacl", Type: catalog.Type{Name: "aclitem[]"}},
	}
}

// typeNamespace is the schema of a user-defined type, public where none was
// recorded.
func typeNamespace(oid uint32) uint32 {
	if oid == 0 {
		return catalog.PublicNamespaceOID
	}
	return oid
}

// buildUserPGTypeRowForEnum builds a 32-column pg_type Row for a user-defined
// enum type. The row is PG18-canonical so that a PG18 standby attaching to a
// goopg basebackup can read it correctly. M0097-0022.
func buildUserPGTypeRowForEnum(et *catalog.EnumType) Row {
	return Row{
		NewIntDatum(int64(et.OID)),                     // oid
		NewStringDatum(et.Name),                        // typname (name type)
		NewIntDatum(int64(typeNamespace(et.NamespaceOID))), // typnamespace
		NewIntDatum(int64(et.OwnerOrDefault())),        // typowner
		NewIntDatum(4),                                 // typlen (enum = 4 bytes, like oid)
		NewBoolDatum(true),                             // typbyval
		NewStringDatum("e"),                            // typtype = 'e' (enum)
		NewStringDatum("E"),                            // typcategory = TYPCATEGORY_ENUM
		NewBoolDatum(false),                            // typispreferred
		NewBoolDatum(true),                             // typisdefined
		NewStringDatum(","),                            // typdelim
		NewIntDatum(0),                                 // typrelid
		NewIntDatum(0),                                 // typsubscript
		NewIntDatum(0),                                 // typelem
		NewIntDatum(int64(et.ArrayOID)),                // typarray (auto-generated `_name` array type; DU-002 slice 89)
		NewIntDatum(3506),                              // typinput (enum_in/out/recv/send; B2.1c)
		NewIntDatum(3507),                              // typoutput
		NewIntDatum(3532),                              // typreceive
		NewIntDatum(3533),                              // typsend
		NewIntDatum(0),                                 // typmodin
		NewIntDatum(0),                                 // typmodout
		NewIntDatum(0),                                 // typanalyze
		NewStringDatum("i"),                            // typalign = 'i' (int-aligned, 4-byte)
		NewStringDatum("p"),                            // typstorage = 'p' (plain)
		NewBoolDatum(false),                            // typnotnull
		NewIntDatum(0),                                 // typbasetype
		NewIntDatum(-1),                                // typtypmod
		NewIntDatum(0),                                 // typndims
		NewIntDatum(0),                                 // typcollation
		NullDatum,                                      // typdefaultbin (NULL)
		NullDatum,                                      // typdefault (NULL)
		NullDatum,                                      // typacl (NULL)
	}
}

// buildUserPGTypeRowForEnumArray builds the pg_type row for an enum's
// auto-generated array type (`_name`, OID et.ArrayOID). PostgreSQL creates this
// alongside every enum; pg_dump's getTableAttrs LEFT JOINs pg_attribute to
// pg_type on atttypid = t.oid and passes the joined t.oid to format_type, so a
// `mood[]` column whose array type has no pg_type row joins to NULL and renders
// as a blank type. The row's typarray=0 / typelem=enumOID, combined with the
// base enum row's typarray=ArrayOID, makes pg_dump's getTypes isarray
// subquery (`(SELECT typarray FROM pg_type WHERE oid = typelem) = oid`)
// evaluate true so the array type is recognized as auto-generated and NOT
// emitted as a separate CREATE TYPE. DU-002 slice 89.
func buildUserPGTypeRowForEnumArray(et *catalog.EnumType) Row {
	return Row{
		NewIntDatum(int64(et.ArrayOID)),                // oid
		NewStringDatum("_" + et.Name),                  // typname (array type name)
		NewIntDatum(int64(typeNamespace(et.NamespaceOID))), // typnamespace
		NewIntDatum(int64(et.OwnerOrDefault())),        // typowner
		NewIntDatum(-1),                                // typlen (varlena array)
		NewBoolDatum(false),                            // typbyval
		NewStringDatum("b"),                            // typtype = 'b' (base)
		NewStringDatum("A"),                            // typcategory = TYPCATEGORY_ARRAY
		NewBoolDatum(false),                            // typispreferred
		NewBoolDatum(true),                             // typisdefined
		NewStringDatum(","),                            // typdelim
		NewIntDatum(0),                                 // typrelid
		NewIntDatum(6179),                              // typsubscript: array_subscript_handler
		NewIntDatum(int64(et.OID)),                     // typelem = the enum element type
		NewIntDatum(0),                                 // typarray
		NewIntDatum(750),                               // typinput (array_in/out/recv/send; B2.1c)
		NewIntDatum(751),                               // typoutput
		NewIntDatum(2400),                              // typreceive
		NewIntDatum(2401),                              // typsend
		NewIntDatum(0),                                 // typmodin
		NewIntDatum(0),                                 // typmodout
		NewIntDatum(3816),                              // typanalyze: array_typanalyze
		NewStringDatum("i"),                            // typalign = 'i' (matches 4-byte enum element)
		NewStringDatum("x"),                            // typstorage = 'x' (extended)
		NewBoolDatum(false),                            // typnotnull
		NewIntDatum(0),                                 // typbasetype
		NewIntDatum(-1),                                // typtypmod
		NewIntDatum(0),                                 // typndims
		NewIntDatum(0),                                 // typcollation
		NullDatum,                                      // typdefaultbin (NULL)
		NullDatum,                                      // typdefault (NULL)
		NullDatum,                                      // typacl (NULL)
	}
}

// buildUserPGTypeRowForComposite builds the pg_type row for a user-defined
// composite type (`CREATE TYPE x AS (...)`), typtype='c'/typcategory='C'.
// typrelid points at the implicit pg_class relation in PostgreSQL; goopg does
// not synthesize that relation yet, so it is left 0 (a follow-up slice fills it
// in along with the pg_attribute field rows). Composite types are pass-by-ref
// varlena (typlen=-1, typbyval=false, typalign='d', typstorage='x'), mirroring
// PG's record/composite layout. DU-002 slice 242.
func buildUserPGTypeRowForComposite(ct *catalog.CompositeType) Row {
	return Row{
		NewIntDatum(int64(ct.OID)),                     // oid
		NewStringDatum(ct.Name),                        // typname (name type)
		NewIntDatum(int64(typeNamespace(ct.NamespaceOID))), // typnamespace
		NewIntDatum(int64(ct.OwnerOrDefault())),        // typowner
		NewIntDatum(-1),                                // typlen (varlena composite)
		NewBoolDatum(false),                            // typbyval
		NewStringDatum("c"),                            // typtype = 'c' (composite)
		NewStringDatum("C"),                            // typcategory = TYPCATEGORY_COMPOSITE
		NewBoolDatum(false),                            // typispreferred
		NewBoolDatum(true),                             // typisdefined
		NewStringDatum(","),                            // typdelim
		NewIntDatum(int64(ct.RelOID)),                  // typrelid (implicit pg_class relation, relkind='c')
		NewIntDatum(0),                                 // typsubscript
		NewIntDatum(0),                                 // typelem
		NewIntDatum(int64(ct.ArrayOID)),                // typarray (auto-generated `_name` array type)
		NewIntDatum(2290),                              // typinput (record_in/out/recv/send; B2.1c)
		NewIntDatum(2291),                              // typoutput
		NewIntDatum(2402),                              // typreceive
		NewIntDatum(2403),                              // typsend
		NewIntDatum(0),                                 // typmodin
		NewIntDatum(0),                                 // typmodout
		NewIntDatum(0),                                 // typanalyze
		NewStringDatum("d"),                            // typalign = 'd' (double-aligned, like RECORD)
		NewStringDatum("x"),                            // typstorage = 'x' (extended)
		NewBoolDatum(false),                            // typnotnull
		NewIntDatum(0),                                 // typbasetype
		NewIntDatum(-1),                                // typtypmod
		NewIntDatum(0),                                 // typndims
		NewIntDatum(0),                                 // typcollation
		NullDatum,                                      // typdefaultbin (NULL)
		NullDatum,                                      // typdefault (NULL)
		NullDatum,                                      // typacl (NULL)
	}
}

// buildUserPGTypeRowForRelation is the pg_type row heap_create_with_catalog's
// AddNewRelationType writes for a relation's rowtype: typtype 'c', typrelid =
// the relation, record_in/out/recv/send, in the relation's namespace and
// owned by its owner. M0149-0001h1a34.
func buildUserPGTypeRowForRelation(cat catalog.Catalog, tbl *catalog.Table, dbOid ...uint32) Row {
	ct := &catalog.CompositeType{Name: tbl.Name, OID: tbl.RowTypeOID, ArrayOID: tbl.RowTypeOID - 1, RelOID: tbl.OID}
	row := buildUserPGTypeRowForComposite(ct)
	row[2] = NewIntDatum(int64(relationTypeNamespaceOID(cat, tbl, dbOid...)))
	row[3] = NewIntDatum(int64(tbl.OwnerOID()))
	return row
}

// buildUserPGTypeRowForRelationArray is the `_name` array type of a
// relation's rowtype (AssignTypeArrayOid's OID, typelem = the rowtype).
func buildUserPGTypeRowForRelationArray(cat catalog.Catalog, tbl *catalog.Table, dbOid ...uint32) Row {
	ct := &catalog.CompositeType{Name: tbl.Name, OID: tbl.RowTypeOID, ArrayOID: tbl.RowTypeOID - 1, RelOID: tbl.OID}
	row := buildUserPGTypeRowForCompositeArray(ct)
	row[2] = NewIntDatum(int64(relationTypeNamespaceOID(cat, tbl, dbOid...)))
	row[3] = NewIntDatum(int64(tbl.OwnerOID()))
	return row
}

// buildUserPGTypeRowForCompositeArray builds the pg_type row for the
// auto-generated `_name` array type of a composite type (typtype='b',
// typcategory='A'), mirroring buildUserPGTypeRowForEnumArray. DU-002 slice 242.
func buildUserPGTypeRowForCompositeArray(ct *catalog.CompositeType) Row {
	return Row{
		NewIntDatum(int64(ct.ArrayOID)),                // oid
		NewStringDatum("_" + ct.Name),                  // typname (array type name)
		NewIntDatum(int64(typeNamespace(ct.NamespaceOID))), // typnamespace
		NewIntDatum(int64(ct.OwnerOrDefault())),        // typowner
		NewIntDatum(-1),                                // typlen (varlena array)
		NewBoolDatum(false),                            // typbyval
		NewStringDatum("b"),                            // typtype = 'b' (base)
		NewStringDatum("A"),                            // typcategory = TYPCATEGORY_ARRAY
		NewBoolDatum(false),                            // typispreferred
		NewBoolDatum(true),                             // typisdefined
		NewStringDatum(","),                            // typdelim
		NewIntDatum(0),                                 // typrelid
		NewIntDatum(6179),                              // typsubscript: array_subscript_handler
		NewIntDatum(int64(ct.OID)),                     // typelem = the composite element type
		NewIntDatum(0),                                 // typarray
		NewIntDatum(750),                               // typinput (array_in/out/recv/send; B2.1c)
		NewIntDatum(751),                               // typoutput
		NewIntDatum(2400),                              // typreceive
		NewIntDatum(2401),                              // typsend
		NewIntDatum(0),                                 // typmodin
		NewIntDatum(0),                                 // typmodout
		NewIntDatum(3816),                              // typanalyze: array_typanalyze
		NewStringDatum("d"),                            // typalign = 'd' (matches composite element)
		NewStringDatum("x"),                            // typstorage = 'x' (extended)
		NewBoolDatum(false),                            // typnotnull
		NewIntDatum(0),                                 // typbasetype
		NewIntDatum(-1),                                // typtypmod
		NewIntDatum(0),                                 // typndims
		NewIntDatum(0),                                 // typcollation
		NullDatum,                                      // typdefaultbin (NULL)
		NullDatum,                                      // typdefault (NULL)
		NullDatum,                                      // typacl (NULL)
	}
}

// parseCompositeFieldType splits a composite type field's column-type string (as
// recorded by the parser in catalog.CompositeField.ColType — tokens joined by a
// space, e.g. "int", "text", "numeric ( 10 , 2 )") into its base type OID and
// the PG-canonical pg_attribute.atttypmod. pg_dump's dumpCompositeType renders
// each field via format_type(atttypid, atttypmod), so a numeric(10,2) field must
// carry the encoded typmod to round-trip as `numeric(10,2)` rather than bare
// `numeric`. Unknown / arg-less names yield typmod -1, matching pgAttTypmod.
// DU-002 slice 243.
// The collapsed base type name is returned as the third value so callers can
// re-resolve a user-defined field type (enum/domain) that TypeNameToOID folded
// to the text fallback. DU-002 slice 245.
// An array suffix (`text[]`, tokenized by the parser as the three tokens
// `text [ ]`) is detected and stripped; the fourth return value reports whether
// the field is an array, and the returned OID/typmod/base describe the ELEMENT
// type so the caller can remap to the array OID (built-in via ArrayOIDForBase,
// enum via et.ArrayOID) and stamp attndims=1. DU-002 slice 246.
func parseCompositeFieldType(colType string) (uint32, int64, string, bool) {
	base, args, isArray := splitCompositeFieldType(colType)
	typOID := catalog.TypeNameToOID(base)
	if base == "char" && len(args) == 0 {
		typOID = 18 // "char"; the parser gives char the modifier 1
	}
	return typOID, pgAttTypmod(typOID, args), base, isArray
}

// splitCompositeFieldType separates the type of a field into the name of its base type, the
// modifiers and whether it is an array.
func splitCompositeFieldType(colType string) (base string, args []int64, isArray bool) {
	s := strings.TrimSpace(colType)
	// Strip any array suffix before parsing the element type. The suffix appears
	// after the optional type modifier, e.g. "numeric ( 10 , 2 ) [ ]", so the
	// first '[' marks the start of the array brackets regardless of typmod.
	if i := strings.IndexByte(s, '['); i >= 0 {
		isArray = true
		s = strings.TrimSpace(s[:i])
	}
	base = s
	if i := strings.IndexByte(base, '('); i >= 0 {
		inner := base[i+1:]
		base = strings.TrimSpace(base[:i])
		if j := strings.IndexByte(inner, ')'); j >= 0 {
			inner = inner[:j]
		}
		for _, part := range strings.Split(inner, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			if n, err := strconv.ParseInt(part, 10, 64); err == nil {
				args = append(args, n)
			}
		}
	}
	// Collapse the parser's space-joined multi-word names ("double precision",
	// "character varying", "timestamp with time zone") to a single-spaced form
	// TypeNameToOID recognises.
	base = strings.ReplaceAll(strings.Join(strings.Fields(base), " "), " . ", ".")
	return strings.TrimPrefix(base, "pg_catalog."), args, isArray
}

// buildUserPGClassRowForComposite builds the 34-column PG18-canonical pg_class
// row for the implicit relation (relkind='c') backing a composite type. PG
// creates this relation so the field columns live in pg_attribute keyed by
// attrelid; pg_dump's getTypes subquery reads its relkind (must be 'c') to route
// the type to dumpCompositeType, and getTables includes relkind='c' rows but
// marks them DUMP_COMPONENT_NONE (never emitted as a table). A composite-type
// relation has no physical storage and no access method, so relam/relfilenode are
// 0 and relfrozenxid/relminmxid are 0 (InvalidTransactionId — PG only freezes
// relkinds with storage). DU-002 slice 243.
func buildUserPGClassRowForComposite(cat catalog.Catalog, ct *catalog.CompositeType) Row {
	return Row{
		NewIntDatum(int64(ct.RelOID)),                  // oid
		NewStringDatum(ct.Name),                        // relname (name)
		NewIntDatum(int64(typeNamespace(ct.NamespaceOID))), // relnamespace
		NewIntDatum(int64(ct.OID)),                     // reltype = the composite pg_type OID
		NewIntDatum(0),                                 // reloftype
		NewIntDatum(int64(ct.OwnerOrDefault())),        // relowner
		NewIntDatum(0),                                 // relam (composite types have no access method)
		NewIntDatum(0),                                 // relfilenode (no physical storage)
		NewIntDatum(0),                                 // reltablespace
		NewIntDatum(0),                                 // relpages
		NewIntDatum(0),                                 // reltuples
		NewIntDatum(0),                                 // relallvisible
		NewIntDatum(0),                                 // relallfrozen
		NewIntDatum(0),                                 // reltoastrelid
		NewBoolDatum(false),                            // relhasindex
		NewBoolDatum(false),                            // relisshared
		NewStringDatum("p"),                            // relpersistence
		NewStringDatum("c"),                            // relkind = 'c' (composite type)
		NewIntDatum(int64(len(ct.Fields))),             // relnatts
		NewIntDatum(0),                                 // relchecks
		NewBoolDatum(false),                            // relhasrules
		NewBoolDatum(false),                            // relhastriggers
		NewBoolDatum(false),                            // relhassubclass
		NewBoolDatum(false),                            // relrowsecurity
		NewBoolDatum(false),                            // relforcerowsecurity
		NewBoolDatum(true),                             // relispopulated
		NewStringDatum("n"),                            // relreplident (no storage → REPLICA_IDENTITY_NOTHING)
		NewBoolDatum(false),                            // relispartition
		NewIntDatum(0),                                 // relrewrite
		NewIntDatum(0),                                 // relfrozenxid (InvalidTransactionId — no storage)
		NewIntDatum(0),                                 // relminmxid
		NullDatum,                                      // relacl: NULL, as PG stores for a composite type's relation
		NewStringDatum("{}"),                           // reloptions
		NewStringDatum(""),                             // relpartbound
	}
}

// buildUserPGAttributeRowForCompositeField builds a 25-column PG18 pg_attribute
// row for one field of a composite type's implicit relation (attrelid =
// ct.RelOID). atttypid/atttypmod come from the field's declared type so pg_dump's
// dumpCompositeType renders `<field> <format_type(atttypid, atttypmod)>`; the
// physical attrs (attlen/attbyval/attalign/attstorage/attcollation) follow the
// resolved type. Composite fields carry no per-column overrides, so the
// override-bearing columns are their defaults. attnum is 1-based. DU-002 slice 243.
//
// A field whose declared type is a user-defined enum resolves to the text
// fallback inside parseCompositeFieldType (TypeNameToOID knows only built-ins).
// Re-resolve it to the enum's dynamically-allocated pg_type OID — mirroring the
// table-column path in buildUserPGAttributeRow — so pg_dump's
// dumpCompositeType renders the field as the enum type rather than `text`. The
// physical attrs match buildUserPGTypeRowForEnum's shape (4-byte, int-aligned,
// plain-storage, non-collatable, like oid). DU-002 slice 245.
//
// An ARRAY field (`tags text[]`, `feelings mood[]`) remaps the element OID to
// the array type's OID and stamps attndims=1, mirroring the table-column array
// path: a built-in element folds through catalog.ArrayOIDForBase (e.g. text →
// _text 1009), an enum element folds to its auto-generated array OID
// (et.ArrayOID). atttypmod carries the ELEMENT typmod (computed from the base
// OID before the remap), so `amount numeric(10,2)[]` round-trips its precision.
// The array's physical layout comes from userTypeAttrsForOID(arrayOID) for
// built-ins; an enum array gets the standard varlena-array shape (-1 length,
// int-aligned, extended storage). DU-002 slice 246.
//
// A field whose declared type is a user-defined DOMAIN re-resolves to the
// domain's pg_type OID (cat.LookupDomain on the raw field-type name) with
// physical attrs from the domain's base, so pg_dump renders the field as the
// domain name rather than `text`. Scalar only. DU-002 slice 248.
//
// A field whose declared type is itself another user-defined COMPOSITE type (a
// nested composite) re-resolves to the inner composite's pg_type OID
// (cat.LookupCompositeType) with the pass-by-ref varlena layout (-1 length,
// double-aligned, extended storage), so pg_dump renders the field as
// `public.<inner>`. Scalar only. DU-002 slice 249.
func buildUserPGAttributeRowForCompositeField(cat catalog.Catalog, ct *catalog.CompositeType, field catalog.CompositeField, attnum int) Row {
	typOID, typmod, base, isArray := parseCompositeFieldType(field.ColType)
	inTypeDB := func(found func(dbOid ...uint32) bool) bool { return foundInDB(ct.DBOid, found) }
	// goopg finds domains by schema and name, the other types by name.
	schema, name := "", base
	if i := strings.LastIndexByte(base, '.'); i >= 0 {
		schema, name = base[:i], base[i+1:]
	}
	inSchema := func(ns uint32) bool {
		return schema == "" || cat.SchemaNameForOID(typeNamespace(ns)) == schema
	}
	enumOID := uint32(0)
	enumArrayOID := uint32(0)
	if cat != nil && typOID == catalog.OIDText {
		var et *catalog.EnumType
		if inTypeDB(func(db ...uint32) (ok bool) { et, ok = cat.LookupEnum(name, db...); return ok && inSchema(et.NamespaceOID) }) {
			if isArray {
				enumArrayOID = et.ArrayOID
			} else {
				typOID = et.OID
				enumOID = et.OID
			}
		}
	}
	// A field whose declared type is a user-defined DOMAIN also folds to the text
	// fallback (TypeNameToOID knows only built-ins, and the parser records the raw
	// domain name in ColType — unlike table columns, composite fields are NOT
	// resolved to the base type at CREATE TYPE). Re-resolve to the domain's
	// pg_type OID so pg_dump's format_type(atttypid, atttypmod) renders the field
	// as the domain name rather than `text`; the physical attrs follow the domain's
	// BASE type (resolved the same way as buildUserPGTypeRowForDomain), since a
	// domain stores values exactly as its base. Scalar only, mirroring the
	// table-column path. DU-002 slice 248 (cf. slice 90).
	// An ARRAY field whose element type is a user-defined DOMAIN (`f zipcode[]`)
	// also folds to the text fallback. Resolve to the domain's auto-generated
	// array pg_type OID (d.ArrayOID, synced at CREATE DOMAIN) so format_type
	// renders the field as `public.<domain>[]` rather than `text[]`; the element
	// layout follows the domain's BASE type (a domain stores values exactly as
	// its base). Mirrors the table-column domain-array path. DU-002 slice 252
	// (cf. scalar slice 248, table-column array slice 251).
	var domain *catalog.Domain
	domainArrayOID := uint32(0)
	domainArrayAttrs := userTypeAttrs{}
	if cat != nil && typOID == catalog.OIDText {
		var d *catalog.Domain
		if inTypeDB(func(db ...uint32) (ok bool) { d, ok = cat.LookupDomain(base, db...); return ok }) {
			if isArray {
				domainArrayOID = d.ArrayOID
				_, domainArrayAttrs, _ = domainStorage(d)
				domainArrayAttrs.TypCollation = domainCollation(d, domainArrayAttrs) // M0110-0001e1
			} else {
				domain = d
				typOID = d.OID
			}
		}
	}
	// A field whose declared type is itself another user-defined COMPOSITE type
	// (a nested composite) also folds to the text fallback. Re-resolve to the
	// inner composite's pg_type OID so pg_dump's format_type renders the field as
	// the composite name (`public.<inner>`) rather than `text`. A composite type
	// is a pass-by-ref varlena (typlen=-1, byval=false, double-aligned, extended
	// storage), matching buildUserPGTypeRowForComposite. Scalar only, mirroring
	// the enum/domain paths. DU-002 slice 249.
	// An array of a user-defined composite type (`addr[]`) also folds to the
	// text fallback. Resolve to the inner composite's auto-generated array
	// pg_type OID (ArrayOID, synced at CREATE TYPE) so format_type renders the
	// field as `public.<inner>[]`; the physical attrs are a standard varlena
	// array over the double-aligned composite element. DU-002 slice 250.
	nestedComposite := false
	compositeArrayOID := uint32(0)
	if cat != nil && typOID == catalog.OIDText {
		var ict *catalog.CompositeType
		if inTypeDB(func(db ...uint32) bool { ict = fieldComposite(cat, field.ColType, name, db...); return ict != nil }) {
			if isArray {
				compositeArrayOID = ict.ArrayOID
			} else {
				nestedComposite = true
				typOID = ict.OID
			}
		}
	}
	// A field whose declared type is a user-defined RANGE (or its
	// auto-generated MULTIRANGE) type also folds to the text fallback.
	// Re-resolve to the range's/multirange's pg_type OID so format_type
	// renders the field as the schema-qualified name rather than `text`.
	// Mirrors the table-column path (DU-002 slice 429 follow-up).
	rangeOID := uint32(0)
	rangeArrayOID := uint32(0)
	rangeTypeAlign := byte(0)
	if cat != nil && typOID == catalog.OIDText {
		var rt *catalog.RangeType
		if inTypeDB(func(db ...uint32) (ok bool) { rt, ok = cat.LookupRangeType(name, db...); return ok && inSchema(rt.NamespaceOID) }) {
			rangeTypeAlign = rangeAlign(rt)
			if isArray {
				rangeArrayOID = rt.ArrayOID
			} else {
				typOID = rt.OID
				rangeOID = rt.OID
			}
		} else if inTypeDB(func(db ...uint32) (ok bool) { rt, ok = cat.LookupRangeTypeByMultirangeName(name, db...); return ok && inSchema(rt.MultirangeNamespaceOID) }) {
			rangeTypeAlign = rangeAlign(rt)
			if isArray {
				rangeArrayOID = rt.MultirangeArrayOID
			} else {
				typOID = rt.MultirangeOID
				rangeOID = rt.MultirangeOID
			}
		}
	}
	attndims := int64(0)
	if isArray {
		switch {
		case enumArrayOID != 0:
			// Enum array OIDs are dynamic, so ArrayOIDForBase can't case on them.
			typOID = enumArrayOID
			attndims = 1
		case compositeArrayOID != 0:
			// Composite array OIDs are dynamic too. DU-002 slice 250.
			typOID = compositeArrayOID
			attndims = 1
		case domainArrayOID != 0:
			// Domain array OIDs are dynamic too. DU-002 slice 252.
			typOID = domainArrayOID
			attndims = 1
		case rangeArrayOID != 0:
			// Range/multirange array OIDs are dynamic too. DU-002 slice 429
			// follow-up.
			typOID = rangeArrayOID
			attndims = 1
		default:
			if aoid := catalog.ArrayOIDForBase(typOID); aoid != 0 {
				typOID = aoid
				attndims = 1
			}
		}
	}
	attrs := userTypeAttrsForOID(typOID)
	switch {
	case enumOID != 0:
		attrs = enumTypeAttrs
	case enumArrayOID != 0:
		// An enum's array type is a standard varlena array: -1 length,
		// int-aligned (matching the 4-byte enum element), extended storage.
		attrs = userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'i', TypStorage: 'x'}
	case rangeOID != 0, rangeArrayOID != 0:
		// Mirrors the table-column range/multirange case. DU-002 slice 429
		// follow-up.
		attrs = userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: rangeTypeAlign, TypStorage: 'x'}
	case compositeArrayOID != 0:
		// An array of a composite type is a standard varlena array: -1 length,
		// double-aligned (matching the double-aligned composite element),
		// extended storage. DU-002 slice 250.
		attrs = userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'd', TypStorage: 'x'}
	case domainArrayOID != 0:
		// A domain's array type is a standard varlena array: -1 length, extended
		// storage, alignment/collation matching the base element (a domain
		// inherits the base's layout, and an array's alignment equals its
		// element's). DU-002 slice 252 (cf. slice 251).
		attrs = userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: domainArrayAttrs.TypAlign, TypStorage: 'x', TypCollation: domainArrayAttrs.TypCollation}
	case domain != nil:
		// A domain inherits its base type's physical layout, resolved exactly as
		// buildUserPGTypeRowForDomain does. DU-002 slice 248.
		_, attrs, _ = domainStorage(domain)
		attrs.TypCollation = domainCollation(domain, attrs) // M0110-0001e1
	case nestedComposite:
		// A composite type is a pass-by-ref varlena: typlen=-1, not by-value,
		// double-aligned (like RECORD), extended storage. Mirrors
		// buildUserPGTypeRowForComposite. DU-002 slice 249.
		attrs = userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: 'd', TypStorage: 'x'}
	}
	// A per-field explicit collation (`a text COLLATE "C"`) shadows the field
	// type's typcollation in pg_attribute.attcollation, exactly as the
	// table-column path does (slice 188). pg_dump's dumpCompositeType reports the
	// collation only when `attcollation <> typcollation`, then re-emits a
	// `COLLATE <schema>.<name>` clause inline; echoing the type default
	// unconditionally silently dropped a declared composite-field COLLATE. Only
	// override for a collatable type (typcollation != 0) and a name that resolves
	// to a known collation OID. DU-002 slice 257.
	attCollationOID := attrs.TypCollation
	if field.Collation != "" && attrs.TypCollation != 0 {
		if oid := collationNameToOID(field.Collation); oid != 0 {
			attCollationOID = oid
		} else if im, ok := cat.(*catalog.InMemory); ok {
			// User (CREATE COLLATION) collation on a composite field — same fallback
			// as the table-column path so dumpCompositeType re-emits the COLLATE
			// clause. DU-002 slice 394.
			if oid := im.UserCollationOIDByName(field.Collation); oid != 0 {
				attCollationOID = oid
			}
		}
	}
	return Row{
		NewIntDatum(int64(ct.RelOID)),            // attrelid
		NewStringDatum(field.Name),               // attname (name)
		NewIntDatum(int64(typOID)),               // atttypid
		NewIntDatum(int64(attrs.TypLen)),         // attlen
		NewIntDatum(int64(attnum)),               // attnum (1-based)
		NewIntDatum(typmod),                      // atttypmod
		NewIntDatum(attndims),                    // attndims
		NewBoolDatum(attrs.TypByVal),             // attbyval
		NewStringDatum(string(attrs.TypAlign)),   // attalign
		NewStringDatum(string(attrs.TypStorage)), // attstorage
		NewStringDatum(""),                       // attcompression (default)
		NewBoolDatum(false),                      // attnotnull
		NewBoolDatum(false),                      // atthasdef
		NewBoolDatum(false),                      // atthasmissing
		NewStringDatum(""),                       // attidentity
		NewStringDatum(""),                       // attgenerated
		NewBoolDatum(false),                      // attisdropped
		NewBoolDatum(true),                       // attislocal
		NewIntDatum(0),                           // attinhcount
		NewIntDatum(int64(attCollationOID)),      // attcollation (type default; per-field COLLATE override, slice 257)
		NullDatum,                                // attstattarget
		NullDatum,                                // attacl
		NullDatum,                                // attoptions
		NullDatum,                                // attfdwoptions
		NullDatum,                                // attmissingval
	}
}

// pgTypeCategoryForOID returns the PG18 pg_type.typcategory single-byte code for
// a built-in base type OID, used when a domain inherits its base type's category.
// It mirrors the typcategory values in postgres/src/include/catalog/pg_type.dat.
// Unknown OIDs fall back to 'U' (TYPCATEGORY_USER). DU-002 slice 90.
func pgTypeCategoryForOID(oid uint32) byte {
	switch oid {
	case catalog.OIDBool:
		return 'B'
	case catalog.OIDInt2, catalog.OIDInt4, catalog.OIDInt8, catalog.OIDFloat4, catalog.OIDFloat8, catalog.OIDNumeric, catalog.OIDOID:
		return 'N'
	case catalog.OIDChar, catalog.OIDText, catalog.OIDBpChar, catalog.OIDVarChar, catalog.OIDName:
		return 'S'
	default:
		return 'U'
	}
}

// buildUserPGTypeRowForDomain builds a 32-column pg_type Row for a user-defined
// DOMAIN type (typtype='d'). A domain stores values physically as its base type,
// so typlen/typbyval/typalign/typstorage/typcollation are inherited from the base
// (resolved via userTypeAttrsForOID); typbasetype/typtypmod record the base so
// pg_dump's dumpDomain can render `CREATE DOMAIN <name> AS format_type(typbasetype,
// typtypmod)`. typcollation matches the base's so dumpDomain's collation CASE
// (t.typcollation <> u.typcollation) yields 0 → no spurious COLLATE clause.
// typnotnull reflects the declared NOT NULL; typdefaultbin carries the rendered
// DEFAULT expression (pg_get_expr is a pass-through in goopg) so dumpDomain
// re-emits `DEFAULT <expr>` — NULL when the domain has no default. DU-002 slice 92.
// domainCollation is the domain's typcollation (and its array type's): its
// COLLATE clause's collation, else the base type's (DefineDomain domaincoll).
// M0110-0001e1.
func domainCollation(d *catalog.Domain, attrs userTypeAttrs) uint32 {
	if d.Collation != 0 {
		return d.Collation
	}
	return attrs.TypCollation
}

func buildUserPGTypeRowForDomain(d *catalog.Domain) Row {
	baseOID := d.BaseOID
	if baseOID == 0 {
		baseOID = catalog.TypeNameToOID(d.Base.Name)
	}
	storageOID, attrs, typcategory := domainStorage(d)
	modOID := baseOID // the typmod of an array type is that of its elements
	if elem, ok := catalog.BaseOIDForArray(baseOID); ok {
		modOID = elem
	}
	typmod := pgAttTypmod(modOID, d.Base.Args)
	domIn, domOut, domRecv, domSend := pgTypeIOProcsForOID(storageOID)
	typdefaultbin := NullDatum
	if bin := d.DefaultBin(); bin != "" {
		typdefaultbin = NewStringDatum(bin)
	}
	return Row{
		NewIntDatum(int64(d.OID)),                      // oid
		NewStringDatum(d.Name),                         // typname (name type)
		NewIntDatum(int64(d.EffectiveTypeNamespace())), // typnamespace (the domain's schema, M0110-0001e2)
		NewIntDatum(int64(d.OwnerOrDefault())),         // typowner
		NewIntDatum(int64(attrs.TypLen)),               // typlen (inherit base)
		NewBoolDatum(attrs.TypByVal),                   // typbyval (inherit base)
		NewStringDatum("d"),                            // typtype = 'd' (domain)
		NewStringDatum(string(typcategory)),            // typcategory (inherit base)
		NewBoolDatum(false),                            // typispreferred
		NewBoolDatum(true),                             // typisdefined
		NewStringDatum(","),                            // typdelim
		NewIntDatum(0),                                 // typrelid
		NewIntDatum(domainTypsubscript(d.Base)),        // typsubscript: the base type's (DefineDomain)
		NewIntDatum(0),                                 // typelem
		NewIntDatum(int64(d.ArrayOID)),                 // typarray (auto-generated `_name` array type, slice 251)
		NewIntDatum(domIn),                             // typinput (base type's — DefineDomain copies them; B2.1b)
		NewIntDatum(domOut),                            // typoutput (PG's getTypeOutputInfo reads the DOMAIN row directly)
		NewIntDatum(domRecv),                           // typreceive
		NewIntDatum(domSend),                           // typsend
		NewIntDatum(0),                                 // typmodin
		NewIntDatum(0),                                 // typmodout
		NewIntDatum(domainTypanalyze(baseOID, d.Base)), // typanalyze: the base type's (DefineDomain)
		NewStringDatum(string(attrs.TypAlign)),         // typalign (inherit base)
		NewStringDatum(string(attrs.TypStorage)),       // typstorage (inherit base)
		NewBoolDatum(d.NotNull),                        // typnotnull (declared NOT NULL)
		NewIntDatum(int64(baseOID)),                    // typbasetype
		NewIntDatum(typmod),                            // typtypmod (base typmod)
		NewIntDatum(0),                                 // typndims
		NewIntDatum(int64(domainCollation(d, attrs))),  // typcollation (COLLATE clause, else the base's)
		typdefaultbin,                                  // typdefaultbin (rendered DEFAULT expr, NULL if none)
		NullDatum,                                      // typdefault: see domainTypeRow
		NullDatum,                                      // typacl (NULL)
	}
}

// domainTypeRow is the row with typdefault, the default as pg_get_expr shows it.
func domainTypeRow(ctx *Context, d *catalog.Domain) Row {
	row := buildUserPGTypeRowForDomain(d)
	bin, text := &row[len(row)-3], &row[len(row)-2]
	if bin.IsNull() {
		return row
	}
	if _, null := d.Default.(*parser.NullConst); null { // is no default
		*bin = NullDatum
		return row
	}
	if d.Base.Name == "interval" {
		*bin = NewStringDatum(catalog.FormatExprForAttrdef(labelledDefault(ctx, catalog.Column{Type: d.Base, DefaultExpr: d.Default})))
	}
	shown, ok := tableExprPrinter(ctx, nil, false).printList(bin.StringValue())
	if !ok {
		shown = bin.StringValue()
	}
	*text = NewStringDatum(displayOperators(ctx, shown))
	return row
}

// buildUserPGTypeRowForDomainArray builds the pg_type row for a domain's
// auto-generated array type (`_name`): a varlena array (typtype='b',
// typcategory='A') whose typelem points back at the domain. typalign matches the
// base type's alignment (an array's element alignment equals its element type's,
// and a domain inherits the base's), typstorage is always 'x' (extended).
// Mirrors buildUserPGTypeRowForEnumArray / buildUserPGTypeRowForCompositeArray.
// DU-002 slice 251.
func buildUserPGTypeRowForDomainArray(d *catalog.Domain) Row {
	_, attrs, _ := domainStorage(d)
	typalign := attrs.TypAlign
	return Row{
		NewIntDatum(int64(d.ArrayOID)),                 // oid
		NewStringDatum("_" + d.Name),                   // typname (array type name)
		NewIntDatum(int64(d.EffectiveTypeNamespace())), // typnamespace (the domain's schema, M0110-0001e2)
		NewIntDatum(int64(d.OwnerOrDefault())),         // typowner
		NewIntDatum(-1),                                // typlen (varlena array)
		NewBoolDatum(false),                            // typbyval
		NewStringDatum("b"),                            // typtype = 'b' (base)
		NewStringDatum("A"),                            // typcategory = TYPCATEGORY_ARRAY
		NewBoolDatum(false),                            // typispreferred
		NewBoolDatum(true),                             // typisdefined
		NewStringDatum(","),                            // typdelim
		NewIntDatum(0),                                 // typrelid
		NewIntDatum(6179),                              // typsubscript: array_subscript_handler
		NewIntDatum(int64(d.OID)),                      // typelem = the domain element type
		NewIntDatum(0),                                 // typarray
		NewIntDatum(750),                               // typinput (array_in/out/recv/send; B2.1c)
		NewIntDatum(751),                               // typoutput
		NewIntDatum(2400),                              // typreceive
		NewIntDatum(2401),                              // typsend
		NewIntDatum(0),                                 // typmodin
		NewIntDatum(0),                                 // typmodout
		NewIntDatum(3816),                              // typanalyze: array_typanalyze
		NewStringDatum(string(typalign)),               // typalign (matches base element alignment)
		NewStringDatum("x"),                            // typstorage = 'x' (extended)
		NewBoolDatum(false),                            // typnotnull
		NewIntDatum(0),                                 // typbasetype
		NewIntDatum(-1),                                // typtypmod
		NewIntDatum(0),                                 // typndims
		NewIntDatum(int64(domainCollation(d, attrs))),  // typcollation (COLLATE clause, else the base's)
		NullDatum,                                      // typdefaultbin (NULL)
		NullDatum,                                      // typdefault (NULL)
		NullDatum,                                      // typacl (NULL)
	}
}

// buildUserPGTypeRowForRange builds the pg_type row for a user-defined range
// type (typtype='r', typcategory='R'). Ranges are always varlena
// (typlen=-1), never collatable (typcollation=0 — PG's own comment: "ranges
// never have one"; the subtype's collation instead lives on pg_range.rngcollation),
// and always TOAST-extended. Alignment mirrors PG's rule in DefineRange:
// double if the subtype is double-aligned, int otherwise. typarray points at
// the auto-generated `_name` array type (buildUserPGTypeRowForRangeArray).
// DU-002 (M0110-0001).
func buildUserPGTypeRowForRange(rt *catalog.RangeType) Row {
	align := rangeAlign(rt)
	return Row{
		NewIntDatum(int64(rt.OID)),                     // oid
		NewStringDatum(rt.Name),                        // typname
		NewIntDatum(int64(typeNamespace(rt.NamespaceOID))), // typnamespace
		NewIntDatum(int64(rt.OwnerOrDefault())),        // typowner
		NewIntDatum(-1),                                // typlen (always varlena)
		NewBoolDatum(false),                            // typbyval
		NewStringDatum("r"),                            // typtype = 'r' (range)
		NewStringDatum("R"),                            // typcategory = TYPCATEGORY_RANGE
		NewBoolDatum(false),                            // typispreferred
		NewBoolDatum(true),                             // typisdefined
		NewStringDatum(","),                            // typdelim
		NewIntDatum(0),                                 // typrelid
		NewIntDatum(0),                                 // typsubscript
		NewIntDatum(0),                                 // typelem
		NewIntDatum(int64(rt.ArrayOID)),                // typarray (auto-generated `_name` array type)
		NewIntDatum(3834),                              // typinput (range_in/out/recv/send; B2.1c)
		NewIntDatum(3835),                              // typoutput
		NewIntDatum(3836),                              // typreceive
		NewIntDatum(3837),                              // typsend
		NewIntDatum(0),                                 // typmodin
		NewIntDatum(0),                                 // typmodout
		NewIntDatum(3916),                              // typanalyze: range_typanalyze
		NewStringDatum(string(align)),                  // typalign
		NewStringDatum("x"),                            // typstorage = 'x' (extended)
		NewBoolDatum(false),                            // typnotnull
		NewIntDatum(0),                                 // typbasetype
		NewIntDatum(-1),                                // typtypmod
		NewIntDatum(0),                                 // typndims
		NewIntDatum(0),                                 // typcollation (ranges never have one)
		NullDatum,                                      // typdefaultbin
		NullDatum,                                      // typdefault
		NullDatum,                                      // typacl
	}
}

// buildUserPGTypeRowForMultirange builds the pg_type row for a range type's
// auto-generated multirange type (typtype='m', typcategory='R' — matching
// PG's TypeCreate call in DefineRange, which reuses TYPCATEGORY_RANGE for the
// multirange too). Same varlena/alignment/no-collation shape as the range
// itself; typarray points at the multirange's own auto-generated `_name`
// array type (buildUserPGTypeRowForMultirangeArray). DU-002 (M0110-0001).
func buildUserPGTypeRowForMultirange(rt *catalog.RangeType) Row {
	align := rangeAlign(rt)
	return Row{
		NewIntDatum(int64(rt.MultirangeOID)),           // oid
		NewStringDatum(rt.MultirangeName),              // typname
		NewIntDatum(int64(typeNamespace(rt.MultirangeNamespaceOID))), // typnamespace
		NewIntDatum(int64(rt.OwnerOrDefault())),        // typowner
		NewIntDatum(-1),                                // typlen (always varlena)
		NewBoolDatum(false),                            // typbyval
		NewStringDatum("m"),                            // typtype = 'm' (multirange)
		NewStringDatum("R"),                            // typcategory = TYPCATEGORY_RANGE
		NewBoolDatum(false),                            // typispreferred
		NewBoolDatum(true),                             // typisdefined
		NewStringDatum(","),                            // typdelim
		NewIntDatum(0),                                 // typrelid
		NewIntDatum(0),                                 // typsubscript
		NewIntDatum(0),                                 // typelem
		NewIntDatum(int64(rt.MultirangeArrayOID)),      // typarray (auto-generated `_name` array type)
		NewIntDatum(4231),                              // typinput (multirange_in/out/recv/send; B2.1c)
		NewIntDatum(4232),                              // typoutput
		NewIntDatum(4233),                              // typreceive
		NewIntDatum(4234),                              // typsend
		NewIntDatum(0),                                 // typmodin
		NewIntDatum(0),                                 // typmodout
		NewIntDatum(4242),                              // typanalyze: multirange_typanalyze
		NewStringDatum(string(align)),                  // typalign
		NewStringDatum("x"),                            // typstorage = 'x' (extended)
		NewBoolDatum(false),                            // typnotnull
		NewIntDatum(0),                                 // typbasetype
		NewIntDatum(-1),                                // typtypmod
		NewIntDatum(0),                                 // typndims
		NewIntDatum(0),                                 // typcollation
		NullDatum,                                      // typdefaultbin
		NullDatum,                                      // typdefault
		NullDatum,                                      // typacl
	}
}

// buildUserPGTypeRowForRangeArray builds the pg_type row for a range type's
// auto-generated `_name` array type (typtype='b', typcategory='A'),
// mirroring buildUserPGTypeRowForEnumArray/buildUserPGTypeRowForCompositeArray.
// Alignment matches the range type's own alignment (an array's alignment
// equals its element's). DU-002 (M0110-0001) array-type follow-up.
func buildUserPGTypeRowForRangeArray(rt *catalog.RangeType) Row {
	align := rangeAlign(rt)
	return Row{
		NewIntDatum(int64(rt.ArrayOID)),                // oid
		NewStringDatum("_" + rt.Name),                  // typname (array type name)
		NewIntDatum(int64(typeNamespace(rt.NamespaceOID))), // typnamespace
		NewIntDatum(int64(rt.OwnerOrDefault())),        // typowner
		NewIntDatum(-1),                                // typlen (varlena array)
		NewBoolDatum(false),                            // typbyval
		NewStringDatum("b"),                            // typtype = 'b' (base)
		NewStringDatum("A"),                            // typcategory = TYPCATEGORY_ARRAY
		NewBoolDatum(false),                            // typispreferred
		NewBoolDatum(true),                             // typisdefined
		NewStringDatum(","),                            // typdelim
		NewIntDatum(0),                                 // typrelid
		NewIntDatum(6179),                              // typsubscript: array_subscript_handler
		NewIntDatum(int64(rt.OID)),                     // typelem = the range element type
		NewIntDatum(0),                                 // typarray
		NewIntDatum(750),                               // typinput (array_in/out/recv/send; B2.1c)
		NewIntDatum(751),                               // typoutput
		NewIntDatum(2400),                              // typreceive
		NewIntDatum(2401),                              // typsend
		NewIntDatum(0),                                 // typmodin
		NewIntDatum(0),                                 // typmodout
		NewIntDatum(3816),                              // typanalyze: array_typanalyze
		NewStringDatum(string(align)),                  // typalign (matches the range element's alignment)
		NewStringDatum("x"),                            // typstorage = 'x' (extended)
		NewBoolDatum(false),                            // typnotnull
		NewIntDatum(0),                                 // typbasetype
		NewIntDatum(-1),                                // typtypmod
		NewIntDatum(0),                                 // typndims
		NewIntDatum(0),                                 // typcollation
		NullDatum,                                      // typdefaultbin
		NullDatum,                                      // typdefault
		NullDatum,                                      // typacl
	}
}

// buildUserPGTypeRowForMultirangeArray builds the pg_type row for a range
// type's multirange's auto-generated `_name` array type. Same shape as
// buildUserPGTypeRowForRangeArray but keyed on the multirange's own OID/name.
// DU-002 (M0110-0001) array-type follow-up.
func buildUserPGTypeRowForMultirangeArray(rt *catalog.RangeType) Row {
	align := rangeAlign(rt)
	return Row{
		NewIntDatum(int64(rt.MultirangeArrayOID)),      // oid
		NewStringDatum("_" + rt.MultirangeName),        // typname (array type name)
		NewIntDatum(int64(typeNamespace(rt.MultirangeNamespaceOID))), // typnamespace
		NewIntDatum(int64(rt.OwnerOrDefault())),        // typowner
		NewIntDatum(-1),                                // typlen (varlena array)
		NewBoolDatum(false),                            // typbyval
		NewStringDatum("b"),                            // typtype = 'b' (base)
		NewStringDatum("A"),                            // typcategory = TYPCATEGORY_ARRAY
		NewBoolDatum(false),                            // typispreferred
		NewBoolDatum(true),                             // typisdefined
		NewStringDatum(","),                            // typdelim
		NewIntDatum(0),                                 // typrelid
		NewIntDatum(6179),                              // typsubscript: array_subscript_handler
		NewIntDatum(int64(rt.MultirangeOID)),           // typelem = the multirange element type
		NewIntDatum(0),                                 // typarray
		NewIntDatum(750),                               // typinput (array_in/out/recv/send; B2.1c)
		NewIntDatum(751),                               // typoutput
		NewIntDatum(2400),                              // typreceive
		NewIntDatum(2401),                              // typsend
		NewIntDatum(0),                                 // typmodin
		NewIntDatum(0),                                 // typmodout
		NewIntDatum(3816),                              // typanalyze: array_typanalyze
		NewStringDatum(string(align)),                  // typalign (matches the multirange element's alignment)
		NewStringDatum("x"),                            // typstorage = 'x' (extended)
		NewBoolDatum(false),                            // typnotnull
		NewIntDatum(0),                                 // typbasetype
		NewIntDatum(-1),                                // typtypmod
		NewIntDatum(0),                                 // typndims
		NewIntDatum(0),                                 // typcollation
		NullDatum,                                      // typdefaultbin
		NullDatum,                                      // typdefault
		NullDatum,                                      // typacl
	}
}

// pgAggregateColumnsPG18 mirrors internal/initdb's pgAggregateColDefs — the
// canonical PG18 pg_aggregate row layout (22 columns, matching
// FormData_pg_aggregate in postgres/src/include/catalog/pg_aggregate.h).
// Duplicated here (executor cannot import internal/initdb — import cycle,
// see pgTypeColumnsPG18 above) so CREATE AGGREGATE can write a live heap row.
// DU-002 slice 405.
func pgAggregateColumnsPG18() []catalog.Column {
	return []catalog.Column{
		{Name: "aggfnoid", Type: catalog.Type{Name: "regproc"}},
		{Name: "aggkind", Type: catalog.Type{Name: "char"}},
		{Name: "aggnumdirectargs", Type: catalog.Type{Name: "int2"}},
		{Name: "aggtransfn", Type: catalog.Type{Name: "regproc"}},
		{Name: "aggfinalfn", Type: catalog.Type{Name: "regproc"}},
		{Name: "aggcombinefn", Type: catalog.Type{Name: "regproc"}},
		{Name: "aggserialfn", Type: catalog.Type{Name: "regproc"}},
		{Name: "aggdeserialfn", Type: catalog.Type{Name: "regproc"}},
		{Name: "aggmtransfn", Type: catalog.Type{Name: "regproc"}},
		{Name: "aggminvtransfn", Type: catalog.Type{Name: "regproc"}},
		{Name: "aggmfinalfn", Type: catalog.Type{Name: "regproc"}},
		{Name: "aggfinalextra", Type: catalog.Type{Name: "bool"}},
		{Name: "aggmfinalextra", Type: catalog.Type{Name: "bool"}},
		{Name: "aggfinalmodify", Type: catalog.Type{Name: "char"}},
		{Name: "aggmfinalmodify", Type: catalog.Type{Name: "char"}},
		{Name: "aggsortop", Type: catalog.Type{Name: "oid"}},
		{Name: "aggtranstype", Type: catalog.Type{Name: "oid"}},
		{Name: "aggtransspace", Type: catalog.Type{Name: "int4"}},
		{Name: "aggmtranstype", Type: catalog.Type{Name: "oid"}},
		{Name: "aggmtransspace", Type: catalog.Type{Name: "int4"}},
		{Name: "agginitval", Type: catalog.Type{Name: "text"}},
		{Name: "aggminitval", Type: catalog.Type{Name: "text"}},
	}
}

// RoutineTypeOID is the type that the name of a type of a function or aggregate
// means.
func RoutineTypeOID(cat catalog.Catalog, name string) uint32 {
	return parsefunc.NewCatalog(cat).StoredTypeOID(name)
}

// AggregateTypeOID is RoutineTypeOID, 0 without a type.
func AggregateTypeOID(cat catalog.Catalog, name string) uint32 {
	if name == "" {
		return 0
	}
	return RoutineTypeOID(cat, name)
}

// aggFinalModifyChar maps a parsed FINALFUNC_MODIFY token to the
// pg_aggregate.aggfinalmodify char PostgreSQL stores (AGGMODIFY_* in
// postgres/src/include/catalog/pg_aggregate.h). Unspecified defaults to
// AGGMODIFY_READ_ONLY ('r'), PG's default for a normal (non-ordered-set)
// aggregate (DefineAggregate's defaultfinalmodify).
func AggFinalModifyChar(s string) string {
	switch strings.ToLower(s) {
	case "read_write":
		return "w"
	case "shareable":
		return "s"
	default:
		return "r"
	}
}

// buildUserPGAggregateRow builds the pg_aggregate heap row for a CREATE
// AGGREGATE. DU-002 slice 405.
func buildUserPGAggregateRow(ctx *Context, agg *catalog.UserAggregate) Row {
	text := func(s *string) Datum {
		if s == nil {
			return NullDatum
		}
		return NewStringDatum(*s)
	}
	return Row{
		NewIntDatum(int64(agg.OID)),      // aggfnoid
		NewStringDatum(agg.KindChar()),   // aggkind
		NewIntDatum(int64(agg.NumDirectArgs)), // aggnumdirectargs
		NewIntDatum(int64(agg.SFuncOID)),        // aggtransfn
		NewIntDatum(int64(agg.FinalFuncOID)),    // aggfinalfn
		NewIntDatum(int64(agg.CombineFuncOID)),  // aggcombinefn
		NewIntDatum(int64(agg.SerialFuncOID)),   // aggserialfn
		NewIntDatum(int64(agg.DeserialFuncOID)), // aggdeserialfn
		NewIntDatum(int64(agg.MSFuncOID)),       // aggmtransfn
		NewIntDatum(int64(agg.MInvFuncOID)),     // aggminvtransfn
		NewIntDatum(int64(agg.MFinalFuncOID)),   // aggmfinalfn
		NewBoolDatum(agg.FinalFuncExtra),        // aggfinalextra
		NewBoolDatum(agg.MFinalFuncExtra),       // aggmfinalextra
		NewStringDatum(AggFinalModifyChar(agg.FinalFuncModify)),    // aggfinalmodify
		NewStringDatum(AggFinalModifyChar(agg.MFinalFuncModify)),   // aggmfinalmodify
		NewIntDatum(int64(agg.SortOp)),                             // aggsortop
		NewIntDatum(int64(RoutineTypeOID(ctx.Catalog, agg.SType))), // aggtranstype
		NewIntDatum(agg.SSpace),                                    // aggtransspace
		NewIntDatum(int64(AggregateTypeOID(ctx.Catalog, agg.MSType))), // aggmtranstype
		NewIntDatum(agg.MSSpace), // aggmtransspace
		text(agg.InitCond),       // agginitval
		text(agg.MInitCond),      // aggminitval
	}
}

// PGClassFrozenIDs returns the pg_class relfrozenxid / relminmxid a new
// relation of relkind starts with. PostgreSQL sets them only for relkinds with
// a table access method — RELKIND_HAS_TABLE_AM (pg_class.h): 'r', 't', 'm' —
// through table_relation_set_new_filelocator (heap_create, catalog/heap.c);
// every other relkind (indexes, sequences, views, composite types, foreign and
// partitioned tables/indexes) keeps InvalidTransactionId / InvalidMultiXactId.
// A valid value on a storage-less relation trips PG's
// Assert(!TransactionIdIsValid(relfrozenxid)) when autovacuum or VACUUM
// recomputes datfrozenxid (vac_update_datfrozenxid, commands/vacuum.c) on a
// goopg directory (M0149-0001g slice 5).
func PGClassFrozenIDs(relkind string) (int64, int64) {
	switch relkind {
	case "r", "t", "m":
		return minFrozenXID, minFrozenMXID
	}
	return 0, 0
}

// userRelACLDatum is pg_class.relacl for a user relation: NULL while no
// privilege has been granted away (PG's acldefault), otherwise the ACL goopg's
// store materializes, as a PG-native aclitem[]. Never the empty array: an
// explicit empty ACL denies even the owner on a PG node (M0149-0001g slice 12).
func userRelACLDatum(cat catalog.Catalog, tbl *catalog.Table) Datum {
	im, ok := underlyingInMemory(cat)
	if !ok {
		return NullDatum
	}
	return storedACLDatum(im, catalog.ObjectACLKey(tbl.DBOid, tbl.OID))
}

// domainTypanalyze is the typanalyze DefineDomain copies from the base type
// (typecmds.c: analyzeProcedure = baseType->typanalyze): array_typanalyze for
// an array base, range_typanalyze / multirange_typanalyze for the built-in
// range and multirange types, ts_typanalyze for tsvector, 0 otherwise.
// M0149-0001h1a15.
func domainTypanalyze(baseOID uint32, base catalog.Type) int64 {
	if base.IsArray {
		return 3816
	}
	switch baseOID {
	case 3904, 3906, 3908, 3910, 3912, 3926:
		return 3916
	case 4451, 4532, 4533, 4534, 4535, 4536:
		return 4242
	case 3614:
		return 3688
	}
	return 0
}

// domainTypsubscript is the typsubscript DefineDomain copies from the base
// type (subscriptProcedure = baseType->typsubscript): array_subscript_handler
// for an array base. M0149-0001h1a15.
func domainTypsubscript(base catalog.Type) int64 {
	if base.IsArray {
		return 6179
	}
	return 0
}

// catalogRelfilenodeForIndex is relfilenode for an index's pg_class row: 0
// for a partitioned index (no storage), its file (FileOID) otherwise.
func catalogRelfilenodeForIndex(idx *catalog.Index) uint32 {
	n, _ := strconv.ParseUint(catalog.RelfilenodeForRelkind(catalog.IndexRelkind(idx), idx.FileOID()), 10, 32)
	return uint32(n)
}

// indexOwnerOID is an index's pg_class.relowner: its table's owner
// (index_create). M0149-0001h1a28.
func indexOwnerOID(cat catalog.Catalog, idx *catalog.Index) int64 {
	if idx != nil && idx.Table != nil {
		return int64(idx.Table.OwnerOID())
	}
	return bootstrapSuperuserOID
}

// fieldComposite is the composite type of a field, base being its name without
// the schema: CREATE TYPE's or a relation's row type.
func fieldComposite(cat catalog.Catalog, spelled, base string, dbOid ...uint32) *catalog.CompositeType {
	schema := ""
	if i := strings.LastIndexByte(spelled, '.'); i >= 0 {
		schema = strings.TrimSpace(spelled[:i])
	}
	if ct := cat.LookupCompositeType(base, dbOid...); ct != nil &&
		(schema == "" || cat.SchemaNameForOID(typeNamespace(ct.NamespaceOID)) == schema) {
		return ct
	}
	if base, _ = depTypeRef(base); base == "text" {
		return nil
	}
	if tbl, ok := cat.LookupTable(parser.ObjectName{Schema: schema, Name: base}, dbOid...); ok && tbl.RowTypeOID != 0 {
		return &catalog.CompositeType{Name: tbl.Name, OID: tbl.RowTypeOID, ArrayOID: tbl.RowTypeOID - 1}
	}
	return nil
}
