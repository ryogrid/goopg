package catalog

import (
	"cmp"
	"encoding/binary"
	"slices"
	"strconv"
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

// NameLabels replaces the OIDs in vals by the labels. It returns false if one does
// not exist.
func (et *EnumType) NameLabels(vals []string) bool {
	for i, s := range vals {
		oid, err := strconv.ParseUint(s, 10, 32)
		v := et.ByOID(uint32(oid))
		if err != nil || v == nil {
			return false
		}
		vals[i] = v.Label
	}
	return true
}

// RenameLabelInStats follows a new name of a label of et in the statistics, which
// have the labels in memory. replaced is called with what undoes each change.
func (c *InMemory) RenameLabelInStats(et *EnumType, from, to string, replaced func(undo func())) {
	c.mu.Lock()
	defer c.mu.Unlock()
	follow := func(t *Table) {
		old := t.Stats
		if old == nil {
			return
		}
		stats := *old
		changed := false
		for _, cols := range []*[]ColumnStats{&stats.Columns, &stats.InhColumns} {
			*cols = slices.Clone(*cols)
			for i := range min(len(*cols), len(t.Columns)) {
				ty := &t.Columns[i].Type
				if ty.Class != ClassEnum || ty.IsArray || c.enumOfTypeLocked(ty, et.DBOid) != et {
					continue
				}
				cs := &(*cols)[i]
				cs.MCV, cs.Histogram = slices.Clone(cs.MCV), slices.Clone(cs.Histogram)
				for j := range cs.MCV {
					if cs.MCV[j].Value == from {
						cs.MCV[j].Value, changed = to, true
					}
				}
				for j := range cs.Histogram {
					if cs.Histogram[j] == from {
						cs.Histogram[j], changed = to, true
					}
				}
			}
		}
		if changed {
			t.Stats = &stats
			replaced(func() {
				if t.Stats == &stats {
					t.Stats = old
				}
			})
		}
	}
	for _, t := range c.ns(et.DBOid).tables {
		follow(t)
	}
	for _, idx := range c.ns(et.DBOid).indexes {
		if idx.KeyRelation != nil {
			follow(idx.KeyRelation)
		}
	}
}
