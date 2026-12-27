package executor

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"sync/atomic"

	"github.com/goopg/goopg/internal/access/nbtree"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/utils/adt/array"
)

// An enum is stored as in PostgreSQL: the OID of its label in pg_enum, four bytes
// by value, also as an element of an array and as the key of an index. In memory it
// is a KindEnum, or its label in the text of an array.

// enumState is an enum type as the statement sees it, for its decoders and
// encoders.
type enumState struct {
	im   *catalog.InMemory
	seen atomic.Pointer[catalog.EnumType]
}

// enumState finds the type of a column of ClassEnum, or nil.
func (ctx *Context) enumState(typeName string) *enumState {
	if s, ok := ctx.enumStates[typeName]; ok {
		return s
	}
	var s *enumState
	if et, ok := enumInputType(ctx, typeName); ok {
		im, _ := underlyingInMemory(ctx.Catalog)
		s = &enumState{im: im}
		s.seen.Store(et)
	}
	if ctx.enumStates == nil {
		ctx.enumStates = map[string]*enumState{}
	}
	ctx.enumStates[typeName] = s
	return s
}

// forgetEnums follows DDL on types in the statement that it is part of: a function
// goes on with the new labels, also in the scans it has open.
func forgetEnums(ctx *Context) {
	for _, s := range ctx.enumStates {
		if s != nil {
			if et, ok := s.im.LookupEnumByOID(s.seen.Load().OID); ok {
				s.seen.Store(et)
			}
		}
	}
	for _, s := range ctx.rowStates {
		if s != nil {
			if d := newRowDesc(ctx, ctx.inMemory(), s.typ); d != nil {
				s.seen.Store(d)
			}
		}
	}
	clear(ctx.enumStates)
	clear(ctx.rowStates)
	clear(ctx.rangeStates)
	clear(ctx.userColTypes)
}

// value is the label with an OID. After waiting for a lock and in a unique check a
// statement reads rows newer than itself, which can have a label it does not see:
// the live state knows it.
func (s *enumState) value(oid uint32) (*catalog.EnumValue, error) {
	et := s.seen.Load()
	if v := et.ByOID(oid); v != nil {
		return v, nil
	}
	if live := s.im.LiveEnum(et.OID); live != nil {
		if v := live.ByOID(oid); v != nil {
			s.seen.Store(live)
			return v, nil
		}
	}
	return nil, &ExecError{Code: "22P03", Message: fmt.Sprintf("invalid internal value for enum: %d", oid)}
}

// decode reads a value, or an array if t is one.
func (s *enumState) decode(t *catalog.Type, data []byte, st array.OutputStyle) (Datum, int, error) {
	if t.IsArray {
		if len(data) >= 13 && data[0] == 0x01 { // a TOAST pointer
			return NewToastPointerDatum(bytes.Clone(data[1:13])), 13, nil
		}
		return decodeArrayValuePGStyled(*t, data, s.arrayStyle(st))
	}
	if len(data) < 4 {
		return NullDatum, 0, fmt.Errorf("truncated enum value")
	}
	v, err := s.value(binary.LittleEndian.Uint32(data))
	if err != nil {
		return NullDatum, 0, err
	}
	return NewEnumDatum(v), 4, nil
}

func (s *enumState) arrayStyle(st array.OutputStyle) array.OutputStyle {
	st.Elem = &array.ElemReader{Align: 4, Text: func(data []byte) (string, int, error) {
		if len(data) < 4 {
			return "", 0, fmt.Errorf("truncated enum value")
		}
		v, err := s.value(binary.LittleEndian.Uint32(data))
		if err != nil {
			return "", 0, err
		}
		return v.Label, 4, nil
	}}
	return st
}

func (s *enumState) elemOID() uint32 { return s.seen.Load().OID }

func (s *enumState) arrayTypeOID() uint32 { return s.seen.Load().ArrayOID }

func (s *enumState) encodeElem(text string, pos int) ([]byte, error) {
	oid, err := s.oidOf(text, pos)
	return binary.LittleEndian.AppendUint32(nil, oid), err
}

// labelOfValue finds the label of a value that exists, which can be newer than et, as
// for enumState.value: arrays and composite values have it as text. What a user wrote
// goes through enumIn.
func labelOfValue(im *catalog.InMemory, et *catalog.EnumType, label string) *catalog.EnumValue {
	if v := et.ByLabel(label); v != nil {
		return v
	}
	if live := im.LiveEnum(et.OID); live != nil {
		return live.ByLabel(label)
	}
	return nil
}

// oidOf is the OID to store for a label.
func (s *enumState) oidOf(label string, pos int) (uint32, error) {
	et := s.seen.Load()
	v := labelOfValue(s.im, et, label)
	if v == nil {
		return 0, &ExecError{Code: "22P02", Pos: pos, Message: fmt.Sprintf("invalid input value for enum %s: \"%s\"", et.Name, label)}
	}
	return v.OID, nil
}

// encodeEnum is the stored form of a value of the enum type t.
func encodeEnum(ctx *Context, t *catalog.Type, d Datum, pos int) ([]byte, error) {
	s := ctx.enumState(t.Name)
	if s == nil {
		return nil, unresolvedType(t.Name)
	}
	var oid uint32
	var err error
	switch d.Kind {
	case KindEnum:
		oid = d.EnumOID()
		_, err = s.value(oid)
	case KindString:
		oid, err = s.oidOf(d.StringValue(), pos)
	default:
		err = fmt.Errorf("expected a value of enum %s, got kind %d", t.Name, d.Kind)
	}
	if err != nil {
		return nil, err
	}
	return binary.LittleEndian.AppendUint32(nil, oid), nil
}

func unresolvedType(name string) error {
	return &ExecError{Code: "XX000", Message: fmt.Sprintf("the type %s is not resolved", name)}
}

// indexHasUserKey reports whether a key of idx has a type with a Class.
func indexHasUserKey(im *catalog.InMemory, idx *catalog.Index) bool {
	for i, name := range idx.Columns {
		var col *catalog.Column
		if name == "" {
			col, _, _ = pgIndexExprKey(im, idx, i)
		} else {
			col = findColumnByName(idx.Table, name)
		}
		if col != nil && col.Type.Class != 0 {
			return true
		}
	}
	return false
}

// keyAttr describes key i of idx for a type without a comparator for its image.
func keyAttr(idx *catalog.Index, i int, a userTypeAttrs, compare nbtree.PGAttrComparator) nbtree.PGKeyAttr {
	alignBy, err := nbtree.PGAlignBy(a.TypAlign)
	if err != nil {
		alignBy = 4
	}
	return nbtree.PGKeyAttr{
		PGIndexAttr: nbtree.PGIndexAttr{Len: a.TypLen, ByVal: a.TypByVal, AlignBy: alignBy, Storage: a.TypStorage},
		Compare:     compare,
		Desc:        i < len(idx.ColDescending) && idx.ColDescending[i],
		NullsFirst:  i < len(idx.ColNullsFirst) && idx.ColNullsFirst[i],
	}
}

func (ctx *Context) inMemory() *catalog.InMemory {
	if ctx == nil {
		return nil
	}
	im, _ := underlyingInMemory(ctx.Catalog)
	return im
}
