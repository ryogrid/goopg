package executor

import (
	"encoding/binary"
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/utils/adt/array"
	"github.com/goopg/goopg/internal/utils/mmgr"
)

// colTypeInfo is the once-per-COLUMN resolution of everything the per-VALUE
// decode path used to re-derive from the column's type name on every row.
//
// The pattern is PostgreSQL's TupleDesc: `heap_deform_tuple` reads `attlen`,
// `attbyval` and `attalignby` from a descriptor resolved when the relation is
// opened, and touches no string
// (postgres/src/backend/access/common/heaptuple.c). goopg instead asked "what
// type is this?" by lowercasing `catalog.Type.Name` — a string — once in
// decodePhysicalPGValueMctxStyled, once in physicalPGTypeAlign and once in
// isTimestampTZTypeName, i.e. three scans of the same string per value. That
// measured 4.64 % of TPC-H Q14's CPU and 6.13 % of Q3's, across the scan, join
// and aggregate paths alike.
//
// This is memoisation of a pure function of catalog.Type, so the only hazard is
// staleness: it MUST be derived wherever the column list itself is resolved
// (an operator's Open), never cached against a table across DDL. An ALTER TABLE
// that changes a column's type re-resolves the column list, and therefore this.
type colTypeInfo struct {
	// lower is Type.Name. Note for an array column
	// catalog.Type.Name is the ELEMENT type name and IsArray carries the
	// array-ness, so `lower` alone never decides array handling — every
	// consumer checks t.IsArray first, exactly as before.
	lower string
	// align is physicalPGTypeAlign(Type).
	align int
	// isTSTZ is isTimestampTZTypeName(Type.Name).
	isTSTZ bool
	// isVarlena is catalog.PhysicalTypeIsVarlena(Type), the att_align_pointer
	// peek input. decodeRowRangeInfo asked for it PER VALUE — 6.22 s of
	// TPC-H's 117.56 s and 11.02 s of TPC-DS's 272.72 s — even on the path
	// where this struct was already in hand supplying `lower` and `align`.
	// The memo covered two of the three per-value string derivations and
	// this was the third.
	//
	// It is deliberately NOT derived from attLen == -1. The two disagree on
	// purpose: PhysicalTypeIsVarlena classifies `tid`, `money` and
	// `macaddr`/`macaddr8` as varlena although their typlen is fixed
	// (catalog/physical_align.go:78-84 argues that is harmless for THIS
	// consumer). Substituting the descriptor answer would move on-disk
	// offsets for those types — a wrong-answer change wearing a performance
	// change's clothes. TestColTypeInfoVarlenaMatchesLive pins the equality
	// against the live function so the two cannot drift.
	isVarlena bool
	// stored passes the value on as KindStored.
	stored bool

	// D-01 (MD-01): the PG TupleDesc descriptor fields the packed-row work
	// needs — `attlen`, `attbyval`, `attstorage`, mirroring
	// postgres/src/include/catalog/pg_attribute.h. They are DERIVED here,
	// not transcribed: `catalog.TypeNameToOID` maps the type name onto its
	// PG OID and `userTypeAttrsForOID` reads the single in-tree
	// transcription of pg_type.dat.
	//
	// That indirection is the point. The D-02 audit found FOUR independent
	// transcriptions of the same type list already in tree
	// (`encodeValuePGCtx`, `decodePhysicalPGValueLowered`,
	// `pgPhysicalTypeIsVarlena`, `catalog.PhysicalTypeAlign`), which
	// already disagree about the bare `float` spelling — a fifth written
	// beside them would be a drift hazard, not a convenience (03 §5,
	// REVIEW M-goopg-2).
	//
	// Nothing reads these yet; they are additive payload for D-03 onward.
	// The alignment answer deliberately stays on `align` above: unifying
	// alignment is D-09's job and it changes the on-disk format, which this
	// item does not.
	attLen     int16 // -1 == variable length (varlena)
	attByVal   bool
	attStorage byte // 'p' plain | 'e' external | 'x' extended | 'm' main

	// intWidth is 2, 4 or 8 when the column is a plain (non-array) integer
	// type whose decodePhysicalPGValueLowered arm is NewIntDatum over that
	// many little-endian bytes, else 0. decodeRowRangeInfo reads such a
	// column in place, as PG's fetch_att does for a by-value attribute
	// (postgres/src/include/access/tupmacs.h). See intWidthForLoweredName.
	intWidth uint8
	// isNumeric marks a plain (non-array) numeric/decimal column, which
	// decodeRowRangeInfo decodes in place when its payload fits the int64
	// mantissa fast path. See numericFastForLoweredName.
	isNumeric bool
	// skip marks a column no consumer of this scan reads (seqScanOp.readCols):
	// decodeRowRangeInfo walks past its bytes without decoding it, as PG's
	// slot_deform_heap_tuple walks every attribute before the last one it is
	// asked for but leaves a by-reference value as a pointer. Set per scan in
	// Open, only for a column skipAttrLen can measure.
	skip bool
	// skipLen is skipAttrLen's length rule resolved once for skipColumnRun
	// (M0122-0012 C35): the fixed width when positive, -1 for a varlena, 0
	// when the column cannot be measured without decoding.
	skipLen int16
	// class is Type.Class, and user the type of the values, or of the elements
	// of an array; nil if it is not resolved.
	class byte
	user  storedType
}

// storedType is a type of the user whose values have a stored form of their own, as the
// statement sees it.
type storedType interface {
	// decode reads a value, or an array if t is one.
	decode(t *catalog.Type, data []byte, st array.OutputStyle) (Datum, int, error)
	elemOID() uint32
	arrayTypeOID() uint32
	// encodeElem gives an element of an array.
	encodeElem(text string, pos int) ([]byte, error)
}

// storedType finds the type of a column with a Class, or nil.
func (ctx *Context) storedType(t *catalog.Type) storedType {
	switch t.Class {
	case catalog.ClassEnum:
		if s := ctx.enumState(t.Name); s != nil {
			return s
		}
	case catalog.ClassComposite:
		if s := ctx.rowState(t); s != nil {
			return s
		}
	case catalog.ClassRange, catalog.ClassRange8, catalog.ClassMultirange, catalog.ClassMultirange8:
		if s := ctx.rangeState(t); s != nil {
			return s
		}
	}
	return nil
}

// skipAttrLen is the byte length of a column's stored value at data, measured
// without decoding it, for decodeRowRangeInfo's skip arm. It follows goopg's
// physical encoding, not attLen alone: a varlena (catalog.PhysicalTypeIsVarlena)
// is sized from its header (VARSIZE_ANY), a by-value fixed type by its width.
// ok is false whenever the value cannot be measured that way — an external
// TOAST pointer, a truncated value, a fixed type passed by reference — and the
// caller then decodes it as usual.
func skipAttrLen(ci *colTypeInfo, data []byte) (int, bool) {
	if ci.isVarlena {
		return physicalPGVarlenaSize(data)
	}
	n := int(ci.intWidth)
	if n == 0 {
		if !ci.attByVal || ci.attLen <= 0 {
			return 0, false
		}
		n = int(ci.attLen)
	}
	if len(data) < n {
		return 0, false
	}
	return n, true
}

// colSkipLen resolves skipAttrLen's length rule for one column: -1 for a
// varlena, the fixed width for a by-value column, 0 when it cannot be walked.
func colSkipLen(ci *colTypeInfo) int16 {
	if ci.isVarlena {
		return -1
	}
	if ci.intWidth != 0 {
		return int16(ci.intWidth)
	}
	if ci.attByVal && ci.attLen > 0 {
		return ci.attLen
	}
	return 0
}

// skipColumnRun walks the run of consecutive skipped columns starting at i
// (and before end) and returns the first column it did not walk and the
// offset reached (M0122-0012 C35). It is decodeRowRangeInfo's skip arm —
// catalog.AttAlignPointer, then skipAttrLen — for a whole run at once, the
// shape of PG's slot_deform_heap_tuple step (att_align_pointer +
// att_addlength_pointer): the per-column info, bitmap and natts loads, the
// skipAttrLen call and the per-cell NullDatum copy were most of a skipped
// column's cost (TPC-H Q17's probe scan walks ~7 per lineitem row to reach
// l_partkey). A NULL column is walked without advancing. It stops, leaving
// that column to the general loop, at a column that is not skipped, has no
// skip length, or does not measure (a TOAST pointer, a truncated or exhausted
// tuple) — the general loop then gives it exactly the treatment it gave
// before. The caller clears the walked cells.
func skipColumnRun(info []colTypeInfo, data, bitmap []byte, i, end, off int) (int, int) {
	hasNulls := len(bitmap) > 0
	for ; i < end; i++ {
		ci := &info[i]
		if !ci.skip {
			break
		}
		if hasNulls && (bitmap[i>>3]>>(uint(i)&7))&1 == 0 {
			continue
		}
		if off >= len(data) {
			break
		}
		o, n := off, int(ci.skipLen)
		switch {
		case n > 0:
			if a := ci.align; a > 1 {
				o = (o + a - 1) &^ (a - 1)
			}
			if o >= len(data) || len(data)-o < n {
				return i, off
			}
		case n < 0:
			b := data[o]
			if b == 0 {
				if a := ci.align; a > 1 {
					o = (o + a - 1) &^ (a - 1)
				}
				if o >= len(data) {
					return i, off
				}
				b = data[o]
			}
			if b&0x01 == 0x01 {
				if b == 0x01 {
					return i, off
				}
				n = int(b >> 1)
				if n > len(data)-o {
					return i, off
				}
			} else {
				if len(data)-o < 4 {
					return i, off
				}
				n = int((binary.LittleEndian.Uint32(data[o:]) >> 2) & 0x3FFFFFFF)
				if n < 4 || n > len(data)-o {
					return i, off
				}
			}
		default:
			return i, off
		}
		off = o + n
	}
	return i, off
}

// skipColumnRunDisabled is the A/B and equivalence-test knob for C35.
var skipColumnRunDisabled = false

// physicalPGVarlenaSize is VARSIZE_ANY over a stored varlena header: the short
// 1-byte form, or the 4-byte form compressed or not (its size field counts the
// compressed bytes, which is what the tuple holds). An external TOAST pointer
// (header 0x01) is not measured.
func physicalPGVarlenaSize(data []byte) (int, bool) {
	if len(data) == 0 || data[0] == 0x01 {
		return 0, false
	}
	if data[0]&0x01 == 0x01 {
		total := int(data[0] >> 1)
		return total, total >= 1 && total <= len(data)
	}
	if len(data) < 4 {
		return 0, false
	}
	total := int((binary.LittleEndian.Uint32(data[:4]) >> 2) & 0x3FFFFFFF)
	return total, total >= 4 && total <= len(data)
}

// resolveColTypes is resolveColTypeInfo with the user's types that the session
// sees. The slice belongs to the caller, which may set skip in it.
func (ctx *Context) resolveColTypes(cols []catalog.Column) []colTypeInfo {
	info := resolveColTypeInfo(cols)
	for i := range info {
		if info[i].class != 0 {
			info[i].user = ctx.storedType(&cols[i].Type)
		}
	}
	return info
}

// colTypes is resolveColTypes for the statement, or nil if a decoder needs no
// more than cols: no column is of a user's type with a form of its own.
func (ctx *Context) colTypes(cols []catalog.Column) []colTypeInfo {
	user := false
	for i := range cols {
		user = user || cols[i].Type.Class != 0
	}
	if !user {
		return nil
	}
	return ctx.allColTypes(cols)
}

// allColTypes is resolveColTypes for the statement, which must not change it.
func (ctx *Context) allColTypes(cols []catalog.Column) []colTypeInfo {
	key := columnList{&cols[0], len(cols)}
	info, ok := ctx.userColTypes[key]
	if !ok {
		info = ctx.resolveColTypes(cols)
		if ctx.userColTypes == nil {
			ctx.userColTypes = map[columnList][]colTypeInfo{}
		}
		ctx.userColTypes[key] = info
	}
	return info
}

// decodeHeapTuple is DecodeHeapTupleRow for the columns of a user's table.
func (ctx *Context) decodeHeapTuple(cols []catalog.Column, tuple storage.HeapTuple) (Row, error) {
	row := make(Row, len(cols))
	return row, ctx.decodeHeapTupleInto(row, cols, tuple, nil)
}

func (ctx *Context) decodeHeapTupleInto(dst Row, cols []catalog.Column, tuple storage.HeapTuple, sctx *mmgr.Context) error {
	return decodeHeapTupleInfo(dst, cols, ctx.colTypes(cols), tuple, sctx)
}

// decodeValue decodes one stored value of a column of a user's table.
func (ctx *Context) decodeValue(t catalog.Type, data []byte, st array.OutputStyle) (Datum, error) {
	if t.Class != 0 {
		s := ctx.storedType(&t)
		if s == nil {
			return NullDatum, unresolvedType(t.Name)
		}
		d, _, err := s.decode(&t, data, st)
		return d, err
	}
	cols, row := []catalog.Column{{Type: t}}, Row{NullDatum}
	_, err := decodeRowRangeInfo(row, cols, nil, data, nil, 1, nil, st, 0, 1, 0)
	return row[0], err
}

// decodeUserValue reads a value of a column whose type has a class.
func decodeUserValue(c *catalog.Column, ci *colTypeInfo, data []byte, st array.OutputStyle) (Datum, int, error) {
	if ci == nil || ci.user == nil {
		if !c.Dropped {
			return Datum{}, 0, &ExecError{Code: "XX000", Message: fmt.Sprintf("the type %s of column \"%s\" is not resolved", c.Type.Name, c.Name)}
		}
		if c.Type.Class == catalog.ClassEnum && !c.Type.IsArray {
			return NullDatum, 4, nil
		}
		n, ok := physicalPGVarlenaSize(data)
		if !ok {
			return Datum{}, 0, fmt.Errorf("the value of a dropped column has no length")
		}
		return NullDatum, n, nil
	}
	return ci.user.decode(&c.Type, data, st)
}

// resolveColTypeInfo resolves one colTypeInfo per column. Call it once, from
// the operator's Open, and pass the slice down beside the column list. For a
// user's table use resolveColTypes.
func resolveColTypeInfo(cols []catalog.Column) []colTypeInfo {
	if len(cols) == 0 {
		return nil
	}
	info := make([]colTypeInfo, len(cols))
	for i := range cols {
		t := cols[i].Type
		lower := t.Name
		ta := colTypeDescriptor(t)
		info[i] = colTypeInfo{
			lower:      lower,
			align:      physicalPGTypeAlignLowered(t, lower),
			isTSTZ:     isTimestampTZTypeName(t.Name),
			isVarlena:  catalog.PhysicalTypeIsVarlena(t),
			attLen:     ta.TypLen,
			attByVal:   ta.TypByVal,
			attStorage: ta.TypStorage,
			intWidth:   intWidthForLoweredName(t, lower),
			isNumeric:  numericFastForLoweredName(t, lower),
			class:      t.Class,
		}
		info[i].skipLen = colSkipLen(&info[i])
	}
	return info
}

// enumTypeAttrs is the shape of every enum type.
var enumTypeAttrs = userTypeAttrs{TypLen: 4, TypByVal: true, TypAlign: 'i', TypStorage: 'p'}

// rowTypeAttrs is the shape of every composite type and of ranges of 8-byte values.
var rowTypeAttrs = userTypeAttrs{TypLen: -1, TypAlign: 'd', TypStorage: 'x'}

// colTypeDescriptor resolves one column type to its PG pg_type descriptor
// through the existing name -> OID -> attrs bridge, so this file adds no new
// transcription of pg_type.dat (D-01, REVIEW M-goopg-2).
//
// Arrays short-circuit: `catalog.Type` carries the ELEMENT name with
// `IsArray` beside it, so the OID lookup would answer with the element's
// descriptor. Every PG array type is a varlena (`typlen = -1`,
// `typbyval = false`, `typstorage = 'x'`) whatever its element is
// (postgres/src/include/catalog/pg_type.dat, the `_`-prefixed array rows),
// which is what an array column's stored form actually looks like here.
func colTypeDescriptor(t catalog.Type) userTypeAttrs {
	if t.Class != 0 && !t.IsArray {
		if t.Class == catalog.ClassEnum {
			return enumTypeAttrs
		} else if catalog.PhysicalTypeAlignName(t) == 4 {
			return userTypeAttrs{TypLen: -1, TypAlign: 'i', TypStorage: 'x'}
		}
		return rowTypeAttrs
	}
	if t.IsArray {
		// An array's typalign is its element's ('d' for _int8, _timestamptz,
		// …), the same rule catalog.PhysicalTypeAlign applies when the heap
		// codec places the value (M0149-0001g slice 14).
		align := byte('i')
		if catalog.PhysicalTypeAlignName(t) == 8 {
			align = 'd'
		}
		return userTypeAttrs{TypLen: -1, TypByVal: false, TypAlign: align, TypStorage: 'x'}
	}
	if len(t.Args) == 0 && strings.EqualFold(t.Name, "char") {
		return userTypeAttrsForOID(18) // the type of one byte, not char(n)
	}
	return userTypeAttrsForOID(catalog.TypeNameToOID(t.Name))
}

// isTSTZ is retained on colTypeInfo for callers outside the decode switch that
// need the answer without re-deriving it. The decode path itself no longer
// consults it: inside `case "timestamp", "timestamptz"` the lowered name is
// already exactly one of those literals, so a direct comparison is both
// cheaper and provably the same answer.
var _ = colTypeInfo{}.isTSTZ

// D-03 consumed two thirds of the D-01 payload: NewTupleDescFromColumns
// (packedtuple.go) reads `attLen` for PG's attcacheoff walk and for
// HEAP_HASVARWIDTH, and `attStorage` to reject a TOAST pointer packed into a
// plain column.
//
// `attByVal` still has no consumer, and the reason is structural rather than
// an oversight: PG reads attbyval in `fetchatt` (execTuples.c:1085) to decide
// whether the Datum IS the value or points at it, and goopg's decoder has no
// such fork — `decodePhysicalPGValueLowered` always materialises a Datum. It
// gains one at D-09/MD-1x, when the alignment codec unifies with PG's; keep it
// referenced until then so `unused` does not flag it.
var _ = colTypeInfo{}.attByVal

// decodeRowIntoInfo is DecodeRowIntoMctxPGTupleStyled with the per-column memo
// threaded through, for operators that resolved one at Open.
//
// The public entry points deliberately keep hardcoding `info = nil`: they have
// many callers outside any hot path, and resolving a memo per call would be a
// pessimisation for those. This sibling exists so a scan operator does not
// have to choose between the public API and the memo.
//
// PRECONDITION, and it is a wrong-answer one: `info` must have been resolved
// from the SAME slice as `cols`, because it is indexed positionally. Passing a
// memo built from a different column list decodes column i with column j's
// descriptor. Callers assert this with assertColInfoMatches in tests.
func decodeRowIntoInfo(dst Row, cols []catalog.Column, info []colTypeInfo, data, bitmap []byte, storedNatts int, sctx *mmgr.Context, st array.OutputStyle) error {
	_, err := decodeRowRangeInfo(dst, cols, info, data, bitmap, storedNatts, sctx, st, 0, len(cols), 0)
	return err
}

// colInfoMatches reports whether info was resolved from cols. It compares
// length and per-index type identity, which is exactly the invariant
// decodeRowIntoInfo's positional indexing depends on. Test-only helper kept
// beside the memo so a future refactor that changes one list and not the other
// fails loudly rather than decoding the wrong descriptor.
func colInfoMatches(cols []catalog.Column, info []colTypeInfo) bool {
	if info == nil {
		return true // nil is always safe: the decoder re-derives.
	}
	if len(info) != len(cols) {
		return false
	}
	for i := range cols {
		if info[i].lower != cols[i].Type.Name {
			return false
		}
	}
	return true
}

// intWidthForLoweredName returns the byte width decodePhysicalPGValueLowered
// reads for an integer type name, or 0. The name lists MUST stay the same as
// that switch's int2 / int4 / int8 arms; TestDeformIntFastArmMatchesDecoder
// pins the two together over every spelling.
func intWidthForLoweredName(t catalog.Type, lower string) uint8 {
	if t.IsArray {
		return 0
	}
	switch lower {
	case "int2", "smallint", "smallserial", "serial2":
		return 2
	case "int4", "integer", "int", "serial", "serial4":
		return 4
	case "int8", "bigint", "bigserial", "serial8":
		return 8
	}
	return 0
}

// numericFastForLoweredName reports whether decodePhysicalPGValueLowered's
// "numeric", "decimal" arm decodes this column. TestDeformNumericFastArmMatchesDecoder
// pins the in-place arm to that one.
func numericFastForLoweredName(t catalog.Type, lower string) bool {
	return !t.IsArray && (lower == "numeric" || lower == "decimal")
}
