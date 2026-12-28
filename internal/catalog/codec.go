// Package catalog — on-disk codec for system catalog heap rows.
//
// This file provides three thin row types (PGClassRow, PGAttributeRow,
// PGTypeRow) and their binary encode/decode helpers.  The on-disk format
// matches executor.EncodeRow / executor.DecodeRowInto so a standard
// SeqScan on pg_class / pg_attribute / pg_type sees the correct values
// without special-casing the system catalogs.
//
// Format per column (identical to executor/codec.go):
//
//	1 null-flag byte (0 = present, 1 = NULL)
//	If not null:
//	  int4  → 4 bytes, big-endian uint32
//	  bool  → 1 byte  (1 = true, 0 = false)
//	  text  → 4-byte big-endian uint32 length + raw UTF-8 bytes
//
// See docs/design/0030-0001-system-catalog-heap-substrate.md (Phase 2).
package catalog

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"strconv"
	"strings"
)

const (
	pgNameDataLen            = 64
	pgClassFixedPartSize     = 144
	pgAttributeFixedPartSize = 100
	pgClassOffOID            = 0
	pgClassOffRelName        = 4
	pgClassOffRelNamespace   = 68
	pgClassOffRelOwner       = 80 // relowner (M0146-0162)
	pgClassOffRelAm          = 84 // relam (M0110-0001d)
	pgClassOffRelFileNode    = 88
	pgClassOffRelTablespace  = 92
	pgClassOffRelIsShared    = 117
	pgClassOffRelPersistence = 118
	pgClassOffRelKind        = 119
	pgClassOffRelNAtts       = 120
	pgClassOffRelRowSecurity = 127 // relrowsecurity, then relforcerowsecurity (M0149-0122)
	pgClassOffRelIsPopulated = 129 // relispopulated (02e item A)
	pgClassOffRelReplIdent   = 130 // relreplident (M0149-0080h)
	pgClassOffRelFrozenXID   = 136 // relfrozenxid, relminmxid
	pgAttributeOffRelID      = 0
	pgAttributeOffName       = 4
	pgAttributeOffTypID      = 68
	pgAttributeOffNum        = 74
	pgAttributeOffTypMod     = 76
	pgAttributeOffStorage    = 84
	pgAttributeOffCompress   = 85
	pgAttributeOffNotNull    = 86
	pgAttributeOffHasDef     = 87
	pgAttributeOffHasMissing = 88
	pgAttributeOffIdentity   = 89
	pgAttributeOffGenerated  = 90
	pgAttributeOffIsDropped  = 91
	pgAttributeOffIsLocal    = 92
	pgAttributeOffCollation  = 96
)

// Namespace OIDs — matching upstream's bootstrap constants.
const (
	PGCatalogNamespaceOID uint32 = 11   // pg_catalog schema
	PublicNamespaceOID    uint32 = 2200 // public schema
)

// Built-in type OIDs from postgres/src/include/catalog/pg_type.h.
// Extended in M0030-0005 to cover all types that pgoTypeOIDFor handled.
const (
	OIDBool        uint32 = 16
	OIDBytea       uint32 = 17
	OIDInt8        uint32 = 20
	OIDInt2        uint32 = 21
	OIDInt4        uint32 = 23
	OIDText        uint32 = 25
	OIDOID         uint32 = 26
	OIDFloat4      uint32 = 700
	OIDFloat8      uint32 = 701
	OIDDate        uint32 = 1082
	OIDTime        uint32 = 1083
	OIDTimeTZ      uint32 = 1266
	OIDTimestamp   uint32 = 1114
	OIDTimestampTZ uint32 = 1184
	OIDBpChar      uint32 = 1042
	// OIDChar is the single-byte internal "char" type (typname "char", OID 18),
	// distinct from bpchar (1042). It shares the spelling "char" in declared
	// column types; the parser only forces a length arg ([1], i.e. bpchar(1))
	// on the unquoted `char` form — a quoted `"char"` arrives as name "char"
	// with no args, which buildUserPGAttributeRow remaps to this OID so the
	// column round-trips through pg_dump as "char". DU-002 slice 87.
	OIDChar     uint32 = 18
	OIDVarChar  uint32 = 1043
	OIDNumeric  uint32 = 1700
	OIDUUID     uint32 = 2950
	OIDJSON     uint32 = 114
	OIDJsonb    uint32 = 3802
	OIDJsonpath uint32 = 4072
	// DU-002 slice 85: refcursor is a varlena cursor-name reference (typstorage
	// 'x', no typmod), so format_type renders the bare `refcursor`.
	OIDRefcursor uint32 = 1790
	OIDInterval  uint32 = 1186
	// DU-002 slice 71: the network-address family. All are seeded in pg_type
	// (see initdb/pg_type_seed_data.go) so a PG standby can resolve the OIDs.
	// None carry a typmod, so format_type renders the bare type name.
	OIDInet     uint32 = 869
	OIDCidr     uint32 = 650
	OIDMacaddr  uint32 = 829
	OIDMacaddr8 uint32 = 774
	// DU-002 slice 72: the geometric family. All are seeded in pg_type (see
	// initdb/pg_type_seed_data.go) so a PG standby can resolve the OIDs. None
	// carry a typmod, so format_type renders the bare type name.
	OIDPoint   uint32 = 600
	OIDLseg    uint32 = 601
	OIDPath    uint32 = 602
	OIDBox     uint32 = 603
	OIDPolygon uint32 = 604
	OIDLine    uint32 = 628
	OIDCircle  uint32 = 718
	// DU-002 slice 73: the full-text-search family. Both are seeded in pg_type
	// (see initdb/pg_type_seed_data.go) so a PG standby can resolve the OIDs.
	// Neither carries a typmod, so format_type renders the bare type name.
	OIDTsvector uint32 = 3614
	OIDTsquery  uint32 = 3615
	// DU-002 slice 74: xml and money. Both are seeded in pg_type (see
	// initdb/pg_type_seed_data.go) so a PG standby can resolve the OIDs. Neither
	// carries a typmod, so format_type renders the bare type name.
	OIDXML   uint32 = 142
	OIDMoney uint32 = 790
	// DU-002 slice 75: bit and varbit (bit varying). Both are seeded in pg_type
	// (see initdb/pg_type_seed_data.go) so a PG standby can resolve the OIDs.
	// Both carry a typmod (the bit length, stored raw with no VARHDRSZ), so
	// format_type renders `bit(n)` / `bit varying(n)`.
	OIDBit    uint32 = 1560
	OIDVarbit uint32 = 1562
	// DU-002 slice 76: pg_lsn (the WAL log-sequence-number type). Seeded in
	// pg_type (see initdb/pg_type_seed_data.go) so a PG standby can resolve the
	// OID. It is an 8-byte by-value type with no typmod, so format_type renders
	// the bare type name.
	OIDPgLsn uint32 = 3220
	// DU-002 slice 77: the snapshot types. txid_snapshot is the legacy
	// (pre-PG13) txid-based snapshot type; pg_snapshot is its xid8-based
	// successor. Both are seeded in pg_type (see initdb/pg_type_seed_data.go)
	// so a PG standby can resolve the OIDs. Both are varlena with no typmod, so
	// format_type renders the bare type name.
	OIDTxidSnapshot uint32 = 2970
	OIDPgSnapshot   uint32 = 5038
	// DU-002 slice 78: xid8 (the 64-bit full transaction-id type, the element
	// of pg_snapshot). Seeded in pg_type (see initdb/pg_type_seed_data.go) so a
	// PG standby can resolve the OID. It is an 8-byte by-value type with no
	// typmod, so format_type renders the bare type name.
	OIDXid8 uint32 = 5069
	// DU-002 slice 79: the transaction/tuple identifier types. tid is the 6-byte
	// tuple identifier (block,offset); xid is the 32-bit transaction id; cid is
	// the 32-bit command id. All three are seeded in pg_type (see
	// initdb/pg_type_seed_data.go) so a PG standby can resolve the OIDs. None
	// carry a typmod, so format_type renders the bare type name.
	OIDTid uint32 = 27
	OIDXid uint32 = 28
	OIDCid uint32 = 29
	// DU-002 slice 80: the OID-reference ("reg*") family. Each is a 4-byte
	// by-value alias for oid whose I/O function resolves the referenced object's
	// name; declared as a column type they round-trip like oid. All are seeded in
	// pg_type (see initdb/pg_type_seed_data.go) so a PG standby can resolve the
	// OIDs. None carry a typmod, so format_type renders the bare type name.
	OIDRegproc       uint32 = 24
	OIDRegprocedure  uint32 = 2202
	OIDRegoper       uint32 = 2203
	OIDRegoperator   uint32 = 2204
	OIDRegclass      uint32 = 2205
	OIDRegtype       uint32 = 2206
	OIDRegconfig     uint32 = 3734
	OIDRegdictionary uint32 = 3769
	OIDRegnamespace  uint32 = 4089
	OIDRegrole       uint32 = 4096
	OIDRegcollation  uint32 = 4191
	// OIDInternal is the "internal" pseudo-type (pg_type.h) — the conventional
	// aggregate transition-state type for accumulators too complex to
	// represent as a plain SQL value (e.g. numeric_avg_accum). Seeded in
	// pg_type at 2281 (initdb/pg_type_seed_data.go); TypeNameToOID previously
	// had no case for it, so `stype = internal` silently fell back to
	// OIDText(25) and `aggtranstype::regtype` rendered "text" instead of
	// "internal" (create_aggregate.sql, M0134-0108).
	OIDInternal uint32 = 2281
	// DU-002 slice 81: the legacy OID/int2 vector types. int2vector is a
	// space-separated list of int2 (used internally for pg_index.indkey);
	// oidvector a space-separated list of oid (pg_proc.proargtypes). Both are
	// declarable column types — format_type renders the bare names "int2vector"/
	// "oidvector" (NOT "smallint[]"/"oid[]"; those are the genuine _int2/_oid
	// array types 1005/1028). Seeded in pg_type (initdb/pg_type_seed_data.go) so a
	// PG standby can resolve the OIDs; neither carries a typmod.
	OIDInt2vector uint32 = 22
	OIDOidvector  uint32 = 30
	// DU-002 slice 82: name (the 64-byte fixed-length identifier type, used
	// internally for catalog name columns relname/attname/typname). Declarable
	// as a column type; format_type renders the bare name "name". Seeded in
	// pg_type (initdb/pg_type_seed_data.go) so a PG standby can resolve the OID.
	// It carries no typmod. ("char" — OID 18, the 1-byte internal char distinct
	// from char/bpchar — is deferred: the parser folds both quoted "char" and
	// bare char to ct.Name="char", so disambiguating the two needs a parser
	// change, not just a codec entry.)
	OIDName uint32 = 19
	// DU-002 slice 86: aclitem (the access-control-list item type, used
	// internally for catalog *acl columns like pg_class.relacl). Declarable as a
	// column type; format_type renders the bare name "aclitem". Seeded in pg_type
	// (initdb/pg_type_seed_data.go) so a PG standby can resolve the OID. It carries
	// no typmod (typlen 16, typbyval f, typalign 'd', typstorage 'p').
	OIDAclitem uint32 = 1033

	// Array (_typename) OIDs for the element types goopg currently supports as
	// array columns. These mirror pg_type.typarray for int2/int4/int8/text/
	// bool/numeric/float8/date/timestamp and are the OIDs format_type renders as
	// `smallint[]`/`integer[]`/`bigint[]`/`text[]`/`boolean[]`/`numeric[]`/
	// `double precision[]`/`date[]`/`timestamp without time zone[]`. DU-002 slice
	// 62 (int2/int4/int8/text); slice 63 added bool/numeric; slice 64 added
	// float8/date/timestamp; slice 65 added float4/time/timestamptz.
	OIDArrayBool        uint32 = 1000
	OIDArrayBytea       uint32 = 1001
	OIDArrayInt2        uint32 = 1005
	OIDArrayInt4        uint32 = 1007
	OIDArrayText        uint32 = 1009
	OIDArrayInt8        uint32 = 1016
	OIDArrayNumeric     uint32 = 1231
	OIDArrayFloat8      uint32 = 1022
	OIDArrayDate        uint32 = 1182
	OIDArrayTimestamp   uint32 = 1115
	OIDArrayFloat4      uint32 = 1021
	OIDArrayTime        uint32 = 1183
	OIDArrayTimeTZ      uint32 = 1270
	OIDArrayTimestampTZ uint32 = 1185
	OIDArrayUUID        uint32 = 2951
	// DU-002 slice 68: the remaining simple scalar-backed array types.
	// _varchar/_bpchar carry the element typmod onto the array (like _numeric);
	// _oid has no typmod. format_type renders these as `character varying[]`,
	// `character[]`, and `oid[]`.
	OIDArrayVarChar uint32 = 1015
	OIDArrayBpChar  uint32 = 1014
	// OIDArrayChar is _char (1002), the array peer of the single-byte "char"
	// type (18). format_type renders it `"char"[]`. DU-002 slice 87.
	OIDArrayChar uint32 = 1002
	OIDArrayOID  uint32 = 1028
	// DU-002 slice 69: the JSON family. json/jsonb are varlena with no typmod,
	// so format_type renders these arrays as the bare `json[]` / `jsonb[]`.
	OIDArrayJSON  uint32 = 199
	OIDArrayJsonb uint32 = 3807
	// DU-002 slice 84: jsonpath. _jsonpath is varlena with no typmod, so
	// format_type renders the array as the bare `jsonpath[]`.
	OIDArrayJsonpath uint32 = 4073
	// DU-002 slice 85: refcursor. _refcursor is varlena with no typmod, so
	// format_type renders the array as the bare `refcursor[]`.
	OIDArrayRefcursor uint32 = 2201
	// DU-002 slice 70: interval. _interval carries the element typmod onto the
	// array (interval fields/precision), but a bare `interval[]` column has
	// typmod -1, so format_type renders it as the bare `interval[]`.
	OIDArrayInterval uint32 = 1187
	// DU-002 slice 71: the network-address array types. None carry a typmod, so
	// format_type renders the bare element name with a [] suffix.
	OIDArrayInet     uint32 = 1041
	OIDArrayCidr     uint32 = 651
	OIDArrayMacaddr  uint32 = 1040
	OIDArrayMacaddr8 uint32 = 775
	// DU-002 slice 72: the geometric array types. None carry a typmod, so
	// format_type renders the bare element name with a [] suffix.
	OIDArrayPoint   uint32 = 1017
	OIDArrayLseg    uint32 = 1018
	OIDArrayPath    uint32 = 1019
	OIDArrayBox     uint32 = 1020
	OIDArrayPolygon uint32 = 1027
	OIDArrayLine    uint32 = 629
	OIDArrayCircle  uint32 = 719
	// DU-002 slice 73: the full-text-search array types. Neither carries a
	// typmod, so format_type renders the bare element name with a [] suffix.
	OIDArrayTsvector uint32 = 3643
	OIDArrayTsquery  uint32 = 3645
	// DU-002 slice 74: the xml and money array types. Neither carries a typmod,
	// so format_type renders the bare element name with a [] suffix.
	OIDArrayXML   uint32 = 143
	OIDArrayMoney uint32 = 791
	// DU-002 slice 75: the bit and varbit array types. Both carry the element
	// typmod (bit length) onto the array, so format_type renders the element with
	// its typmod and re-appends [] (e.g. `bit(8)[]`, `bit varying(8)[]`).
	OIDArrayBit    uint32 = 1561
	OIDArrayVarbit uint32 = 1563
	// DU-002 slice 76: the pg_lsn array type. pg_lsn has no typmod, so
	// format_type renders the bare element name with a [] suffix.
	OIDArrayPgLsn uint32 = 3221
	// DU-002 slice 77: the snapshot array types. Neither carries a typmod, so
	// format_type renders the bare element name with a [] suffix.
	OIDArrayTxidSnapshot uint32 = 2949
	OIDArrayPgSnapshot   uint32 = 5039
	// DU-002 slice 78: the xid8 array type. xid8 has no typmod, so format_type
	// renders the bare element name with a [] suffix.
	OIDArrayXid8 uint32 = 271
	// DU-002 slice 79: the tid/xid/cid array types. None carry a typmod, so
	// format_type renders the bare element name with a [] suffix.
	OIDArrayTid uint32 = 1010
	OIDArrayXid uint32 = 1011
	OIDArrayCid uint32 = 1012
	// DU-002 slice 80: the OID-reference ("reg*") array types. None carry a
	// typmod, so format_type renders the bare element name with a [] suffix.
	OIDArrayRegproc       uint32 = 1008
	OIDArrayRegprocedure  uint32 = 2207
	OIDArrayRegoper       uint32 = 2208
	OIDArrayRegoperator   uint32 = 2209
	OIDArrayRegclass      uint32 = 2210
	OIDArrayRegtype       uint32 = 2211
	OIDArrayRegconfig     uint32 = 3735
	OIDArrayRegdictionary uint32 = 3770
	OIDArrayRegnamespace  uint32 = 4090
	OIDArrayRegrole       uint32 = 4097
	OIDArrayRegcollation  uint32 = 4192
	// DU-002 slice 81: the int2vector/oidvector array types (_int2vector 1006 /
	// _oidvector 1013). Neither carries a typmod, so format_type renders the bare
	// element name with a [] suffix ("int2vector[]"/"oidvector[]").
	OIDArrayInt2vector uint32 = 1006
	OIDArrayOidvector  uint32 = 1013
	// DU-002 slice 82: the name array type (_name 1003). No typmod, so
	// format_type renders the bare element name with a [] suffix ("name[]").
	OIDArrayName uint32 = 1003
	// DU-002 slice 86: the aclitem array type (_aclitem 1034). No typmod, so
	// format_type renders the bare element name with a [] suffix ("aclitem[]").
	OIDArrayAclitem uint32 = 1034
)

// ArrayOIDForBase returns the canonical array (_typename) OID for a base scalar
// OID, or 0 when goopg has no array OID mapped for that base type. Mirrors the
// pg_type.typarray column for the four element types goopg currently supports as
// array columns (int2/int4/int8/text). DU-002 slice 62.
func ArrayOIDForBase(baseOID uint32) uint32 {
	switch baseOID {
	case OIDBool:
		return OIDArrayBool
	case OIDBytea:
		return OIDArrayBytea
	case OIDInt2:
		return OIDArrayInt2
	case OIDInt4:
		return OIDArrayInt4
	case OIDInt8:
		return OIDArrayInt8
	case OIDText:
		return OIDArrayText
	case OIDNumeric:
		return OIDArrayNumeric
	case OIDFloat8:
		return OIDArrayFloat8
	case OIDDate:
		return OIDArrayDate
	case OIDTimestamp:
		return OIDArrayTimestamp
	case OIDFloat4:
		return OIDArrayFloat4
	case OIDTime:
		return OIDArrayTime
	case OIDTimeTZ:
		return OIDArrayTimeTZ
	case OIDTimestampTZ:
		return OIDArrayTimestampTZ
	case OIDUUID:
		return OIDArrayUUID
	case OIDVarChar:
		return OIDArrayVarChar
	case OIDBpChar:
		return OIDArrayBpChar
	case OIDOID:
		return OIDArrayOID
	case OIDName:
		return OIDArrayName
	case OIDJSON:
		return OIDArrayJSON
	case OIDJsonb:
		return OIDArrayJsonb
	case OIDJsonpath:
		return OIDArrayJsonpath
	case OIDRefcursor:
		return OIDArrayRefcursor
	case OIDInterval:
		return OIDArrayInterval
	case OIDInet:
		return OIDArrayInet
	case OIDCidr:
		return OIDArrayCidr
	case OIDMacaddr:
		return OIDArrayMacaddr
	case OIDMacaddr8:
		return OIDArrayMacaddr8
	case OIDPoint:
		return OIDArrayPoint
	case OIDLseg:
		return OIDArrayLseg
	case OIDPath:
		return OIDArrayPath
	case OIDBox:
		return OIDArrayBox
	case OIDPolygon:
		return OIDArrayPolygon
	case OIDLine:
		return OIDArrayLine
	case OIDCircle:
		return OIDArrayCircle
	case OIDTsvector:
		return OIDArrayTsvector
	case OIDTsquery:
		return OIDArrayTsquery
	case OIDXML:
		return OIDArrayXML
	case OIDMoney:
		return OIDArrayMoney
	case OIDBit:
		return OIDArrayBit
	case OIDVarbit:
		return OIDArrayVarbit
	case OIDPgLsn:
		return OIDArrayPgLsn
	case OIDTxidSnapshot:
		return OIDArrayTxidSnapshot
	case OIDPgSnapshot:
		return OIDArrayPgSnapshot
	case OIDXid8:
		return OIDArrayXid8
	case OIDTid:
		return OIDArrayTid
	case OIDXid:
		return OIDArrayXid
	case OIDCid:
		return OIDArrayCid
	case OIDRegproc:
		return OIDArrayRegproc
	case OIDRegprocedure:
		return OIDArrayRegprocedure
	case OIDRegoper:
		return OIDArrayRegoper
	case OIDRegoperator:
		return OIDArrayRegoperator
	case OIDRegclass:
		return OIDArrayRegclass
	case OIDRegtype:
		return OIDArrayRegtype
	case OIDRegconfig:
		return OIDArrayRegconfig
	case OIDRegdictionary:
		return OIDArrayRegdictionary
	case OIDRegnamespace:
		return OIDArrayRegnamespace
	case OIDRegrole:
		return OIDArrayRegrole
	case OIDRegcollation:
		return OIDArrayRegcollation
	case OIDInt2vector:
		return OIDArrayInt2vector
	case OIDOidvector:
		return OIDArrayOidvector
	case OIDAclitem:
		return OIDArrayAclitem
	case OIDChar:
		return OIDArrayChar
	}
	for arr, elem := range builtinRangeArrayOIDs {
		if elem == baseOID {
			return arr // M0149-0099
		}
	}
	return 0
}

// BaseOIDForArray is the inverse of ArrayOIDForBase: it maps a known array OID
// back to its element scalar OID, returning ok=false for non-array OIDs. Used by
// the heap loader to reconstruct an array column's catalog.Type on restart.
// DU-002 slice 62.
func BaseOIDForArray(oid uint32) (uint32, bool) {
	switch oid {
	case OIDArrayBool:
		return OIDBool, true
	case OIDArrayBytea:
		return OIDBytea, true
	case OIDArrayInt2:
		return OIDInt2, true
	case OIDArrayInt4:
		return OIDInt4, true
	case OIDArrayInt8:
		return OIDInt8, true
	case OIDArrayText:
		return OIDText, true
	case OIDArrayNumeric:
		return OIDNumeric, true
	case OIDArrayFloat8:
		return OIDFloat8, true
	case OIDArrayDate:
		return OIDDate, true
	case OIDArrayTimestamp:
		return OIDTimestamp, true
	case OIDArrayFloat4:
		return OIDFloat4, true
	case OIDArrayTime:
		return OIDTime, true
	case OIDArrayTimeTZ:
		return OIDTimeTZ, true
	case OIDArrayTimestampTZ:
		return OIDTimestampTZ, true
	case OIDArrayUUID:
		return OIDUUID, true
	case OIDArrayVarChar:
		return OIDVarChar, true
	case OIDArrayBpChar:
		return OIDBpChar, true
	case OIDArrayOID:
		return OIDOID, true
	case OIDArrayName:
		return OIDName, true
	case OIDArrayJSON:
		return OIDJSON, true
	case OIDArrayJsonb:
		return OIDJsonb, true
	case OIDArrayJsonpath:
		return OIDJsonpath, true
	case OIDArrayRefcursor:
		return OIDRefcursor, true
	case OIDArrayInterval:
		return OIDInterval, true
	case OIDArrayInet:
		return OIDInet, true
	case OIDArrayCidr:
		return OIDCidr, true
	case OIDArrayMacaddr:
		return OIDMacaddr, true
	case OIDArrayMacaddr8:
		return OIDMacaddr8, true
	case OIDArrayPoint:
		return OIDPoint, true
	case OIDArrayLseg:
		return OIDLseg, true
	case OIDArrayPath:
		return OIDPath, true
	case OIDArrayBox:
		return OIDBox, true
	case OIDArrayPolygon:
		return OIDPolygon, true
	case OIDArrayLine:
		return OIDLine, true
	case OIDArrayCircle:
		return OIDCircle, true
	case OIDArrayTsvector:
		return OIDTsvector, true
	case OIDArrayTsquery:
		return OIDTsquery, true
	case OIDArrayXML:
		return OIDXML, true
	case OIDArrayMoney:
		return OIDMoney, true
	case OIDArrayBit:
		return OIDBit, true
	case OIDArrayVarbit:
		return OIDVarbit, true
	case OIDArrayPgLsn:
		return OIDPgLsn, true
	case OIDArrayTxidSnapshot:
		return OIDTxidSnapshot, true
	case OIDArrayPgSnapshot:
		return OIDPgSnapshot, true
	case OIDArrayXid8:
		return OIDXid8, true
	case OIDArrayTid:
		return OIDTid, true
	case OIDArrayXid:
		return OIDXid, true
	case OIDArrayCid:
		return OIDCid, true
	case OIDArrayRegproc:
		return OIDRegproc, true
	case OIDArrayRegprocedure:
		return OIDRegprocedure, true
	case OIDArrayRegoper:
		return OIDRegoper, true
	case OIDArrayRegoperator:
		return OIDRegoperator, true
	case OIDArrayRegclass:
		return OIDRegclass, true
	case OIDArrayRegtype:
		return OIDRegtype, true
	case OIDArrayRegconfig:
		return OIDRegconfig, true
	case OIDArrayRegdictionary:
		return OIDRegdictionary, true
	case OIDArrayRegnamespace:
		return OIDRegnamespace, true
	case OIDArrayRegrole:
		return OIDRegrole, true
	case OIDArrayRegcollation:
		return OIDRegcollation, true
	case OIDArrayInt2vector:
		return OIDInt2vector, true
	case OIDArrayOidvector:
		return OIDOidvector, true
	case OIDArrayAclitem:
		return OIDAclitem, true
	case OIDArrayChar:
		return OIDChar, true
	}
	if elem, ok := builtinRangeArrayOIDs[oid]; ok {
		return elem, true // M0149-0099
	}
	return 0, false
}

// PGClassRow is the v0 on-disk shape of one pg_class tuple.
// Only the subset of columns needed to reconstruct the in-memory
// catalog state is stored; the full upstream shape is deferred.
type PGClassRow struct {
	OID          uint32 // oid
	RelName      string // relname
	RelNamespace uint32 // relnamespace (schema OID)
	RelKind      string // relkind: 'r'=table,'i'=index,'v'=view,'S'=seq
	RelNAtts     int32  // relnatts
	RelFileNode  uint32 // relfilenode (0 for virtual / view)
	// RelTablespace holds pg_class.reltablespace (0 = database default).
	// Only DecodePGClassPhysicalRow populates this (the fixed-offset
	// PG18-canonical layout); the legacy simple encoding decoded by
	// DecodePGClassRow predates tablespaces and always leaves it 0.
	// M0122-0007 tablespace-restart-durability follow-up.
	RelTablespace  uint32
	RelPersistence string // relpersistence: 'p'=permanent
	RelIsShared    bool   // relisshared
	// RelIsPopulated holds pg_class.relispopulated (matview populated state; true
	// for every non-matview relation). Only DecodePGClassPhysicalRow populates it
	// (byte 129 of the fixed part); the legacy DecodePGClassRow leaves it false,
	// so callers must guard reload use on the physical path. 02e item A.
	RelIsPopulated bool
	// RelFrozenXID and RelMinMXID: DecodePGClassPhysicalRow only.
	RelFrozenXID, RelMinMXID uint32
	// RelReplIdent holds pg_class.relreplident ('d', 'f', 'n' or 'i'). Only
	// DecodePGClassPhysicalRow populates it. M0149-0080h.
	RelReplIdent string
	// RelRowSecurity and RelForceRowSecurity are pg_class.relrowsecurity and
	// relforcerowsecurity. Only DecodePGClassPhysicalRow populates them.
	// M0149-0122.
	RelRowSecurity      bool
	RelForceRowSecurity bool
	// RelOwner is pg_class.relowner. Only DecodePGClassPhysicalRow populates
	// it. M0146-0162.
	RelOwner uint32
	// RelAm is pg_class.relam (physical decoder only; 0 from the legacy
	// path). M0110-0001d restores an explicit table AM from it.
	RelAm uint32
	// RelOptions holds the pg_class.reloptions text[] external literal (e.g.
	// "{fillfactor=70}"), or "" when absent/NULL. Neither DecodePGClassRow
	// nor DecodePGClassPhysicalRow populate this (reloptions is a varlena
	// column past the fixed-offset prefix they decode); initdb's
	// loadUserTablesFromHeap fills it in via executor.DecodeRowIntoMctxPGTuple
	// (the general PG-tuple decoder) and feeds it to ApplyTableReloptions.
	// M0119-0004.
	RelOptions string
	// RelPartBound is pg_class.relpartbound — a partition's bound, held
	// as FormatPartitionBound text; "" for a non-partition. Decoded on
	// the reload path only (M0149-0061k).
	RelPartBound string
	// RelType is pg_class.reltype (the relation's rowtype), filled by
	// loadUserTablesFromHeap's full decode. M0149-0001h1a34.
	RelType uint32
	// RelOfType is pg_class.reloftype (a typed table's composite type),
	// filled the same way.
	RelOfType uint32
	// RelToastRelid is reltoastrelid (attnum 14): the table's TOAST
	// relation. Read from the full PG18 decode. M0149-0029c.
	RelToastRelid uint32
}

// PGAttributeRow is the v0 on-disk shape of one pg_attribute tuple.
type PGAttributeRow struct {
	AttRelID     uint32 // attrelid (owning relation OID)
	AttName      string // attname
	AttTypID     uint32 // atttypid (pg_type OID)
	AttNum       int32  // attnum (1-based)
	AttNotNull   bool   // attnotnull
	AttIsDropped bool   // attisdropped
	// AttIdentity is attidentity (0, 'a' ALWAYS, 'd' BY DEFAULT). Decoded
	// only by the PG-physical DecodePGAttributeRow (B1.3b — the sequence
	// reload restores IdentityColumn/IdentityAlways from it, replacing the
	// retired kind-65 IdentityKind marker).
	AttIdentity byte
	// AttGenerated is attgenerated (0, 's' STORED, 'v' VIRTUAL), decoded by the
	// PG-physical decoder only. M0149-0100.
	AttGenerated byte
	// AttTypMod is atttypmod — the type modifier (e.g. 29 for varchar(25),
	// encoding the declared length + VARHDRSZ). Decoded only by the
	// PG-physical decoder; the legacy encoder/decoder does not carry it.
	// M0119-0010.
	AttTypMod int32
	AttNDims  int16 // attndims, likewise
	// AttHasMissing is atthasmissing, decoded by the PG-physical decoder only.
	AttHasMissing bool
	AttHasDef     bool // atthasdef, likewise
	AttStorage    byte // attstorage, likewise
	AttCompress   byte // attcompression, likewise
	AttInherited  bool // not attislocal, likewise
	// MissingVal is the attmissingval array's bytes, "" for none; filled by
	// loadUserTablesFromHeap's full decode. P0-E32.
	MissingVal string
	// AttCollation is attcollation, decoded by the PG-physical decoder only.
	AttCollation uint32
	// StatTarget, Options and FDWOptions are attstattarget, attoptions and
	// attfdwoptions, filled like MissingVal; the options are array literals.
	StatTarget          *int
	Options, FDWOptions string
}

// PGTypeRow is the v0 on-disk shape of one pg_type tuple.
type PGTypeRow struct {
	OID          uint32 // oid
	TypName      string // typname
	TypNamespace uint32 // typnamespace
	TypLen       int32  // typlen (-1 = variable)
	TypByVal     bool   // typbyval (passed by value)
	TypType      string // typtype: 'b'=base, 'c'=composite, etc.
	TypCategory  string // typcategory
}

// PGClassColumns returns the column schema for pg_class heap rows.
// The column types must stay in sync with EncodePGClassRow /
// DecodePGClassRow so executor.DecodeRowInto reads them correctly.
func PGClassColumns() []Column {
	return []Column{
		{Name: "oid", Type: Type{Name: "int4"}, Ordinal: 0},
		{Name: "relname", Type: Type{Name: "text"}, Ordinal: 1},
		{Name: "relnamespace", Type: Type{Name: "int4"}, Ordinal: 2},
		{Name: "relkind", Type: Type{Name: "text"}, Ordinal: 3},
		{Name: "relnatts", Type: Type{Name: "int4"}, Ordinal: 4},
		{Name: "relfilenode", Type: Type{Name: "int4"}, Ordinal: 5},
		{Name: "relpersistence", Type: Type{Name: "text"}, Ordinal: 6},
		{Name: "relisshared", Type: Type{Name: "bool"}, Ordinal: 7},
	}
}

// PGAttributeColumns returns the column schema for pg_attribute heap rows.
// Matches the 25-column layout written by initdb.pgAttrColDefs. The physical
// heap encoding follows this column order, so the schema must agree with it
// for the executor's decoder to read correct values.
//
// M0131-S14.1: the order is now byte-for-byte PG18-canonical
// (postgres/src/include/catalog/pg_attribute.h FormData_pg_attribute) —
// attstattarget sits at #21, between attcollation and attacl, and attcacheoff
// is absent because PG18 removed it from the catalog. An earlier revision
// appended attstattarget LAST on the theory that its canonical position was #4
// (true of PG16 and earlier, NOT of PG18, which moved it after attcollation in
// upstream commit "Make attstattarget nullable"), so the tail read
// attacl/attoptions/attfdwoptions/attmissingval/attstattarget where PG18 reads
// attstattarget/attacl/attoptions/attfdwoptions/attmissingval.
//
// That was invisible for as long as all five were NULL — the null bitmap is
// identical under either permutation when every bit is clear — but a hosted
// real PostgreSQL decodes goopg's rows with its own compiled struct, so a
// single non-NULL member of the group (an `ALTER COLUMN … SET STATISTICS`
// writes attstattarget) made PG read that value as attacl. Reordering costs
// nothing physically: attstattarget is a nullable pass-by-value int2, so no
// fixed-width byte offset moves, the bitmap stays 4 bytes and t_hoff stays 32,
// which is why DecodePGAttributePhysicalRow's hardcoded offsets for
// attrelid/attname/atttypid/attnum/attnotnull/attisdropped are untouched.
func PGAttributeColumns() []Column {
	cols := []Column{
		{Name: "attrelid", Type: Type{Name: "oid"}},
		{Name: "attname", Type: Type{Name: "name"}},
		{Name: "atttypid", Type: Type{Name: "oid"}},
		{Name: "attlen", Type: Type{Name: "int2"}},
		{Name: "attnum", Type: Type{Name: "int2"}},
		{Name: "atttypmod", Type: Type{Name: "int4"}},
		{Name: "attndims", Type: Type{Name: "int2"}},
		{Name: "attbyval", Type: Type{Name: "bool"}},
		{Name: "attalign", Type: Type{Name: "char"}},
		{Name: "attstorage", Type: Type{Name: "char"}},
		{Name: "attcompression", Type: Type{Name: "char"}},
		{Name: "attnotnull", Type: Type{Name: "bool"}},
		{Name: "atthasdef", Type: Type{Name: "bool"}},
		{Name: "atthasmissing", Type: Type{Name: "bool"}},
		{Name: "attidentity", Type: Type{Name: "char"}},
		{Name: "attgenerated", Type: Type{Name: "char"}},
		{Name: "attisdropped", Type: Type{Name: "bool"}},
		{Name: "attislocal", Type: Type{Name: "bool"}},
		{Name: "attinhcount", Type: Type{Name: "int2"}},
		{Name: "attcollation", Type: Type{Name: "oid"}},
		{Name: "attstattarget", Type: Type{Name: "int2"}},
		// attacl is a PG-native _aclitem array (OID 1034), not text: a column GRANT
		// stores it as a binary ArrayType blob that the seqscan/index-scan ACL hook
		// decodes to canonical aclitemout text on read (mirrors pg_type.typacl).
		// Declaring it text made the physical decoder hand the raw blob back as a
		// KindString, which pg_dump could not parse. M0119-0004-ACLHEAP.
		{Name: "attacl", Type: Type{Name: "aclitem[]"}},
		{Name: "attoptions", Type: Type{Name: "text[]"}},
		{Name: "attfdwoptions", Type: Type{Name: "text[]"}},
		// attmissingval is PG's `anyarray` (OID 2277) — a one-element
		// ArrayType written by StoreAttrMissingVal, not a text varlena.
		// Sibling of executor.pgAttributeColumnsPG18 and initdb.pgAttrColDefs;
		// all three must agree or the fast-default value decodes as garbage.
		// M0131-S14.2.
		{Name: "attmissingval", Type: Type{Name: "anyarray"}},
	}
	for i := range cols {
		cols[i].Ordinal = i
	}
	return cols
}

// PGTypeColumns returns the column schema for pg_type heap rows.
func PGTypeColumns() []Column {
	// Full 32-column PG18-canonical schema matching pgTypeColDefs() in initdb.
	// Expanded from 7 to 32 columns (M0097-0146) so SeqScan can correctly
	// decode the physical rows written by bootstrapPgTypeTuples and
	// syncEnumTypeToCatalogHeap. Column order and types match the
	// FormData_pg_type struct (postgres/src/include/catalog/pg_type.h).
	return []Column{
		{Name: "oid", Type: Type{Name: "oid"}, Ordinal: 0},
		{Name: "typname", Type: Type{Name: "name"}, Ordinal: 1},
		{Name: "typnamespace", Type: Type{Name: "oid"}, Ordinal: 2},
		{Name: "typowner", Type: Type{Name: "oid"}, Ordinal: 3},
		{Name: "typlen", Type: Type{Name: "int2"}, Ordinal: 4},
		{Name: "typbyval", Type: Type{Name: "bool"}, Ordinal: 5},
		{Name: "typtype", Type: Type{Name: "char"}, Ordinal: 6},
		{Name: "typcategory", Type: Type{Name: "char"}, Ordinal: 7},
		{Name: "typispreferred", Type: Type{Name: "bool"}, Ordinal: 8},
		{Name: "typisdefined", Type: Type{Name: "bool"}, Ordinal: 9},
		{Name: "typdelim", Type: Type{Name: "char"}, Ordinal: 10},
		{Name: "typrelid", Type: Type{Name: "oid"}, Ordinal: 11},
		{Name: "typsubscript", Type: Type{Name: "regproc"}, Ordinal: 12},
		{Name: "typelem", Type: Type{Name: "oid"}, Ordinal: 13},
		{Name: "typarray", Type: Type{Name: "oid"}, Ordinal: 14},
		{Name: "typinput", Type: Type{Name: "regproc"}, Ordinal: 15},
		{Name: "typoutput", Type: Type{Name: "regproc"}, Ordinal: 16},
		{Name: "typreceive", Type: Type{Name: "regproc"}, Ordinal: 17},
		{Name: "typsend", Type: Type{Name: "regproc"}, Ordinal: 18},
		{Name: "typmodin", Type: Type{Name: "regproc"}, Ordinal: 19},
		{Name: "typmodout", Type: Type{Name: "regproc"}, Ordinal: 20},
		{Name: "typanalyze", Type: Type{Name: "regproc"}, Ordinal: 21},
		{Name: "typalign", Type: Type{Name: "char"}, Ordinal: 22},
		{Name: "typstorage", Type: Type{Name: "char"}, Ordinal: 23},
		{Name: "typnotnull", Type: Type{Name: "bool"}, Ordinal: 24},
		{Name: "typbasetype", Type: Type{Name: "oid"}, Ordinal: 25},
		{Name: "typtypmod", Type: Type{Name: "int4"}, Ordinal: 26},
		{Name: "typndims", Type: Type{Name: "int4"}, Ordinal: 27},
		{Name: "typcollation", Type: Type{Name: "oid"}, Ordinal: 28},
		{Name: "typdefaultbin", Type: Type{Name: "pg_node_tree"}, Ordinal: 29},
		{Name: "typdefault", Type: Type{Name: "text"}, Ordinal: 30},
		{Name: "typacl", Type: Type{Name: "aclitem[]"}, Ordinal: 31},
	}
}

// --- Encode functions ---

// EncodePGClassRow serialises r into the executor-compatible binary format.
func EncodePGClassRow(r PGClassRow) []byte {
	var b []byte
	b = appendInt4Col(b, int32(r.OID))
	b = appendVarlenCol(b, r.RelName)
	b = appendInt4Col(b, int32(r.RelNamespace))
	b = appendVarlenCol(b, r.RelKind)
	b = appendInt4Col(b, r.RelNAtts)
	b = appendInt4Col(b, int32(r.RelFileNode))
	b = appendVarlenCol(b, r.RelPersistence)
	b = appendBoolCol(b, r.RelIsShared)
	return b
}

// EncodePGAttributeRow serialises r into the executor-compatible format.
func EncodePGAttributeRow(r PGAttributeRow) []byte {
	var b []byte
	b = appendInt4Col(b, int32(r.AttRelID))
	b = appendVarlenCol(b, r.AttName)
	b = appendInt4Col(b, int32(r.AttTypID))
	b = appendInt4Col(b, r.AttNum)
	b = appendBoolCol(b, r.AttNotNull)
	b = appendBoolCol(b, r.AttIsDropped)
	return b
}

// EncodePGTypeRow serialises r into the executor-compatible format.
func EncodePGTypeRow(r PGTypeRow) []byte {
	var b []byte
	b = appendInt4Col(b, int32(r.OID))
	b = appendVarlenCol(b, r.TypName)
	b = appendInt4Col(b, int32(r.TypNamespace))
	b = appendInt4Col(b, r.TypLen)
	b = appendBoolCol(b, r.TypByVal)
	b = appendVarlenCol(b, r.TypType)
	b = appendVarlenCol(b, r.TypCategory)
	return b
}

// --- Decode functions ---

// DecodePGClassRow parses the binary data produced by EncodePGClassRow.
func DecodePGClassRow(data []byte) (PGClassRow, error) {
	var r PGClassRow
	var off int
	var err error

	var v int32
	v, off, err = nextInt4(data, off)
	if err != nil {
		return r, fmt.Errorf("pg_class.oid: %w", err)
	}
	r.OID = uint32(v)

	r.RelName, off, err = nextVarlen(data, off)
	if err != nil {
		return r, fmt.Errorf("pg_class.relname: %w", err)
	}

	v, off, err = nextInt4(data, off)
	if err != nil {
		return r, fmt.Errorf("pg_class.relnamespace: %w", err)
	}
	r.RelNamespace = uint32(v)

	r.RelKind, off, err = nextVarlen(data, off)
	if err != nil {
		return r, fmt.Errorf("pg_class.relkind: %w", err)
	}

	r.RelNAtts, off, err = nextInt4(data, off)
	if err != nil {
		return r, fmt.Errorf("pg_class.relnatts: %w", err)
	}

	v, off, err = nextInt4(data, off)
	if err != nil {
		return r, fmt.Errorf("pg_class.relfilenode: %w", err)
	}
	r.RelFileNode = uint32(v)

	r.RelPersistence, off, err = nextVarlen(data, off)
	if err != nil {
		return r, fmt.Errorf("pg_class.relpersistence: %w", err)
	}

	r.RelIsShared, _, err = nextBool(data, off)
	if err != nil {
		return r, fmt.Errorf("pg_class.relisshared: %w", err)
	}

	return r, nil
}

// DecodePGClassPhysicalRow parses the fixed-layout PostgreSQL heap tuple data
// for pg_class. Only the non-null fixed fields needed by loadUserTablesFromHeap
// are decoded.
func DecodePGClassPhysicalRow(data []byte) (PGClassRow, error) {
	var r PGClassRow
	if len(data) < pgClassFixedPartSize {
		return r, fmt.Errorf("pg_class physical row too short: len=%d", len(data))
	}
	relName := decodePGName(data[pgClassOffRelName : pgClassOffRelName+pgNameDataLen])
	if relName == "" {
		return r, fmt.Errorf("pg_class.relname: empty")
	}
	relIsShared, err := decodePGBool(data[pgClassOffRelIsShared], "pg_class.relisshared")
	if err != nil {
		return r, err
	}
	relPersistence := string([]byte{data[pgClassOffRelPersistence]})
	if relPersistence != "p" && relPersistence != "u" && relPersistence != "t" {
		return r, fmt.Errorf("pg_class.relpersistence: invalid %q", relPersistence)
	}
	relKind := string([]byte{data[pgClassOffRelKind]})
	switch relKind {
	case "r", "i", "S", "t", "v", "m", "c", "f", "p", "I":
	default:
		return r, fmt.Errorf("pg_class.relkind: invalid %q", relKind)
	}
	relNAtts := int32(int16(binary.LittleEndian.Uint16(data[pgClassOffRelNAtts : pgClassOffRelNAtts+2])))
	if relNAtts < 0 {
		return r, fmt.Errorf("pg_class.relnatts: invalid %d", relNAtts)
	}
	// relispopulated (byte 129, inside the length-checked fixed part). 02e item A.
	relIsPopulated, err := decodePGBool(data[pgClassOffRelIsPopulated], "pg_class.relispopulated")
	if err != nil {
		return r, err
	}
	r = PGClassRow{
		OID:            binary.LittleEndian.Uint32(data[pgClassOffOID : pgClassOffOID+4]),
		RelName:        relName,
		RelNamespace:   binary.LittleEndian.Uint32(data[pgClassOffRelNamespace : pgClassOffRelNamespace+4]),
		RelKind:        relKind,
		RelNAtts:       relNAtts,
		RelFileNode:    binary.LittleEndian.Uint32(data[pgClassOffRelFileNode : pgClassOffRelFileNode+4]),
		RelTablespace:  binary.LittleEndian.Uint32(data[pgClassOffRelTablespace : pgClassOffRelTablespace+4]),
		RelPersistence: relPersistence,
		RelIsShared:    relIsShared,
		RelIsPopulated: relIsPopulated,
		RelReplIdent:   string([]byte{data[pgClassOffRelReplIdent]}),
		RelFrozenXID:   binary.LittleEndian.Uint32(data[pgClassOffRelFrozenXID:]),
		RelMinMXID:     binary.LittleEndian.Uint32(data[pgClassOffRelFrozenXID+4:]),

		RelRowSecurity:      data[pgClassOffRelRowSecurity] != 0,
		RelForceRowSecurity: data[pgClassOffRelRowSecurity+1] != 0,

		RelOwner: binary.LittleEndian.Uint32(data[pgClassOffRelOwner : pgClassOffRelOwner+4]),
		RelAm:    binary.LittleEndian.Uint32(data[pgClassOffRelAm : pgClassOffRelAm+4]),
	}
	return r, nil
}

// DecodePGAttributeRow parses the binary data produced by EncodePGAttributeRow.
func DecodePGAttributeRow(data []byte) (PGAttributeRow, error) {
	var r PGAttributeRow
	var off int
	var err error

	var v int32
	v, off, err = nextInt4(data, off)
	if err != nil {
		return r, fmt.Errorf("pg_attribute.attrelid: %w", err)
	}
	r.AttRelID = uint32(v)

	r.AttName, off, err = nextVarlen(data, off)
	if err != nil {
		return r, fmt.Errorf("pg_attribute.attname: %w", err)
	}

	v, off, err = nextInt4(data, off)
	if err != nil {
		return r, fmt.Errorf("pg_attribute.atttypid: %w", err)
	}
	r.AttTypID = uint32(v)

	r.AttNum, off, err = nextInt4(data, off)
	if err != nil {
		return r, fmt.Errorf("pg_attribute.attnum: %w", err)
	}

	r.AttNotNull, off, err = nextBool(data, off)
	if err != nil {
		return r, fmt.Errorf("pg_attribute.attnotnull: %w", err)
	}

	r.AttIsDropped, _, err = nextBool(data, off)
	if err != nil {
		return r, fmt.Errorf("pg_attribute.attisdropped: %w", err)
	}

	return r, nil
}

// DecodePGAttributePhysicalRow parses the fixed-layout PostgreSQL heap tuple
// data for pg_attribute. Only the fixed fields needed to recover user columns
// are decoded.
func DecodePGAttributePhysicalRow(data []byte) (PGAttributeRow, error) {
	var r PGAttributeRow
	if len(data) < pgAttributeFixedPartSize {
		return r, fmt.Errorf("pg_attribute physical row too short: len=%d", len(data))
	}
	attName := decodePGName(data[pgAttributeOffName : pgAttributeOffName+pgNameDataLen])
	if attName == "" {
		return r, fmt.Errorf("pg_attribute.attname: empty")
	}
	attNotNull, err := decodePGBool(data[pgAttributeOffNotNull], "pg_attribute.attnotnull")
	if err != nil {
		return r, err
	}
	attIsDropped, err := decodePGBool(data[pgAttributeOffIsDropped], "pg_attribute.attisdropped")
	if err != nil {
		return r, err
	}
	attNum := int32(int16(binary.LittleEndian.Uint16(data[pgAttributeOffNum : pgAttributeOffNum+2])))
	if attNum == 0 {
		return r, fmt.Errorf("pg_attribute.attnum: invalid 0")
	}
	attHasMissing, err := decodePGBool(data[pgAttributeOffHasMissing], "pg_attribute.atthasmissing")
	if err != nil {
		return r, err
	}
	r = PGAttributeRow{
		AttHasMissing: attHasMissing,
		AttHasDef:     data[pgAttributeOffHasDef] != 0,
		AttStorage:    data[pgAttributeOffStorage],
		AttCompress:   data[pgAttributeOffCompress],
		AttInherited:  data[pgAttributeOffIsLocal] == 0,

		AttRelID:     binary.LittleEndian.Uint32(data[pgAttributeOffRelID : pgAttributeOffRelID+4]),
		AttName:      attName,
		AttTypID:     binary.LittleEndian.Uint32(data[pgAttributeOffTypID : pgAttributeOffTypID+4]),
		AttNum:       attNum,
		AttNotNull:   attNotNull,
		AttIsDropped: attIsDropped,
		AttIdentity:  data[pgAttributeOffIdentity],
		AttGenerated: data[pgAttributeOffGenerated],
		AttTypMod:    int32(binary.LittleEndian.Uint32(data[pgAttributeOffTypMod : pgAttributeOffTypMod+4])),
		AttNDims:     int16(binary.LittleEndian.Uint16(data[pgAttributeOffTypMod+4:])),
		AttCollation: binary.LittleEndian.Uint32(data[pgAttributeOffCollation : pgAttributeOffCollation+4]),
	}
	if !r.AttIsDropped && r.AttTypID == 0 {
		return r, fmt.Errorf("pg_attribute.atttypid: invalid 0")
	}
	return r, nil
}

// DecodePGTypeRow parses the binary data produced by EncodePGTypeRow.
func DecodePGTypeRow(data []byte) (PGTypeRow, error) {
	var r PGTypeRow
	var off int
	var err error

	var v int32
	v, off, err = nextInt4(data, off)
	if err != nil {
		return r, fmt.Errorf("pg_type.oid: %w", err)
	}
	r.OID = uint32(v)

	r.TypName, off, err = nextVarlen(data, off)
	if err != nil {
		return r, fmt.Errorf("pg_type.typname: %w", err)
	}

	v, off, err = nextInt4(data, off)
	if err != nil {
		return r, fmt.Errorf("pg_type.typnamespace: %w", err)
	}
	r.TypNamespace = uint32(v)

	r.TypLen, off, err = nextInt4(data, off)
	if err != nil {
		return r, fmt.Errorf("pg_type.typlen: %w", err)
	}

	r.TypByVal, off, err = nextBool(data, off)
	if err != nil {
		return r, fmt.Errorf("pg_type.typbyval: %w", err)
	}

	r.TypType, off, err = nextVarlen(data, off)
	if err != nil {
		return r, fmt.Errorf("pg_type.typtype: %w", err)
	}

	r.TypCategory, _, err = nextVarlen(data, off)
	if err != nil {
		return r, fmt.Errorf("pg_type.typcategory: %w", err)
	}

	return r, nil
}

// DecodePGTypePhysicalRow parses the fixed-layout PostgreSQL heap tuple data
// for pg_type. Only the fields present in PGTypeRow are decoded.
func DecodePGTypePhysicalRow(data []byte) (PGTypeRow, error) {
	const pgTypeMinSize = 81 // to reach typcategory at offset 80
	var r PGTypeRow
	if len(data) < pgTypeMinSize {
		return r, fmt.Errorf("pg_type physical row too short: len=%d", len(data))
	}
	r.OID = binary.LittleEndian.Uint32(data[0:4])
	// typname: 64-byte NameData at offset 4, null-terminated
	end := bytes.IndexByte(data[4:68], 0)
	if end < 0 {
		end = 64
	}
	r.TypName = string(data[4 : 4+end])
	r.TypNamespace = binary.LittleEndian.Uint32(data[68:72])
	// typowner at 72 (4 bytes): skip
	r.TypLen = int32(int16(binary.LittleEndian.Uint16(data[76:78])))
	r.TypByVal = data[78] != 0
	r.TypType = string(data[79:80])
	r.TypCategory = string(data[80:81])
	return r, nil
}

// --- Encoding helpers ---

// appendInt4Col appends a not-null int4 column: 1 null byte (0) + 4 big-endian bytes.
func appendInt4Col(b []byte, v int32) []byte {
	b = append(b, 0) // not null
	var tmp [4]byte
	binary.BigEndian.PutUint32(tmp[:], uint32(v))
	return append(b, tmp[:]...)
}

// appendBoolCol appends a not-null bool column: 1 null byte (0) + 1 value byte.
func appendBoolCol(b []byte, v bool) []byte {
	b = append(b, 0) // not null
	if v {
		return append(b, 1)
	}
	return append(b, 0)
}

// appendVarlenCol appends a not-null text column:
// 1 null byte (0) + 4-byte big-endian length + raw UTF-8 bytes.
func appendVarlenCol(b []byte, s string) []byte {
	b = append(b, 0) // not null
	raw := []byte(s)
	var tmp [4]byte
	binary.BigEndian.PutUint32(tmp[:], uint32(len(raw)))
	b = append(b, tmp[:]...)
	return append(b, raw...)
}

// --- Decoding helpers (return value, new-offset, error) ---

func nextInt4(data []byte, off int) (int32, int, error) {
	if off >= len(data) {
		return 0, off, fmt.Errorf("truncated at offset %d", off)
	}
	nullByte := data[off]
	off++
	if nullByte != 0 {
		return 0, off, fmt.Errorf("unexpected null flag %d", nullByte)
	}
	if off+4 > len(data) {
		return 0, off, fmt.Errorf("truncated int4 at offset %d", off)
	}
	v := int32(binary.BigEndian.Uint32(data[off : off+4]))
	return v, off + 4, nil
}

func nextBool(data []byte, off int) (bool, int, error) {
	if off >= len(data) {
		return false, off, fmt.Errorf("truncated at offset %d", off)
	}
	nullByte := data[off]
	off++
	if nullByte != 0 {
		return false, off, fmt.Errorf("unexpected null flag %d", nullByte)
	}
	if off >= len(data) {
		return false, off, fmt.Errorf("truncated bool at offset %d", off)
	}
	return data[off] != 0, off + 1, nil
}

func nextVarlen(data []byte, off int) (string, int, error) {
	if off >= len(data) {
		return "", off, fmt.Errorf("truncated at offset %d", off)
	}
	nullByte := data[off]
	off++
	if nullByte != 0 {
		return "", off, fmt.Errorf("unexpected null flag %d", nullByte)
	}
	if off+4 > len(data) {
		return "", off, fmt.Errorf("truncated varlen length at offset %d", off)
	}
	sz := int(binary.BigEndian.Uint32(data[off : off+4]))
	off += 4
	if off+sz > len(data) {
		return "", off, fmt.Errorf("truncated varlen value at offset %d (len=%d)", off, sz)
	}
	s := string(data[off : off+sz])
	return s, off + sz, nil
}

func decodePGName(raw []byte) string {
	end := bytes.IndexByte(raw, 0)
	if end < 0 {
		end = len(raw)
	}
	return string(raw[:end])
}

func decodePGBool(v byte, field string) (bool, error) {
	switch v {
	case 0:
		return false, nil
	case 1:
		return true, nil
	default:
		return false, fmt.Errorf("%s: invalid bool %d", field, v)
	}
}

// PGIndexRow holds the fields from pg_index needed for catalog recovery.
type PGIndexRow struct {
	IndexRelid          uint32   // indexrelid
	IndRelid            uint32   // indrelid (owning table OID)
	IndNAtts            int16    // indnatts (key columns + INCLUDE columns)
	IndNKeyAtts         int16    // indnkeyatts (key columns only; the rest of IndKey is INCLUDE columns)
	IndKey              []int16  // attnum values: key columns first, then INCLUDE columns
	IndIsUnique         bool     // indisunique
	IndNullsNotDistinct bool     // indnullsnotdistinct
	IndIsPrimary        bool     // indisprimary
	IndIsReplIdent      bool     // indisreplident (M0149-0080h)
	IndIsClustered      bool     // indisclustered (M0149-0122)
	IndIsValid          bool     // indisvalid (M0148-0001c3a8a)
	IndCheckXmin        bool     // indcheckxmin
	IndIsReady          bool     // indisready (M0148-0001c3a8a)
	IndCollation        []uint32 // per-key-column indcollation OIDs (M0122-0006 follow-up 3)
	IndClass            []uint32 // per-key-column indclass (opclass) OIDs (M0122-0006 follow-up 3)
	IndOption           []int16  // per-key ASC/DESC + NULLS FIRST/LAST bitmask (INDOPTION_DESC=0x1, INDOPTION_NULLS_FIRST=0x2)
	IndHasExprs         bool     // true if indexprs is non-NULL (expression index)
	IndExprs            string   // indexprs's deparsed expression SQL text (goopg stores pg_node_tree columns as SQL text; see IndexExprsText)
	IndHasPred          bool     // true if indpred is non-NULL (partial index)
	IndPred             string   // indpred's WHERE-clause SQL text (goopg stores pg_node_tree columns as SQL text; see column_defaults_recovery.go)
}

const (
	// pgIndexFixedSize is the byte length of the fixed-width prefix of a
	// pg_index physical heap tuple up to (and including) the padding byte
	// before indkey. Layout: indexrelid[4] + indrelid[4] + indnatts[2] +
	// indnkeyatts[2] + 11 bool fields[11] + 1 pad = 24 bytes.
	pgIndexFixedSize              = 24
	pgIndexOffIndexRelid          = 0
	pgIndexOffIndRelid            = 4
	pgIndexOffIndNAtts            = 8
	pgIndexOffIndNKeyAtts         = 10
	pgIndexOffIndIsUnique         = 12
	pgIndexOffIndNullsNotDistinct = 13
	pgIndexOffIndIsPrimary        = 14
	pgIndexOffIndIsClustered      = 17
	pgIndexOffIndIsValid          = 18
	pgIndexOffIndCheckXmin        = 19
	pgIndexOffIndIsReady          = 20
	pgIndexOffIndIsReplIdent      = 22
	// indkey int2vector starts at offset 24 after the 1-byte alignment pad.
	pgIndexOffIndKey = 24
)

// DecodePGIndexPhysicalRow decodes the PG18 physical on-disk format of a
// pg_index tuple. Only the fields needed for catalog recovery are extracted.
// The int2vector indkey blob is decoded to extract attnum values.
func DecodePGIndexPhysicalRow(data, bitmap []byte) (PGIndexRow, error) {
	var r PGIndexRow
	if len(data) < pgIndexFixedSize {
		return r, fmt.Errorf("pg_index physical row too short: len=%d", len(data))
	}
	r.IndexRelid = binary.LittleEndian.Uint32(data[pgIndexOffIndexRelid : pgIndexOffIndexRelid+4])
	r.IndRelid = binary.LittleEndian.Uint32(data[pgIndexOffIndRelid : pgIndexOffIndRelid+4])
	r.IndNAtts = int16(binary.LittleEndian.Uint16(data[pgIndexOffIndNAtts : pgIndexOffIndNAtts+2]))
	r.IndNKeyAtts = int16(binary.LittleEndian.Uint16(data[pgIndexOffIndNKeyAtts : pgIndexOffIndNKeyAtts+2]))
	r.IndIsUnique = data[pgIndexOffIndIsUnique] != 0
	r.IndNullsNotDistinct = data[pgIndexOffIndNullsNotDistinct] != 0
	r.IndIsPrimary = data[pgIndexOffIndIsPrimary] != 0
	r.IndIsReplIdent = data[pgIndexOffIndIsReplIdent] != 0
	r.IndIsClustered = data[pgIndexOffIndIsClustered] != 0
	r.IndIsValid = data[pgIndexOffIndIsValid] != 0
	r.IndCheckXmin = data[pgIndexOffIndCheckXmin] != 0
	r.IndIsReady = data[pgIndexOffIndIsReady] != 0

	// Decode indkey int2vector (ArrayType varlena) at fixed offset 24.
	// int2VectorBytes layout: vl_len_[4] + ndim[4] + dataoff[4] +
	// elemtype[4] + dims[4] + lbounds[4] = 24-byte header, then n*2 data.
	const vectorHdrSize = 24
	if len(data) < pgIndexOffIndKey+vectorHdrSize {
		return r, fmt.Errorf("pg_index: indkey varlena header truncated")
	}
	blob := data[pgIndexOffIndKey:]
	n := int(binary.LittleEndian.Uint32(blob[16:20])) // dims[0]
	if n < 0 || n > 1024 {
		return r, fmt.Errorf("pg_index: indkey element count out of range: %d", n)
	}
	needed := vectorHdrSize + 2*n
	if len(blob) < needed {
		return r, fmt.Errorf("pg_index: indkey data truncated (need %d got %d)", needed, len(blob))
	}
	r.IndKey = make([]int16, n)
	for i := range r.IndKey {
		r.IndKey[i] = int16(binary.LittleEndian.Uint16(blob[vectorHdrSize+2*i : vectorHdrSize+2*i+2]))
	}

	// indcollation, indclass, and indoption follow indkey as three more
	// 4-byte-aligned varlena columns (oidvector, oidvector, int2vector —
	// see pgIndexColumnsPG18). indcollation/indclass carry the per-key
	// collation/opclass OIDs (M0122-0006 follow-up 3 — previously skipped
	// over here, so a checkpointed restart always lost
	// idx.ColOpClasses/ColCollations even though the heap row carried the
	// real OIDs). indoption carries the per-key ASC/DESC + NULLS
	// FIRST/LAST ordering (INDOPTION_DESC=0x1, INDOPTION_NULLS_FIRST=0x2)
	// — without decoding it, an index's declared column ordering silently
	// reverted to all-ascending on every restart (M0122-0006). Any decode
	// failure below is treated as "field unavailable" rather than a hard
	// error, since the fields already decoded above remain valid on their
	// own.
	// Vectors always carry 4-byte headers (pgInt2VectorBytes /
	// pgOIDVectorBytes emit total<<2), so the peek below agrees with
	// nominal align on encoder-produced bytes — uniform with the text
	// tails, and a future short-header writer desynchronises loudly
	// (misread) rather than silently (skipped).
	off := AttAlignPointer(data, pgIndexOffIndKey+needed, 4, true)
	if collOIDs, newOff, ok := decodePGIndexOIDVector(data, off); ok {
		r.IndCollation = collOIDs
		off = newOff
	} else {
		return r, nil
	}
	if classOIDs, newOff, ok := decodePGIndexOIDVector(data, off); ok {
		r.IndClass = classOIDs
		off = newOff
	} else {
		return r, nil
	}
	if len(data) < off+vectorHdrSize {
		return r, nil
	}
	optBlob := data[off:]
	m := int(binary.LittleEndian.Uint32(optBlob[16:20]))
	if m < 0 || m > 1024 || len(optBlob) < vectorHdrSize+2*m {
		return r, nil
	}
	r.IndOption = make([]int16, m)
	for i := range r.IndOption {
		r.IndOption[i] = int16(binary.LittleEndian.Uint16(optBlob[vectorHdrSize+2*i : vectorHdrSize+2*i+2]))
	}

	// indexprs (col 19) and indpred (col 20) are the two trailing nullable
	// varlena columns, stored as SQL text (goopg represents pg_node_tree
	// columns as deparsed text — mirroring column_defaults_recovery.go and
	// IndexExprsText). A NULL varlena consumes zero bytes in a physical heap
	// tuple (see encodeRowPG), so two consecutive nullable varlenas can only
	// be told apart via the tuple's null bitmap. The bitmap follows PG's
	// heap_fill_tuple convention (bit i set == column i NOT NULL); it is
	// non-nil exactly when the tuple has at least one NULL column. Since
	// columns 0..18 are never NULL, the bitmap is present whenever indexprs
	// OR indpred is NULL, and absent only when BOTH are non-NULL (an
	// expression index that is also partial). When bitmap is nil the caller
	// either has no null bitmap handy (e.g. operators_ddl.go's
	// stampCatalogRows, which only matches on indexrelid) or the tuple truly
	// has no NULLs — either way, decode whatever trailing varlenas fit.
	exprsPresent := pgIndexBitNotNull(bitmap, pgIndexColIndExprs)
	predPresent := pgIndexBitNotNull(bitmap, pgIndexColIndPred)
	// indpred (col 20) is last ON DISK: the row carries 21 values but
	// buildUserPGIndexRow omits indcoloptions (col 21, always
	// NULL/virtual), so no offset walks past indpred — peek coverage
	// below is complete.
	// D-09: the trailing text varlenas pack short+unaligned — peek
	// (shared rule: AttAlignPointer), not unconditional align. The
	// oidvector/int2vector columns above use the same peek, which
	// agrees with nominal align on their always-4-byte headers.
	fieldOff := AttAlignPointer(data, off+vectorHdrSize+2*m, 4, true)
	if exprsPresent && fieldOff < len(data) {
		if text, ok := decodePGIndexVarlenaText(data[fieldOff:]); ok {
			r.IndHasExprs = true
			r.IndExprs = text
			fieldOff = AttAlignPointer(data, fieldOff+pgIndexVarlenaLen(data[fieldOff:]), 4, true)
		}
	}
	if predPresent && fieldOff < len(data) {
		if text, ok := decodePGIndexVarlenaText(data[fieldOff:]); ok {
			r.IndHasPred = true
			r.IndPred = text
		}
	}
	return r, nil
}

const (
	// Column indices of the two trailing nullable varlena attributes in the
	// 21-column PG18 pg_index tuple (see buildUserPGIndexRow). Used to probe
	// the null bitmap.
	pgIndexColIndExprs = 19
	pgIndexColIndPred  = 20
)

// pgIndexBitNotNull reports whether column i is NOT NULL according to the
// PG null bitmap (bit i set == not null, matching heap_fill_tuple). A nil
// bitmap means the tuple has no NULL columns (HEAP_HASNULL clear) OR the
// caller did not supply one; both are treated as "present" so a caller
// without the bitmap still attempts to decode whatever trailing bytes exist.
func pgIndexBitNotNull(bitmap []byte, i int) bool {
	if len(bitmap) == 0 {
		return true
	}
	byteIdx := i / 8
	if byteIdx >= len(bitmap) {
		return true
	}
	return bitmap[byteIdx]>>(uint(i)%8)&1 == 1
}

// pgIndexVarlenaLen returns the total on-disk byte length of the varlena at
// data[0:] (1-byte short header or 4-byte header form), or 0 if the header
// doesn't parse — mirroring decodePGIndexVarlenaText's header handling so the
// two stay in lockstep when advancing past indexprs to reach indpred.
func pgIndexVarlenaLen(data []byte) int {
	if len(data) == 0 {
		return 0
	}
	header := data[0]
	if header&0x01 == 0x01 {
		if header == 0x01 {
			return 0 // external (TOAST) — not expected here
		}
		return int(header >> 1)
	}
	if len(data) < 4 {
		return 0
	}
	hdr4 := binary.LittleEndian.Uint32(data[:4])
	if hdr4&0x03 == 0x02 {
		return 0 // compressed — not expected here
	}
	return int(hdr4 >> 2)
}

// decodePGIndexVarlenaText decodes a PG varlena text payload (either the
// 1-byte short header or 4-byte uncompressed header form — see
// internal/executor/codec.go's varlenaTextBytes, which this mirrors) at
// data[0:]. Returns ok=false for anything that doesn't look like a valid,
// uncompressed, non-external varlena, so callers can treat it as "absent"
// rather than surfacing a hard error.
func decodePGIndexVarlenaText(data []byte) (string, bool) {
	if len(data) == 0 {
		return "", false
	}
	header := data[0]
	if header&0x01 == 0x01 {
		if header == 0x01 {
			return "", false // external (TOAST) varlena — not expected here
		}
		total := int(header >> 1)
		if total < 2 || total > len(data) {
			return "", false
		}
		return string(data[1:total]), true
	}
	if len(data) < 4 {
		return "", false
	}
	hdr4 := binary.LittleEndian.Uint32(data[:4])
	if hdr4&0x03 == 0x02 {
		return "", false // compressed varlena — not expected here
	}
	total := int(hdr4 >> 2)
	if total < 4 || total > len(data) {
		return "", false
	}
	return string(data[4:total]), true
}

// pgIndexAlign4 rounds off up to the next 4-byte boundary, matching
// PostgreSQL's 'i' (int) alignment applied between successive varlena
// attributes (oidvector/int2vector) in a physical heap tuple.
func pgIndexAlign4(off int) int {
	return (off + 3) &^ 3
}

// decodePGIndexOIDVector decodes an oidvector varlena (24-byte header —
// vl_len_/ndim/dataoff/elemtype/dims[0]/lbound[0] — mirrors the int2vector
// header decoded for indkey/indoption above, but with 4-byte OID elements
// instead of 2-byte int2 elements; see pgOIDVectorBytes, the encode-side
// sibling in internal/executor/pg18_user_catalog_rows.go) at data[off:].
// Returns the decoded OIDs and the 4-byte-aligned offset immediately past
// this column, or ok=false if the header/data doesn't fit. M0122-0006
// follow-up 3 (indcollation/indclass decode).
func decodePGIndexOIDVector(data []byte, off int) ([]uint32, int, bool) {
	const vectorHdrSize = 24
	if off < 0 || len(data) < off+vectorHdrSize {
		return nil, off, false
	}
	blob := data[off:]
	n := int(binary.LittleEndian.Uint32(blob[16:20])) // dims[0]
	if n < 0 || n > 1024 {
		return nil, off, false
	}
	needed := vectorHdrSize + 4*n
	if len(blob) < needed {
		return nil, off, false
	}
	oids := make([]uint32, n)
	for i := range oids {
		oids[i] = binary.LittleEndian.Uint32(blob[vectorHdrSize+4*i : vectorHdrSize+4*i+4])
	}
	return oids, AttAlignPointer(data, off+needed, 4, true), true
}

// PGStatisticRow holds the fields from pg_statistic needed for in-memory
// planner statistics reconstruction.
type PGStatisticRow struct {
	StaRelid    uint32    // starelid — owning relation OID
	StaAttNum   int16     // staattnum — column number (1-based)
	StaInherit  bool      // stainherit — statistics of the inheritance tree
	StaNullFrac float32   // stanullfrac
	StaWidth    int32     // stawidth (avg column width in bytes)
	StaDistinct float32   // stadistinct (<0 → fraction; >0 → count)
	StaKind1    int16     // stakind1 (1=MCV, 2=histogram, 3=correlation, 0=empty)
	StaKind2    int16     // stakind2
	StaKind3    int16     // stakind3
	// ElemOID is the type of the values if that is not built in, and Values has the arrays.
	// Those of an enum or arrays of one are the OIDs of its labels in the texts.
	ElemOID uint32
	Values  [5][]byte
	MCVFreqs    []float32 // stanumbers1 when stakind1==STATISTIC_KIND_MCV
	MCVValues   []string  // stavalues1 decoded as text
	HistBounds  []string  // stavalues2 decoded as text when stakind2==STATISTIC_KIND_HISTOGRAM
	// Correlation is stanumbers3's single element when
	// stakind3==STATISTIC_KIND_CORRELATION. It carries no stavalues, which is
	// why it rides a stanumbers slot alone.
	Correlation float32
}

// pgStatisticPhysicalFixed is the byte length of the fixed-size prefix of a
// pg_statistic physical tuple. Layout (with C-struct alignment):
//
//	starelid[4] staattnum[2] stainherit[1] pad[1] stanullfrac[4] stawidth[4]
//	stadistinct[4] stakind1[2] stakind2[2] stakind3[2] stakind4[2] stakind5[2]
//	pad[2] staop1..5[20] stacoll1..5[20] = 72 bytes
const pgStatisticPhysicalFixed = 72

const (
	pgStatOffStaRelid    = 0
	pgStatOffStaAttNum   = 4
	pgStatOffStaInherit  = 6
	pgStatOffStaNullFrac = 8 // after bool + 1 pad → aligned to 4
	pgStatOffStaWidth    = 12
	pgStatOffStaDistinct = 16
	pgStatOffStaKind1    = 20
	pgStatOffStaKind2    = 22
	pgStatOffStaKind3    = 24
)

// DecodePGStatisticPhysicalRow decodes the PG18 physical on-disk format of a
// pg_statistic tuple. The nullable varlena columns (stanumbers1-5,
// stavalues1-5) are decoded using the null bitmap from the heap tuple.
//
// bitmap is the heap tuple null bitmap (may be nil when HEAP_HASNULL is not
// set). Column numbering is 1-based (matching pg_statistic attnum).
func DecodePGStatisticPhysicalRow(data []byte, bitmap []byte) (PGStatisticRow, error) {
	var r PGStatisticRow
	if len(data) < pgStatisticPhysicalFixed {
		return r, fmt.Errorf("pg_statistic physical row too short: len=%d", len(data))
	}
	r.StaRelid = binary.LittleEndian.Uint32(data[pgStatOffStaRelid : pgStatOffStaRelid+4])
	r.StaAttNum = int16(binary.LittleEndian.Uint16(data[pgStatOffStaAttNum : pgStatOffStaAttNum+2]))
	// float4 stored as IEEE-754 little-endian
	r.StaInherit = data[pgStatOffStaInherit] != 0
	r.StaNullFrac = math.Float32frombits(binary.LittleEndian.Uint32(data[pgStatOffStaNullFrac : pgStatOffStaNullFrac+4]))
	r.StaWidth = int32(binary.LittleEndian.Uint32(data[pgStatOffStaWidth : pgStatOffStaWidth+4]))
	r.StaDistinct = math.Float32frombits(binary.LittleEndian.Uint32(data[pgStatOffStaDistinct : pgStatOffStaDistinct+4]))
	r.StaKind1 = int16(binary.LittleEndian.Uint16(data[pgStatOffStaKind1 : pgStatOffStaKind1+2]))
	r.StaKind2 = int16(binary.LittleEndian.Uint16(data[pgStatOffStaKind2 : pgStatOffStaKind2+2]))
	r.StaKind3 = int16(binary.LittleEndian.Uint16(data[pgStatOffStaKind3 : pgStatOffStaKind3+2]))

	// Varlena columns follow the fixed part. Columns 22-31 (stanumbers1-5,
	// stavalues1-5) are nullable. Each may be NULL (bit clear in bitmap)
	// or present (varlena bytes in data).
	//
	// isNull returns true when column col (1-based) is marked NULL in the
	// null bitmap. If bitmap is nil all columns are non-null.
	isNull := func(col int) bool {
		if len(bitmap) == 0 {
			return false
		}
		idx := col - 1 // 0-based
		return (bitmap[idx/8]>>(uint(idx)%8))&1 == 0
	}

	// Advance through varlena columns 22-31 in order.
	// We only care about stanumbers1 (col 22) and stavalues1-2 (cols 27, 28).
	off := pgStatisticPhysicalFixed

	// Alignment is PER COLUMN TYPE, from pg_type.dat:
	//   stanumbers1-5 are float4[] -> typalign 'i' (4 bytes)
	//   stavalues1-5  are anyarray -> typalign 'd' (8 bytes)
	// This walker used 4 for both, so a stavalues slot landing on a 4-aligned
	// but not 8-aligned offset was read four bytes early. A column carrying a
	// correlation (stanumbers3, 28 bytes, ending 4-aligned) followed by a
	// histogram is exactly that case — which is why the histograms of analyzed
	// relations did not survive a restart.
	align := func(col int) int {
		if col >= 27 { // stavalues1-5: anyarray, typalign 'd'
			return 8
		}
		return 4 // stanumbers1-5: float4[], typalign 'i'
	}

	readVarlena := func(col int) ([]byte, error) {
		if isNull(col) {
			return nil, nil
		}
		a := align(col)
		// PG's three varlena header forms, in the order postgres.h tests them.
		// This walker previously assumed the 4-byte form unconditionally, but
		// the WRITER (executor.encodeRowPG) follows heap_fill_tuple and emits
		// the ONE-BYTE short header for any value of 127 bytes or less. So a
		// small stanumbers slot — a correlation array is 29 bytes with its
		// header — desynchronised the walk, and every column decoded after it
		// was read from the wrong offset.
		//
		// That is why ANALYZE's histograms did not survive a restart: a column
		// with a correlation (stanumbers3, short header) followed by a large
		// histogram (stavalues2, 4-byte header) had the histogram read from a
		// garbage offset and silently decoded as empty, so the planner fell
		// back to DEFAULT_INEQ_SEL for every range predicate.
		if off >= len(data) {
			return nil, fmt.Errorf("pg_statistic col %d: varlena header truncated", col)
		}
		// VARATT_IS_1B_E: an external (TOAST pointer) datum. goopg writes a
		// 13-byte pointer (executor's decodePhysicalPGVarlena sibling); it
		// carries no inline array to decode.
		if data[off] == 0x01 {
			const toastPointerLen = 13
			if off+toastPointerLen > len(data) {
				return nil, fmt.Errorf("pg_statistic col %d: toast pointer truncated", col)
			}
			off += toastPointerLen
			return nil, nil
		}
		// VARATT_IS_1B: the one-byte short header. Length INCLUDES the header
		// byte, and a short varlena is never preceded by alignment padding.
		if data[off]&0x01 == 0x01 {
			sz := int(data[off]) >> 1
			if sz < 1 || off+sz > len(data) {
				return nil, fmt.Errorf("pg_statistic col %d: short varlena truncated", col)
			}
			blob := data[off : off+sz]
			off += sz
			// The array decoders below expect the 4-byte-header layout, whose
			// body starts 4 bytes in. Re-frame the short form to match rather
			// than teaching every decoder both shapes.
			return reframeShortVarlena(blob), nil
		}
		// The 4-byte form, aligned per the column's typalign.
		off = (off + a - 1) &^ (a - 1)
		if off+4 > len(data) {
			return nil, fmt.Errorf("pg_statistic col %d: varlena header truncated", col)
		}
		sz := int(binary.LittleEndian.Uint32(data[off:off+4]) >> 2)
		if sz < 4 || off+sz > len(data) {
			return nil, fmt.Errorf("pg_statistic col %d: varlena body truncated", col)
		}
		blob := data[off : off+sz]
		off += sz
		return blob, nil
	}

	// stanumbers1-5 (cols 22-26)
	for col := 22; col <= 26; col++ {
		blob, err := readVarlena(col)
		if err != nil {
			return r, err
		}
		if blob == nil {
			continue
		}
		switch col {
		case 22:
			r.MCVFreqs = decodeFloat4Array(blob)
		case 24: // stanumbers3
			if r.StaKind3 == 3 { // STATISTIC_KIND_CORRELATION
				if v := decodeFloat4Array(blob); len(v) > 0 {
					r.Correlation = v[0]
				}
			}
		}
	}
	// stavalues1-5 (cols 27-31)
	for col := 27; col <= 31; col++ {
		blob, err := readVarlena(col)
		if err != nil {
			return r, err
		}
		if blob == nil {
			continue
		}
		if elem := binary.LittleEndian.Uint32(blob[min(12, len(blob)-4):]); elem >= FirstNormalObjectId {
			r.ElemOID, r.Values[col-27] = elem, blob
		}
		switch col {
		case 27:
			r.MCVValues = decodeStatValues(blob)
		case 28:
			if r.StaKind2 == 2 { // STATISTIC_KIND_HISTOGRAM
				r.HistBounds = decodeStatValues(blob)
			}
		}
	}
	return r, nil
}

// StatValuesDecoder decodes a stavalues blob whose element type is not text
// (M0149-0001j: goopg writes stavalues typed by the column, as PG does) into
// the per-element text ANALYZE produced. The executor installs it; catalog
// cannot import the executor's codec. ok=false falls back to decodeTextArray.
var StatValuesDecoder func(blob []byte) ([]string, bool)

// decodeStatValues decodes a stavalues slot: text-element blobs (the legacy
// goopg form, and PG's own for text columns) through decodeTextArray, any
// other element type through StatValuesDecoder.
//
// The values of an enum or an array of it are the OIDs of labels, for which the caller
// has the names.
func decodeStatValues(blob []byte) []string {
	if len(blob) >= 24 && binary.LittleEndian.Uint32(blob[12:16]) >= FirstNormalObjectId &&
		len(blob)-24 == 4*int(binary.LittleEndian.Uint32(blob[16:20])) {
		var vals []string
		for b := blob[24:]; len(b) >= 4; b = b[4:] {
			vals = append(vals, strconv.FormatUint(uint64(binary.LittleEndian.Uint32(b)), 10))
		}
		return vals
	}
	if len(blob) >= 24 && binary.LittleEndian.Uint32(blob[12:16]) != OIDText && StatValuesDecoder != nil {
		if vals, ok := StatValuesDecoder(blob); ok {
			return vals
		}
	}
	return decodeTextArray(blob)
}

// decodeFloat4Array decodes a PG ArrayType blob containing float4 elements.
// Returns nil for malformed blobs.
func decodeFloat4Array(blob []byte) []float32 {
	const hdrSize = 24
	if len(blob) < hdrSize {
		return nil
	}
	n := int(binary.LittleEndian.Uint32(blob[16:20])) // dims[0]
	if n <= 0 || len(blob) < hdrSize+4*n {
		return nil
	}
	out := make([]float32, n)
	for i := range out {
		out[i] = math.Float32frombits(binary.LittleEndian.Uint32(blob[hdrSize+4*i : hdrSize+4*i+4]))
	}
	return out
}

// decodeTextArray decodes a PG ArrayType blob with text (OID 25) elements.
// Each element is a varlena with 4-byte little-endian header (len << 2).
// Returns nil for malformed blobs.
func decodeTextArray(blob []byte) []string {
	const hdrSize = 24
	if len(blob) < hdrSize {
		return nil
	}
	n := int(binary.LittleEndian.Uint32(blob[16:20])) // dims[0]
	if n <= 0 {
		return nil
	}
	out := make([]string, 0, n)
	off := hdrSize
	for i := 0; i < n; i++ {
		// PG aligns each array element to the element type's typalign before
		// reading it — att_align_pointer (postgres/src/include/access/tupmacs.h),
		// and text is typalign 'i' (4 bytes). The writer pads accordingly
		// (executor.pgTextArrayBytes rounds every element up to a 4-byte
		// boundary), so a decoder that advances by the element's UNPADDED
		// length drifts backwards by up to 3 bytes per element.
		//
		// That drift is what this loop did, and it silently destroyed every
		// multi-element text array whose elements were not a multiple of 4
		// bytes long. The visible consequence was that ANALYZE's MCV lists and
		// HISTOGRAMS did not survive a restart: they were written correctly,
		// and read back as one element or none, so the planner fell to
		// DEFAULT_INEQ_SEL for every range predicate on a restarted server.
		// Ten-character ISO dates (n = 14, padded to 16) drift 2 bytes per
		// element and corrupt on the second one.
		//
		// The alignment is CONDITIONAL, following att_align_pointer exactly: a
		// short-header varlena (low bit set in its first byte) is never
		// preceded by padding, and padding bytes are zero — so align only when
		// the byte at the current offset is a pad byte.
		if off < len(blob) && blob[off] == 0 {
			off = (off + 3) &^ 3
		}
		// Each text element in an array has a 4-byte varlena header.
		if off+4 > len(blob) {
			break
		}
		sz := int(binary.LittleEndian.Uint32(blob[off:off+4]) >> 2)
		if sz < 4 || off+sz > len(blob) {
			break
		}
		out = append(out, string(blob[off+4:off+sz]))
		off += sz
	}
	return out
}

// TypeNameToOID maps a goopg type name string to its canonical pg_type OID.
// Used by DDL-sync (operators_ddl.go) when writing pg_attribute rows, by
// initdb seeding (catalog_seed.go), and by pgoutput.go for column OID
// resolution (M0030-0005).
//
// It returns OIDText for every name it does not know, so all types of users look
// alike, and like text. Whoever compares types or decides by one needs
// BuiltinTypeOID, or parsefunc.Catalog.TypeOID, which knows the types of users.
func TypeNameToOID(typName string) uint32 {
	if oid, ok := BuiltinTypeOID(typName); ok {
		return oid
	}
	return OIDText
}

// BuiltinTypeOID is the OID of a built-in type; ok is false for any other name.
func BuiltinTypeOID(typName string) (oid uint32, ok bool) {
	oid = builtinTypeOID(typName)
	return oid, oid != 0
}

// SameBuiltinType says that both names mean one built-in type.
func SameBuiltinType(a, b string) bool {
	x, ok := BuiltinTypeOID(a)
	y, _ := BuiltinTypeOID(b)
	return ok && x == y
}

func builtinTypeOID(typName string) uint32 {
	switch typName {
	case "int4", "int", "integer":
		return OIDInt4
	case "int8", "bigint":
		return OIDInt8
	case "int2", "smallint":
		return OIDInt2
	case "text":
		return OIDText
	case "varchar", "character varying":
		return OIDVarChar
	case "char", "character", "bpchar":
		return OIDBpChar
	case "bool", "boolean":
		return OIDBool
	case "bytea":
		return OIDBytea
	case "float4", "real":
		return OIDFloat4
	case "float8", "double precision":
		return OIDFloat8
	case "date":
		return OIDDate
	case "time", "time without time zone":
		return OIDTime
	case "timetz", "time with time zone":
		return OIDTimeTZ
	case "timestamp", "timestamp without time zone":
		return OIDTimestamp
	case "timestamptz", "timestamp with time zone":
		return OIDTimestampTZ
	case "numeric", "decimal":
		return OIDNumeric
	case "uuid":
		return OIDUUID
	case "oid":
		return OIDOID
	case "internal":
		return OIDInternal
	case "json":
		return OIDJSON
	case "jsonb":
		return OIDJsonb
	case "jsonpath":
		return OIDJsonpath
	case "refcursor":
		return OIDRefcursor
	case "interval":
		return OIDInterval
	case "inet":
		return OIDInet
	case "cidr":
		return OIDCidr
	case "macaddr":
		return OIDMacaddr
	case "macaddr8":
		return OIDMacaddr8
	case "point":
		return OIDPoint
	case "lseg":
		return OIDLseg
	case "path":
		return OIDPath
	case "box":
		return OIDBox
	case "polygon":
		return OIDPolygon
	case "line":
		return OIDLine
	case "circle":
		return OIDCircle
	case "tsvector":
		return OIDTsvector
	case "tsquery":
		return OIDTsquery
	case "xml":
		return OIDXML
	case "money":
		return OIDMoney
	case "bit":
		return OIDBit
	case "varbit", "bit varying":
		return OIDVarbit
	case "pg_lsn":
		return OIDPgLsn
	case "txid_snapshot":
		return OIDTxidSnapshot
	case "pg_snapshot":
		return OIDPgSnapshot
	case "xid8":
		return OIDXid8
	case "tid":
		return OIDTid
	case "xid":
		return OIDXid
	case "cid":
		return OIDCid
	case "regproc":
		return OIDRegproc
	case "regprocedure":
		return OIDRegprocedure
	case "regoper":
		return OIDRegoper
	case "regoperator":
		return OIDRegoperator
	case "regclass":
		return OIDRegclass
	case "regtype":
		return OIDRegtype
	case "regconfig":
		return OIDRegconfig
	case "regdictionary":
		return OIDRegdictionary
	case "regnamespace":
		return OIDRegnamespace
	case "regrole":
		return OIDRegrole
	case "regcollation":
		return OIDRegcollation
	case "int2vector":
		return OIDInt2vector
	case "oidvector":
		return OIDOidvector
	case "name":
		return OIDName
	case "aclitem":
		return OIDAclitem
	// Array types — ported VERBATIM from initdb/pg_proc_view.go:typeNameToOIDStr
	// (the initdb view builder is the reference table for baked `[]` names; it
	// was already array-correct). Each spelling maps to the canonical _typename
	// array OID, matching the pg_type.typarray column. Deferral row 1364: before
	// this block a `RETURNS int4[]` or `int4[]` arg name fell through to the
	// OIDText(25) default, writing the ELEMENT-text OID into proargtypes/
	// prorettype where PG writes the ARRAY OID. The char spellings mirror
	// typeNameToOIDStr exactly: BOTH `char[]` and `"char"[]` → _char (1002) — the
	// scalar `"char"`/`character`→1042 arm above must not leak a 1014 out of the
	// array path.
	case "bool[]", "boolean[]":
		return OIDArrayBool
	case "bytea[]":
		return OIDArrayBytea
	case "char[]", "\"char\"[]":
		return OIDArrayChar
	case "name[]":
		return OIDArrayName
	case "int8[]", "bigint[]":
		return OIDArrayInt8
	case "int2[]", "smallint[]":
		return OIDArrayInt2
	case "int4[]", "int[]", "integer[]":
		return OIDArrayInt4
	case "text[]":
		return OIDArrayText
	case "oid[]":
		return OIDArrayOID
	case "float4[]", "real[]":
		return OIDArrayFloat4
	case "float8[]", "float[]", "double precision[]":
		return OIDArrayFloat8
	case "varchar[]", "character varying[]":
		return OIDArrayVarChar
	case "date[]":
		return OIDArrayDate
	case "timestamp[]", "timestamp without time zone[]":
		return OIDArrayTimestamp
	case "timestamptz[]", "timestamp with time zone[]":
		return OIDArrayTimestampTZ
	case "interval[]":
		return OIDArrayInterval
	case "numeric[]", "decimal[]":
		return OIDArrayNumeric
	case "uuid[]":
		return OIDArrayUUID
	case "record[]":
		// _record (array of pseudo-type record). Same family as record (2249);
		// no catalog.OIDArrayRecord constant exists, so the literal mirrors
		// typeNameToOIDStr's "2287" arm. Unknown elements (e.g. a user type
		// `foo[]`) keep the OIDText(25) fallback — no OID is fabricated.
		return 2287
	default:
		if o, ok := rangeTypeOID(typName); ok {
			return o // M0149-0099
		}
		return 0
	}
}

// OIDToTypeName is the inverse of TypeNameToOID: maps a canonical pg_type
// OID to the goopg type name string used in catalog.Type. Used by
// loadUserTablesFromHeap (M0030-0003) when reconstructing column types
// from pg_attribute rows. Extended in M0030-0005 to cover all OIDs that
// TypeNameToOID produces. Returns "text" for unknown OIDs.
func OIDToTypeName(oid uint32) string {
	switch oid {
	case OIDInt4:
		return "int4"
	case OIDInt8:
		return "int8"
	case OIDInt2:
		return "int2"
	case OIDText:
		return "text"
	case OIDVarChar:
		return "varchar"
	case OIDBpChar:
		return "bpchar"
	case OIDChar:
		// Single-byte "char" (18): the heap loader reconstructs the column as
		// catalog.Type{Name:"char"} with no args, which buildUserPGAttributeRow
		// re-resolves back to OID 18 (not bpchar) on the next catalog read.
		// DU-002 slice 87.
		return "char"
	case OIDBool:
		return "bool"
	case OIDBytea:
		return "bytea"
	case OIDFloat4:
		return "float4"
	case OIDFloat8:
		return "float8"
	case OIDDate:
		return "date"
	case OIDTime:
		return "time"
	case OIDTimeTZ:
		return "timetz"
	case OIDTimestamp:
		return "timestamp"
	case OIDTimestampTZ:
		return "timestamptz"
	case OIDNumeric:
		return "numeric"
	case OIDUUID:
		return "uuid"
	case OIDOID:
		return "oid"
	case OIDJSON:
		return "json"
	case OIDJsonb:
		return "jsonb"
	case OIDJsonpath:
		return "jsonpath"
	case OIDRefcursor:
		return "refcursor"
	case OIDInterval:
		return "interval"
	case OIDInet:
		return "inet"
	case OIDCidr:
		return "cidr"
	case OIDMacaddr:
		return "macaddr"
	case OIDMacaddr8:
		return "macaddr8"
	case OIDPoint:
		return "point"
	case OIDLseg:
		return "lseg"
	case OIDPath:
		return "path"
	case OIDBox:
		return "box"
	case OIDPolygon:
		return "polygon"
	case OIDLine:
		return "line"
	case OIDCircle:
		return "circle"
	case OIDTsvector:
		return "tsvector"
	case OIDTsquery:
		return "tsquery"
	case OIDXML:
		return "xml"
	case OIDMoney:
		return "money"
	case OIDBit:
		return "bit"
	case OIDVarbit:
		return "varbit"
	case OIDPgLsn:
		return "pg_lsn"
	case OIDTxidSnapshot:
		return "txid_snapshot"
	case OIDPgSnapshot:
		return "pg_snapshot"
	case OIDXid8:
		return "xid8"
	case OIDTid:
		return "tid"
	case OIDXid:
		return "xid"
	case OIDCid:
		return "cid"
	case OIDRegproc:
		return "regproc"
	case OIDRegprocedure:
		return "regprocedure"
	case OIDRegoper:
		return "regoper"
	case OIDRegoperator:
		return "regoperator"
	case OIDRegclass:
		return "regclass"
	case OIDRegtype:
		return "regtype"
	case OIDRegconfig:
		return "regconfig"
	case OIDRegdictionary:
		return "regdictionary"
	case OIDRegnamespace:
		return "regnamespace"
	case OIDRegrole:
		return "regrole"
	case OIDRegcollation:
		return "regcollation"
	case OIDInt2vector:
		return "int2vector"
	case OIDOidvector:
		return "oidvector"
	case OIDName:
		return "name"
	case OIDAclitem:
		return "aclitem"
	default:
		if n, ok := builtinRangeTypeNames[oid]; ok {
			return n // M0149-0099
		}
		return "text"
	}
}

// PGFloatOut renders f exactly as PostgreSQL's float4out (bitSize==32) /
// float8out (bitSize==64) would under the default extra_float_digits=1: the
// shortest round-trip decimal (Ryu algorithm) combined with PG's
// fixed-vs-scientific exponent thresholds. Go's strconv.FormatFloat(f,'g',-1,…)
// produces the same shortest digits but switches to scientific notation at a
// different (and type-independent) threshold than PostgreSQL, so values such as
// 2233750 render as "2.23375e+06" instead of "2233750". This mirrors
// postgres/src/common/{f2s,d2s}.c to_chars: fixed-point output when the display
// exponent (position of the most-significant digit) is in [-4, sciExp) and
// scientific output otherwise, where sciExp is 6 for float4 and 15 for float8.
func PGFloatOut(f float64, bitSize int) string {
	switch {
	case math.IsNaN(f):
		return "NaN"
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	}

	// fixed-point when the display exponent lies in [-4, sciExp).
	sciExp := 15 // float8
	if bitSize == 32 {
		sciExp = 6 // float4
	}

	// Shortest round-trip scientific form: always "d[.ddd]e±NN" with a single
	// leading digit, no trailing zeros, and an explicit exponent. From it we
	// recover the significant digits and the display exponent.
	sci := strconv.FormatFloat(math.Abs(f), 'e', -1, bitSize)
	ePos := strings.IndexByte(sci, 'e')
	mant := sci[:ePos]
	exp, _ := strconv.Atoi(sci[ePos+1:])
	digits := strings.Replace(mant, ".", "", 1)
	olength := len(digits)

	var b strings.Builder
	if math.Signbit(f) {
		// Preserve negative zero ("-0"), matching PostgreSQL.
		b.WriteByte('-')
	}

	if exp >= -4 && exp < sciExp {
		// Fixed-point. pointPos = number of digits before the decimal point.
		pointPos := exp + 1
		switch {
		case pointPos <= 0:
			// 0.000ddddd
			b.WriteString("0.")
			for i := 0; i < -pointPos; i++ {
				b.WriteByte('0')
			}
			b.WriteString(digits)
		case pointPos >= olength:
			// ddddd000 (trailing zeros to reach the point)
			b.WriteString(digits)
			for i := 0; i < pointPos-olength; i++ {
				b.WriteByte('0')
			}
		default:
			// dddd.dddd
			b.WriteString(digits[:pointPos])
			b.WriteByte('.')
			b.WriteString(digits[pointPos:])
		}
		return b.String()
	}

	// Scientific: d[.ddd]e±NN with the exponent zero-padded to >= 2 digits.
	b.WriteByte(digits[0])
	if olength > 1 {
		b.WriteByte('.')
		b.WriteString(digits[1:])
	}
	b.WriteByte('e')
	if exp < 0 {
		b.WriteByte('-')
		exp = -exp
	} else {
		b.WriteByte('+')
	}
	es := strconv.Itoa(exp)
	if len(es) < 2 {
		b.WriteByte('0')
	}
	b.WriteString(es)
	return b.String()
}

// reframeShortVarlena rewrites a 1-byte-header varlena into the equivalent
// 4-byte-header form, so the array decoders can assume a single layout.
//
// PG's short header exists to save three bytes on small values; both forms
// describe the same payload, and the array decoders here index from a 4-byte
// offset. Converting once at the read boundary is cheaper than giving
// decodeTextArray and decodeFloat4Array a second shape to handle, and it keeps
// the "which header form is this" decision in exactly one place.
func reframeShortVarlena(blob []byte) []byte {
	if len(blob) < 1 {
		return nil
	}
	payload := blob[1:]
	out := make([]byte, 4+len(payload))
	binary.LittleEndian.PutUint32(out[0:4], uint32(4+len(payload))<<2)
	copy(out[4:], payload)
	return out
}
