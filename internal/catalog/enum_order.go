package catalog

import (
	"cmp"
	"encoding/binary"
	"sync/atomic"
)

// ByOID returns the label with an OID, or nil.
func (et *EnumType) ByOID(oid uint32) *EnumValue {
	vals := et.Values
	if len(vals) == 0 {
		return nil
	}
	// CREATE TYPE takes the OIDs one after the other, and only even ones.
	if i := (oid - vals[0].OID) / 2; i < uint32(len(vals)) && vals[i].OID == oid {
		return &vals[i]
	}
	for i := range vals {
		if vals[i].OID == oid {
			return &vals[i]
		}
	}
	return nil
}

// ByLabel returns a label, or nil.
func (et *EnumType) ByLabel(label string) *EnumValue {
	if i := et.labelIndex(label); i >= 0 {
		return &et.Values[i]
	}
	return nil
}

// LiveEnum is the newest state of an enum type, with the changes of
// transactions in progress whoever asks, or nil.
func (c *InMemory) LiveEnum(oid uint32) *EnumType {
	if c == nil {
		return nil
	}
	c.rw.RLock()
	defer c.rw.RUnlock()
	for _, et := range c.live.enumTypes {
		if et.OID == oid {
			return et
		}
	}
	return nil
}

// EnumComparator orders the OIDs of the labels of an enum type as
// enum_cmp_internal does. An index is the same for all sessions, so it reads the
// live state. It can be shared.
type EnumComparator struct {
	cat  *InMemory
	oid  uint32
	last atomic.Pointer[EnumType]
}

// NewEnumComparator is the comparator for the type with OID oid.
func (c *InMemory) NewEnumComparator(oid uint32) *EnumComparator {
	return &EnumComparator{cat: c, oid: oid}
}

// Compare compares two OIDs. Those of even labels are in the order of the type.
// An OID that no label has comes after all others.
func (e *EnumComparator) Compare(a, b uint32) int {
	if a == b {
		return 0
	}
	if a%2 == 0 && b%2 == 0 {
		return cmp.Compare(a, b)
	}
	av, bv := e.value(a), e.value(b)
	switch {
	case av != nil && bv != nil:
		if av.SortOrder != bv.SortOrder {
			return cmp.Compare(av.SortOrder, bv.SortOrder)
		}
	case av != nil:
		return -1
	case bv != nil:
		return 1
	}
	return cmp.Compare(a, b)
}

func (e *EnumComparator) value(oid uint32) *EnumValue {
	et := e.last.Load()
	if et != nil {
		if v := et.ByOID(oid); v != nil {
			return v
		}
	}
	live := e.cat.LiveEnum(e.oid)
	if live == nil || live == et {
		return nil
	}
	e.last.Store(live)
	return live.ByOID(oid)
}

// CompareImages is Compare for the four bytes of stored values.
func (e *EnumComparator) CompareImages(a, b []byte) int {
	return e.Compare(binary.LittleEndian.Uint32(a), binary.LittleEndian.Uint32(b))
}

// Rank gives the places of the stored values in the order of the labels that exist
// now, false for an unknown one.
func (e *EnumComparator) Rank() func(image []byte) (uint64, bool) {
	et := e.cat.LiveEnum(e.oid)
	place := map[uint32]uint64{}
	if et != nil {
		for i := range et.Values {
			place[et.Values[i].OID] = uint64(i)
		}
	}
	return func(image []byte) (uint64, bool) {
		x, ok := place[binary.LittleEndian.Uint32(image)]
		return x, ok
	}
}
