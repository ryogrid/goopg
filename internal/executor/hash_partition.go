// hash_partition.go — Jenkins Bob hash and hash_combine64 for satisfies_hash_partition.
// Mirrors postgres/src/common/hashfn.c and postgres/src/include/common/hashfn.h.
// M0097-0027.
package executor

import (
	"encoding/binary"
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

const hashPartitionSeed uint64 = 0x7A5B22367996DCFD

// pgHashCombine64 is hash_combine64 from hashfn.h.
func pgHashCombine64(a, b uint64) uint64 {
	a ^= b + 0x49a0f4dd15e5a8e3 + (a << 54) + (a >> 7)
	return a
}

// pgHashMix is the Jenkins mix step used in hash_bytes_extended.
func pgHashMix(a, b, c *uint32) {
	*a -= *c
	*a ^= (*c<<4 | *c>>28)
	*c += *b
	*b -= *a
	*b ^= (*a<<6 | *a>>26)
	*a += *c
	*c -= *b
	*c ^= (*b<<8 | *b>>24)
	*b += *a
	*a -= *c
	*a ^= (*c<<16 | *c>>16)
	*c += *b
	*b -= *a
	*b ^= (*a<<19 | *a>>13)
	*a += *c
	*c -= *b
	*c ^= (*b<<4 | *b>>28)
	*b += *a
}

// pgHashFinal is the Jenkins final avalanche step.
func pgHashFinal(a, b, c *uint32) {
	*c ^= *b
	*c -= (*b<<14 | *b>>18)
	*a ^= *c
	*a -= (*c<<11 | *c>>21)
	*b ^= *a
	*b -= (*a<<25 | *a>>7)
	*c ^= *b
	*c -= (*b<<16 | *b>>16)
	*a ^= *c
	*a -= (*c<<4 | *c>>28)
	*b ^= *a
	*b -= (*a<<14 | *a>>18)
	*c ^= *b
	*c -= (*b<<24 | *b>>8)
}

// pgHashInt8 is hashint8 from postgres/src/backend/access/hash/hashfunc.c:84.
// The lohalf/hihalf xor keeps the hash compatible with hashint4/hashint2 for
// logically equal inputs (the cross-type hash-join requirement); the final step
// is hash_uint32(lohalf) == hash_bytes_uint32(lohalf) (common/hashfn.c:609),
// whose low 32 bits equal hash_bytes_extended of the 4-byte little-endian
// value with seed 0 (hash_bytes_uint32's own doc: "same result as
// hash_bytes(&k, sizeof(uint32))"). M0134-0071 Bucket A: LANGUAGE internal
// dispatch for the equivclass int8alias1 hash function.
func pgHashInt8(val int64) uint32 {
	lohalf := uint32(val)
	hihalf := uint32(val >> 32)
	if val >= 0 {
		lohalf ^= hihalf
	} else {
		lohalf ^= ^hihalf
	}
	var buf [4]byte
	binary.LittleEndian.PutUint32(buf[:], lohalf)
	return uint32(hashBytesExtended(buf[:], 0))
}

// oldHashBytesExtended places the rows of hash partitions whose bounds are in
// goopg's old form. It was meant to be hash_bytes_extended, but adds the seed to
// the wrong words and does not mix it in, see hashBytesExtended.
func oldHashBytesExtended(k []byte, seed uint64) uint64 {
	keylen := uint32(len(k))
	var a, b, c uint32
	a = 0x9e3779b9 + keylen + 3923095
	b = a
	c = a
	if seed != 0 {
		c += uint32(seed >> 32)
		b += uint32(seed)
	}

	for len(k) >= 12 {
		a += binary.LittleEndian.Uint32(k[0:4])
		b += binary.LittleEndian.Uint32(k[4:8])
		c += binary.LittleEndian.Uint32(k[8:12])
		pgHashMix(&a, &b, &c)
		k = k[12:]
	}

	switch len(k) {
	case 11:
		c += uint32(k[10]) << 24
		fallthrough
	case 10:
		c += uint32(k[9]) << 16
		fallthrough
	case 9:
		c += uint32(k[8]) << 8
		fallthrough
	case 8:
		b += uint32(k[7]) << 24
		fallthrough
	case 7:
		b += uint32(k[6]) << 16
		fallthrough
	case 6:
		b += uint32(k[5]) << 8
		fallthrough
	case 5:
		b += uint32(k[4])
		fallthrough
	case 4:
		a += uint32(k[3]) << 24
		fallthrough
	case 3:
		a += uint32(k[2]) << 16
		fallthrough
	case 2:
		a += uint32(k[1]) << 8
		fallthrough
	case 1:
		a += uint32(k[0])
	}

	pgHashFinal(&a, &b, &c)
	return (uint64(b) << 32) | uint64(c)
}

// oldHashUint32Extended is oldHashBytesExtended for four bytes, see
// hashUint32Extended.
func oldHashUint32Extended(k uint32, seed uint64) uint64 {
	var a, b, c uint32
	a = 0x9e3779b9 + 4 + 3923095
	b = a
	c = a
	if seed != 0 {
		c += uint32(seed >> 32)
		b += uint32(seed)
		pgHashMix(&a, &b, &c)
	}
	a += k
	pgHashFinal(&a, &b, &c)
	return (uint64(b) << 32) | uint64(c)
}

// hashPartitionFallbackWord is the word hashed for a partition key type with no
// PG-compatible hash here. A time value keeps the word it had when KindTime held
// Unix nanoseconds, so rows already stored in hash partitions are still found.
// PG hashes these types differently (M0149-0001h1a50).
func hashPartitionFallbackWord(d Datum) uint32 {
	if d.Kind == KindTime && !d.IsTimestampNotFinite() {
		return uint32(d.TimeValue().UnixNano())
	}
	return uint32(d.Int)
}

// computeHashPartitionRowHash is the hash function of partitioned tables in the
// old form. It must not change, or their rows are looked for in other partitions.
func computeHashPartitionRowHash(tbl *catalog.Table, im *catalog.InMemory, ctx *Context, pos int, resolveKey func(i int) (Datum, error)) (uint64, error) {
	var rowHash uint64
	numKeys := len(tbl.PartitionKey)
	for i := 0; i < numKeys; i++ {
		valDatum, verr := resolveKey(i)
		if verr != nil {
			return 0, verr
		}
		if valDatum.IsNull() {
			continue // NULL values are skipped (PG behavior)
		}
		opClass := ""
		if i < len(tbl.PartitionKeyOpClasses) {
			opClass = tbl.PartitionKeyOpClasses[i]
		}
		var h uint64
		if opClass != "" && im != nil && ctx != nil {
			// Custom operator class: look up FUNCTION 2 and call it(val, seed).
			hashFuncName, hasFn := im.LookupOpClassHashFunc(opClass)
			if hasFn {
				routines := routineRegistry(ctx)
				if routines != nil {
					rs := routines.LookupByName(parser.ObjectName{Name: hashFuncName})
					seedDatum := NewIntDatum(int64(hashPartitionSeed))
					var bestRoutine *catalog.Routine
					for _, r := range rs {
						if len(r.ArgTypes) == 2 {
							bestRoutine = r
							break
						}
					}
					if bestRoutine != nil {
						hResult, herr := executeStoredRoutine(bestRoutine, []Datum{valDatum, seedDatum}, ctx, pos)
						if herr != nil {
							return 0, herr
						}
						if !hResult.IsNull() {
							h = uint64(hResult.Int)
						}
					}
				}
			}
		} else {
			// Default hash: type-based built-in hash functions.
			colType := ""
			if i < len(tbl.PartitionKey) {
				for _, col := range tbl.Columns {
					if strings.EqualFold(col.Name, tbl.PartitionKey[i]) {
						colType = strings.ToLower(col.Type.Name)
						break
					}
				}
			}
			switch {
			case colType == "int4" || colType == "integer" || colType == "int" || valDatum.Kind == KindInt:
				h = oldHashUint32Extended(uint32(valDatum.Int), hashPartitionSeed)
			case colType == "text" || colType == "varchar" || colType == "bpchar" || valDatum.Kind == KindString:
				h = oldHashBytesExtended([]byte(valDatum.StringValue()), hashPartitionSeed)
			default:
				h = oldHashUint32Extended(hashPartitionFallbackWord(valDatum), hashPartitionSeed)
			}
		}
		rowHash = pgHashCombine64(rowHash, h)
	}
	return rowHash, nil
}

// evalSatisfiesHashPartition is satisfies_hash_partition (partbounds.c). With
// VARIADIC the values are the elements of the fourth argument.
func evalSatisfiesHashPartition(x *optimizer.FuncCall, slot SlotView, ctx *Context) (Datum, error) {
	fail := func(format string, args ...any) (Datum, error) {
		return NullDatum, &ExecError{Code: "22023", Message: fmt.Sprintf(format, args...)}
	}
	if len(x.Args) < 3 {
		return NullDatum, &ExecError{Code: "42883", Pos: x.Pos(), Message: "function satisfies_hash_partition does not exist"}
	}
	args := make([]Datum, len(x.Args))
	for i, a := range x.Args {
		var err error
		if args[i], err = evalExprSlot(a, slot, ctx); err != nil {
			return NullDatum, err
		}
	}
	if args[0].IsNull() || args[1].IsNull() || args[2].IsNull() {
		return NewBoolDatum(false), nil
	}
	modulus, remainder := args[1].Int, args[2].Int
	switch {
	case modulus <= 0:
		return fail("modulus for hash partition must be an integer value greater than zero")
	case remainder < 0:
		return fail("remainder for hash partition must be an integer value greater than or equal to zero")
	case remainder >= modulus:
		return fail("remainder for hash partition must be less than modulus")
	}
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok {
		return NewBoolDatum(false), nil
	}
	tbl, ok := im.LookupTableByOID(uint32(args[0].Int), ctxSeqDBOid(ctx))
	if !ok || tbl.OID == 0 {
		return NullDatum, &ExecError{Code: "XX000", Message: fmt.Sprintf("could not open relation with OID %d", args[0].Int)}
	}
	if !strings.EqualFold(tbl.PartitionMethod, "hash") {
		return fail("\"%s\" is not a hash partitioned table", tbl.Name)
	}
	d, err := describePartitions(ctx, tbl)
	if err != nil {
		return NullDatum, err
	}
	keys, natts := args[3:], len(d.Key.Cols)
	typeOf := func(e optimizer.Expr) catalog.Type {
		if _, isNull := e.(*optimizer.NullConst); isNull {
			return catalog.Type{Name: "unknown"}
		}
		t, ok := optimizer.ExprResultType(e)
		if !ok {
			t = optimizer.ExprType(e)
		}
		cast, _ := e.(*optimizer.CastExpr)
		if strings.EqualFold(t.Name, "char") && (len(t.Args) > 0 || cast != nil && cast.Typmod != 0) {
			t.Name = "bpchar" // "char" alone is the type of one byte
		}
		t.Args = nil
		if s, isArray := strings.CutSuffix(t.Name, "[]"); isArray {
			t.IsArray, t.Name = true, s
		}
		return t
	}
	// The parser has already spread VARIADIC ARRAY[...].
	var elem catalog.Type
	spread := false
	if x.Variadic && len(keys) == 1 {
		if elem = typeOf(x.Args[3]); elem.IsArray {
			spread, elem.IsArray = true, false
		}
	}
	if !x.Variadic && len(keys) != natts {
		return fail("number of partitioning columns (%d) does not match number of partition keys provided (%d)", natts, len(keys))
	}
	for i := range natts {
		kt, err := partitionKeyTypeOf(im, tbl, d.Key, i)
		if err != nil {
			return NullDatum, err
		}
		at := elem
		if !spread {
			if i >= len(keys) {
				break
			}
			at = typeOf(x.Args[3+i])
		}
		if at.Name == "" {
			continue
		}
		oid := columnTypeOID(im, tbl, at)
		same := oid == kt.oid
		if !x.Variadic {
			// IsBinaryCoercible
			same = same || kt.oid == catalog.OIDText && oid == catalog.OIDVarChar ||
				kt.oid == catalog.OIDVarChar && oid == catalog.OIDText || kt.opcintype != 0 && kt.opcintype == oid
		}
		if !same {
			name := "column %d of the partition key has type %s, but supplied value is of type %s"
			if x.Variadic {
				name = "column %d of the partition key has type \"%s\", but supplied value is of type \"%s\""
			}
			argName := "unknown"
			if at.Name != "unknown" {
				argName = formatTypeWithTypmod(ctx, oid, -1)
			}
			return fail(name, i+1, formatTypeWithTypmod(ctx, kt.oid, -1), argName)
		}
	}
	if spread {
		if keys[0].IsNull() {
			return NewBoolDatum(false), nil
		}
		elems := parseTextArrayElems(keys[0].Format())
		keys = make([]Datum, len(elems))
		for i, e := range elems {
			if !e.Quoted && strings.EqualFold(e.Text, "null") {
				keys[i] = NullDatum
			} else if keys[i], err = typedFieldInput(ctx, elem, e.Text, x.Pos()); err != nil {
				return NullDatum, err
			}
		}
	}
	if len(keys) != natts {
		return fail("number of partitioning columns (%d) does not match number of partition keys provided (%d)", natts, len(keys))
	}
	vals, err := partitionKeyValues(ctx, d.Key, keys)
	if err != nil {
		return NullDatum, err
	}
	h, err := d.Key.Hash(ctx, vals)
	if err != nil {
		return NullDatum, err
	}
	return NewBoolDatum(h%uint64(modulus) == uint64(remainder)), nil
}

// columnTypeOID is the atttypid of a column of type typ in tbl.
func columnTypeOID(im *catalog.InMemory, tbl *catalog.Table, typ catalog.Type) uint32 {
	return uint32(buildUserPGAttributeRow(im, tbl, catalog.Column{Name: "k", Type: typ, DeclaredTypeName: typ.Name})[2].Int)
}
