package catalog

// AttTypmodForOID computes the PG-canonical pg_attribute.atttypmod from a column's
// declared type arguments (e.g. the (10,2) in numeric(10,2)). It mirrors the
// per-type typmodin functions in PostgreSQL so that catalog clients — notably
// pg_dump's getTableAttrs, which renders the column type via
// format_type(atttypid, atttypmod) — recover the exact declared type. Without
// this, every typmod-bearing column dumped as its bare base type (numeric(10,2)
// → numeric, varchar(64) → character varying), a schema-fidelity loss.
//
// VARHDRSZ (4) is added for the varlena length-prefixed types, matching
// anychar_typmodin (varchar/bpchar) and numerictypmodin in the backend; the
// no-argument / unrecognised case returns -1 ("no modifier"), as PG does.
// formatTypeOID decodes the same encoding. (DU-002 slice 48.)
func AttTypmodForOID(oid uint32, args []int64) int32 { return int32(attTypmod(oid, args)) }

func attTypmod(typOID uint32, args []int64) int64 {
	switch typOID {
	case 1700: // numeric/decimal: ((precision<<16) | scale) + VARHDRSZ
		switch len(args) {
		case 1:
			return ((args[0] << 16) & 0xffffffff) + 4
		case 2:
			return ((args[0]<<16 | args[1]&0xffff) & 0xffffffff) + 4
		}
	case 1042, 1043: // character(n) / character varying(n): n + VARHDRSZ
		if len(args) >= 1 {
			return args[0] + 4
		}
	case 1560, 1562: // bit(n) / bit varying(n): the raw bit length, no VARHDRSZ
		// (anybit_typmodin stores the length directly).
		if len(args) >= 1 {
			return args[0]
		}
	case 1083, 1266, 1114, 1184: // time / timetz / timestamp / timestamptz:
		// the fractional-seconds precision, stored raw
		// (anytime_typmodin / anytimestamp_typmodin return `p` itself, with no
		// VARHDRSZ offset). Without these arms `time(3)` and `timestamp(2)`
		// reported atttypmod -1 where PG 18.3 reports 3 and 2, which loses the
		// precision on any client that reconstructs the type from the catalog
		// — pg_dump included (review/260831-2, found while checking ES-4).
		if len(args) >= 1 {
			return args[0]
		}
	case 1186: // interval: the packed INTERVAL_TYPMOD, stored raw (no VARHDRSZ
		// offset, unlike numeric/char — intervaltypmodin returns the packed value
		// directly). Args[0] IS the packed typmod the parser produced.
		if len(args) >= 1 {
			return args[0]
		}
	}
	return -1
}
