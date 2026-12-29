package executor

import (
	"encoding/binary"
	"fmt"
	"math"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/partition"
	"github.com/goopg/goopg/internal/storage"
	"golang.org/x/text/collate"
)

// hashBytesExtended is hash_bytes_extended (hashfn.c). For a seed other than 0
// it differs from oldHashBytesExtended.
func hashBytesExtended(k []byte, seed uint64) uint64 {
	a := 0x9e3779b9 + uint32(len(k)) + 3923095
	b, c := a, a
	if seed != 0 {
		a += uint32(seed >> 32)
		b += uint32(seed)
		pgHashMix(&a, &b, &c)
	}
	for len(k) >= 12 {
		a += binary.LittleEndian.Uint32(k)
		b += binary.LittleEndian.Uint32(k[4:])
		c += binary.LittleEndian.Uint32(k[8:])
		pgHashMix(&a, &b, &c)
		k = k[12:]
	}
	// The lowest byte of c is reserved for the length.
	var tail [12]byte
	copy(tail[:8], k)
	if len(k) > 8 {
		copy(tail[9:], k[8:])
	}
	a += binary.LittleEndian.Uint32(tail[:])
	b += binary.LittleEndian.Uint32(tail[4:])
	c += binary.LittleEndian.Uint32(tail[8:])
	pgHashFinal(&a, &b, &c)
	return uint64(b)<<32 | uint64(c)
}

// hashUint32Extended is hash_bytes_uint32_extended (hashfn.c).
func hashUint32Extended(k uint32, seed uint64) uint64 {
	a := uint32(0x9e3779b9 + 4 + 3923095)
	b, c := a, a
	if seed != 0 {
		a += uint32(seed >> 32)
		b += uint32(seed)
		pgHashMix(&a, &b, &c)
	}
	a += k
	pgHashFinal(&a, &b, &c)
	return uint64(b)<<32 | uint64(c)
}

// hashInt64Extended is hashint8extended (hashfunc.c).
func hashInt64Extended(v int64, seed uint64) uint64 {
	lo, hi := uint32(v), uint32(v>>32)
	if v < 0 {
		hi = ^hi
	}
	return hashUint32Extended(lo^hi, seed)
}

// hashFloatExtended is hashfloat8extended (hashfunc.c).
func hashFloatExtended(f float64, seed uint64) uint64 {
	if f == 0 {
		return seed // also -0
	}
	bits := math.Float64bits(f)
	if math.IsNaN(f) {
		bits = 0x7ff8000000000000
	}
	return hashBytesExtended(binary.LittleEndian.AppendUint64(nil, bits), seed)
}

// hashNumericExtended is hash_numeric_extended (numeric.c) on the bytes behind
// the varlena header.
func hashNumericExtended(num []byte, seed uint64) uint64 {
	header := binary.LittleEndian.Uint16(num)
	if header&0xc000 == 0xc000 {
		return seed // NaN and the infinities
	}
	var weight int
	digits := num[2:]
	if header&0x8000 != 0 {
		weight = int(header & 0x3f)
		if header&0x40 != 0 {
			weight -= 64
		}
	} else {
		weight = int(int16(binary.LittleEndian.Uint16(num[2:])))
		digits = num[4:]
	}
	for len(digits) >= 2 && digits[0] == 0 && digits[1] == 0 {
		digits = digits[2:]
		weight--
	}
	for n := len(digits); n >= 2 && digits[n-1] == 0 && digits[n-2] == 0; n = len(digits) {
		digits = digits[:n-2]
	}
	if len(digits) == 0 {
		return seed - 1
	}
	return hashBytesExtended(digits, seed) ^ uint64(int64(weight))
}

// rotateHashHalves is ROTATE_HIGH_AND_LOW_32BITS (hashfn.h).
func rotateHashHalves(v uint64) uint64 {
	return v<<1&0xfffffffefffffffe | v>>31&0x100000001
}

// hashJSONBExtended is jsonb_hash_extended (jsonb_op.c).
func hashJSONBExtended(ctx *Context, text string, seed uint64) (uint64, error) {
	root, err := parseJSONBText(text)
	if err != nil {
		return 0, err
	}
	const array, object = 0x40000000, 0x20000000
	if root.kind == jsonbArray && len(root.arr) == 0 || root.kind == jsonbObject && len(root.obj) == 0 {
		return seed, nil
	}
	var hash uint64
	scalar := func(h uint64) { hash = rotateHashHalves(hash) ^ h }
	var walk func(v jsonbValue) error
	walk = func(v jsonbValue) error {
		switch v.kind {
		case jsonbNull:
			scalar(seed + 1)
		case jsonbString:
			scalar(hashBytesExtended([]byte(v.str), seed))
		case jsonbNumber:
			h, err := hashValueExtended(ctx, catalog.Type{Name: "numeric"}, "", NewStringDatum(v.num), seed)
			if err != nil {
				return err
			}
			scalar(h)
		case jsonbBool:
			n := uint32(0)
			if v.b {
				n = 1
			}
			scalar(hashUint32Extended(n, seed))
		case jsonbArray:
			hash ^= array<<32 | array
			for _, e := range v.arr {
				if err := walk(e); err != nil {
					return err
				}
			}
		case jsonbObject:
			hash ^= object<<32 | object
			for _, p := range canonicalJSONBObjectPairs(v.obj) {
				scalar(hashBytesExtended([]byte(p.key), seed))
				if err := walk(p.val); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if root.kind < jsonbArray {
		hash ^= array<<32 | array // a scalar is stored as an array
	}
	err = walk(root)
	return hash, err
}

// hashValueExtended is FUNCTION 2 of the default hash operator class of typ:
// a value of a hash partition key must give what PostgreSQL gives.
func hashValueExtended(ctx *Context, typ catalog.Type, collation string, d Datum, seed uint64) (uint64, error) {
	name := typ.Name
	if name == "char" && len(typ.Args) > 0 {
		name = "bpchar" // "char" alone is the type of one byte
	}
	if typ.IsArray {
		elem := typ
		elem.IsArray = false
		result := uint64(1)
		array, ok := parseMDArrayText(d.Format(), ',')
		if !ok {
			return 0, fmt.Errorf("malformed array literal: \"%s\"", d.Format())
		}
		for _, e := range array.elems {
			var h uint64
			if e.Quoted || !strings.EqualFold(e.Text, "null") {
				v, err := typedFieldInput(ctx, elem, e.Text, 0)
				if err != nil {
					return 0, err
				}
				if h, err = hashValueExtended(ctx, elem, collation, v, seed); err != nil {
					return 0, err
				}
			}
			result = result*31 + h
		}
		return result, nil
	}
	switch name {
	case "text", "varchar", "character varying", "bpchar", "character":
		s := d.StringValue()
		if isCharType(name) {
			s = strings.TrimRight(s, " ")
		}
		// PostgreSQL hashes the sort key of ICU here, which goopg does not have:
		// equal strings go to one partition, but perhaps to another one.
		if coll := nondeterministicCollators(ctx, []catalog.Column{{Collation: collation}}); coll != nil {
			return hashBytesExtended(append(coll[0].KeyFromString(&collate.Buffer{}, s), 0), seed), nil
		}
		return hashBytesExtended([]byte(s), seed), nil
	case "char":
		var c int8
		if s := d.StringValue(); s != "" {
			c = int8(s[0])
		}
		return hashUint32Extended(uint32(int32(c)), seed), nil
	case "name":
		return hashBytesExtended([]byte(d.StringValue()), seed), nil
	case "jsonb":
		return hashJSONBExtended(ctx, d.StringValue(), seed)
	case "inet", "cidr", "macaddr", "macaddr8":
		encode, _ := pgBinaryForm(typ)
		b, err := encode(d.StringValue())
		return hashBytesExtended(b, seed), err
	case "tid":
		tid, err := ParseTID(d.StringValue())
		return hashTID(tid, seed), err
	case "pg_lsn":
		v, err := parsePgLSN(d.StringValue())
		return hashInt64Extended(int64(v), seed), err
	}
	if rangeColumnType(ctx, name) {
		c := newRangeCalc(ctx, typ.Name)
		if text := d.StringValue(); strings.HasPrefix(text, "{") {
			return c.hashMultirange(text, seed, true)
		} else {
			return c.hashRange(text, seed, true)
		}
	}
	if fields, ok := compositeKeyFields(ctx, typ); ok {
		return hashRecordExtended(ctx, fields, d, seed)
	}
	if et, ok := enumInputType(ctx, typ.Name); ok {
		if v := labelOfValue(ctx.inMemory(), et, d.StringValue()); v != nil {
			return hashUint32Extended(v.OID, seed), nil
		}
		return 0, fmt.Errorf("enum %s has no value %s", typ.Name, d.StringValue())
	}
	raw, err := encodeValuePGCtx(typ, d, ctx, 0)
	if err != nil {
		return 0, err
	}
	switch name {
	case "bool", "boolean":
		return hashUint32Extended(uint32(raw[0]), seed), nil
	case "int2", "smallint":
		return hashUint32Extended(uint32(int32(int16(binary.LittleEndian.Uint16(raw)))), seed), nil
	case "int4", "integer", "int", "date", "oid", "xid", "cid", "regproc", "regprocedure", "regoper", "regoperator", "regclass",
		"regtype", "regrole", "regnamespace", "regconfig", "regdictionary", "regcollation":
		return hashUint32Extended(binary.LittleEndian.Uint32(raw), seed), nil
	case "int8", "bigint", "xid8", "time", "time without time zone", "timestamp", "timestamp without time zone",
		"timestamptz", "timestamp with time zone":
		return hashInt64Extended(int64(binary.LittleEndian.Uint64(raw)), seed), nil
	case "float4", "real":
		return hashFloatExtended(float64(math.Float32frombits(binary.LittleEndian.Uint32(raw))), seed), nil
	case "float8", "double precision", "float":
		return hashFloatExtended(math.Float64frombits(binary.LittleEndian.Uint64(raw)), seed), nil
	case "timetz", "time with time zone":
		return hashInt64Extended(int64(binary.LittleEndian.Uint64(raw)), seed) ^
			hashUint32Extended(binary.LittleEndian.Uint32(raw[8:]), seed), nil
	case "interval":
		// interval_cmp_value, whose low 64 bits are hashed.
		days := int64(int32(binary.LittleEndian.Uint32(raw[12:])))*30 + int64(int32(binary.LittleEndian.Uint32(raw[8:])))
		return hashInt64Extended(int64(binary.LittleEndian.Uint64(raw))+days*86400000000, seed), nil
	case "uuid":
		return hashBytesExtended(raw, seed), nil
	case "bytea", "numeric", "decimal":
		b, _, err := decodePhysicalPGVarlena(raw)
		if err != nil {
			return 0, err
		}
		if name == "bytea" {
			return hashBytesExtended(b, seed), nil
		}
		return hashNumericExtended(b, seed), nil
	}
	return 0, &ExecError{Code: "42883", Message: fmt.Sprintf("could not identify an extended hash function for type %s", typ.Name)}
}

// hashTID is hashtidextended.
func hashTID(tid storage.ItemPointer, seed uint64) uint64 {
	var b [6]byte // ItemPointerData: the halves of the block number, the high one first
	binary.LittleEndian.PutUint16(b[0:], uint16(tid.Block>>16))
	binary.LittleEndian.PutUint16(b[2:], uint16(tid.Block))
	binary.LittleEndian.PutUint16(b[4:], uint16(tid.Offset))
	return hashBytesExtended(b[:], seed)
}

// rangeHashes has the flags of a range and the hashes of its bounds.
func rangeHashes(ctx *Context, typeName, text string, seed uint64) (flags uint32, hashes [2]uint64, err error) {
	r, err := rangeDeserialize(typeName, NewStringDatum(text), 0, ctx)
	if err != nil {
		return 0, hashes, err
	}
	const empty, lowerInc, upperInc, lowerInf, upperInf = 1, 2, 4, 8, 16
	if r.empty {
		flags = empty
	}
	for i, b := range []rangeBound{r.lower, r.upper} {
		inc, inf := uint32(lowerInc), uint32(lowerInf)
		if i == 1 {
			inc, inf = upperInc, upperInf
		}
		switch {
		case r.empty:
		case b.infinite:
			flags |= inf
		default:
			if b.inclusive {
				flags |= inc
			}
			if hashes[i], err = hashValueExtended(ctx, catalog.Type{Name: r.info.subtype}, "", b.val, seed); err != nil {
				return 0, hashes, err
			}
		}
	}
	return flags, hashes, nil
}

// hashRecordExtended is hash_record_extended (rowtypes.c).
func hashRecordExtended(ctx *Context, fields []catalog.Column, d Datum, seed uint64) (uint64, error) {
	vals, nulls, err := parseRecordText(d.Format())
	if err != nil {
		return 0, err
	}
	var result uint64
	for i, f := range fields {
		var h uint64
		if i < len(vals) && !nulls[i] {
			v, err := typedFieldInput(ctx, f.Type, vals[i], 0)
			if err != nil {
				return 0, err
			}
			if h, err = hashValueExtended(ctx, f.Type, f.Collation, v, seed); err != nil {
				return 0, err
			}
		}
		result = result*31 + h
	}
	return result, nil
}

// setPartitionHash chooses the extended hash function of a key column.
func setPartitionHash(im *catalog.InMemory, parent *catalog.Table, col *partition.KeyCol, opclass string) {
	if opclass != "" {
		if oid, ok := im.LookupOpClassSupportProcOID(opclass, 405, 2, parent.DBOid); ok {
			col.Hash = func(env partition.Env, v partition.Value, seed uint64) (uint64, error) {
				n, err := callPartitionSupport(partitionEnv(env, im), parent, oid, v.V.(Datum), NewIntDatum(int64(seed)))
				return uint64(n), err
			}
			return
		}
	}
	typ, collation := col.Type, col.Collation
	col.Hash = func(env partition.Env, v partition.Value, seed uint64) (uint64, error) {
		d := v.V.(Datum)
		if d.Kind == KindInt {
			switch typ.Name {
			case "int4", "integer", "int":
				return hashUint32Extended(uint32(d.Int), seed), nil
			case "int8", "bigint":
				return hashInt64Extended(d.Int, seed), nil
			}
		}
		return hashValueExtended(partitionEnv(env, im), typ, collation, d, seed)
	}
}

// callPartitionSupport calls a support function of a user's operator class.
func callPartitionSupport(ctx *Context, parent *catalog.Table, oid uint32, args ...Datum) (int64, error) {
	r := routineRegistry(ctx).LookupByOID(oid)
	if r == nil {
		return 0, partition.KeyError(parent)
	}
	d, err := executeStoredRoutine(r, args, ctx, 0)
	if err != nil {
		return 0, err
	}
	if d.IsNull() {
		return 0, &ExecError{Code: "XX000", Message: fmt.Sprintf("function %d returned NULL", oid)}
	}
	return d.Int, nil
}
