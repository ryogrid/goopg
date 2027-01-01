package jit

import (
	"encoding/binary"
	"fmt"
	"math/bits"
	"slices"
	"unsafe"
)

// The groups of a KernelAgg with keys (03 §5.3). The kernel finds the group of a row in a
// table in the state block, by the values of its key columns as they are in the tuple. It
// adds nothing to it: a row with an unknown key is a redo row. The executor processes that
// row as any other, and then says which group it was (State.AddKey). So groups begin in the
// executor, in their order, and two keys can belong to one group: 1.0 and 1.00, or strings
// that differ only in trailing blanks.
//
// The table is open addressing with linear probing (simplehash.h), in an index of twice the
// size apart from the keys.

const (
	// MaxKeys is the number of grouping columns of a program.
	MaxKeys = 16
	// MaxGroups is the largest KernelProgram.Groups.
	MaxGroups = 1 << 15
	// groupStringBytes is the room for each key for its strings of more than 8 bytes.
	groupStringBytes = 64
)

// groupRow is what the kernel says of the row at which it stopped, if its key is not in the
// table. The groupKeys of the row follow.
type groupRow struct {
	Hash    uint64
	Unknown uint32
	_       uint32
}

// groupKey is a value of a key. A NULL has Aux -1 and Val 0.
//
//	bool, int, time  Val
//	dec              Val and Aux, the scale
//	str              Aux, the length; Val, the first 8 bytes, filled up with 0, the first one
//	                 the lowest; Off, where the string is: in the page, or in the table in the
//	                 block, there only if it has more than 8 bytes
type groupKey struct {
	Val int64
	Aux int32
	Off uint32
}

// An entry of the index is 0, or the number of the key from 1 on, with the highest 16 bits
// of the hash above it. A key is groupKeyHeader and its groupKeys.
type groupKeyHeader struct {
	Group uint32
	Slot  uint32 // of the index
}

const (
	groupRowSize       = 16
	groupKeySize       = 16
	groupKeyHeaderSize = 8
)

var (
	_ [groupRowSize]byte       = [unsafe.Sizeof(groupRow{})]byte{}
	_ [8]byte                  = [unsafe.Offsetof(groupRow{}.Unknown)]byte{}
	_ [groupKeySize]byte       = [unsafe.Sizeof(groupKey{})]byte{}
	_ [8]byte                  = [unsafe.Offsetof(groupKey{}.Aux)]byte{}
	_ [12]byte                 = [unsafe.Offsetof(groupKey{}.Off)]byte{}
	_ [groupKeyHeaderSize]byte = [unsafe.Sizeof(groupKeyHeader{})]byte{}
	_ [0]byte                  = [unsafe.Offsetof(groupKeyHeader{}.Group)]byte{}
)

// The offsets in a groupRow, a groupKey and a groupKeyHeader, for the provider.
const (
	GroupRowUnknown = 8
	GroupRowSize    = groupRowSize
	GroupKeyAux     = 8
	GroupKeyOff     = 12
	GroupKeySize    = groupKeySize
	GroupKeyHeader  = groupKeyHeaderSize
)

// GroupLayout is where the table of groups is in a state block. The states of the
// aggregates of all groups are at Layout.Aggs, one group after the other.
type GroupLayout struct {
	Row     int // groupRow and its keys
	Index   int // uint32[2 * Groups]
	Keys    int // [Groups] of KeySize bytes
	KeySize int
	Strings int // groupStringBytes * Groups
}

// layoutGroups adds the table to l at offset at, and returns the end.
func (p *KernelProgram) layoutGroups(l *GroupLayout, at int) int {
	l.Row = at
	l.Index = l.Row + groupRowSize + groupKeySize*len(p.Keys)
	l.KeySize = groupKeyHeaderSize + groupKeySize*len(p.Keys)
	l.Keys = align8(l.Index + 4*2*p.Groups)
	l.Strings = l.Keys + l.KeySize*p.Groups
	return l.Strings + groupStringBytes*p.Groups
}

// validateGroups checks what is not about a single step.
func (p *KernelProgram) validateGroups() error {
	switch {
	case p.Kind == KernelAggBatch:
		if len(p.Keys) > 0 || p.Groups <= 0 || p.Groups > MaxGroups {
			return fmt.Errorf("%d keys, room for %d groups", len(p.Keys), p.Groups)
		}
		return nil
	case len(p.Keys) == 0 && p.Groups == 0:
		return nil
	case len(p.Keys) == 0 || len(p.Keys) > MaxKeys || p.Kind != KernelAgg:
		return fmt.Errorf("%d keys", len(p.Keys))
	case p.Groups <= 0 || p.Groups > MaxGroups || bits.OnesCount(uint(p.Groups)) != 1:
		return fmt.Errorf("room for %d groups", p.Groups)
	}
	for i, r := range p.Keys {
		if int(r) >= len(p.Regs) || p.Regs[r] == ClassNone {
			return fmt.Errorf("key %d is register %d", i, r)
		}
		// Where a string is has to be known.
		if p.Regs[r] == ClassStr && slices.ContainsFunc(p.Steps, func(s Step) bool { return s.writes() && s.Out == r && s.Op != EEOP_SCAN_VAR }) {
			return fmt.Errorf("key %d is not a column", i)
		}
	}
	return nil
}

// The hash of a key, which the provider computes in the same way.
const (
	HashMul = 0xFF51AFD7ED558CCD - 1<<64 // of the finalizer of MurmurHash3
	HashAux = 0x9E3779B97F4A7C15 - 1<<64
)

func hashMix(h, x uint64) uint64 {
	m := int64(HashMul)
	h = (h ^ x) * uint64(m)
	return h ^ h>>32
}

// hashString hashes the bytes behind the first 8 of a longer string, in words of which the
// last one can overlap the one before.
func hashString(s []byte) (h uint64) {
	le := binary.LittleEndian
	at := 8
	for ; at+8 <= len(s); at += 8 {
		h = hashMix(h, le.Uint64(s[at:]))
	}
	if at < len(s) {
		h = hashMix(h, le.Uint64(s[len(s)-8:]))
	}
	return h
}

// groupValue is the key for a value of the class. It is not ok if the value is a string of
// less than 8 bytes in the first 8 of the page: a kernel reads the 8 bytes before its end.
func groupValue(class Class, v *regValue) (k groupKey, ok bool) {
	switch {
	case v.null:
		return groupKey{Aux: -1}, true
	case class == ClassDec:
		return groupKey{Val: v.val, Aux: v.aux}, true
	case class != ClassStr:
		return groupKey{Val: v.val}, true
	}
	var first [8]byte
	n := copy(first[:], v.str)
	k = groupKey{Val: int64(binary.LittleEndian.Uint64(first[:])), Aux: v.aux, Off: uint32(v.val)}
	return k, n == 0 || n == 8 || v.val >= 8
}

// lookup finds the group of the row in the table. It returns false for an unknown key, which
// it notes in groupRow, and for one that cannot be a key.
func (r *rowRun) lookup() bool {
	l := &r.layout.Groups
	keys := make([]groupKey, len(r.p.Keys))
	h := uint64(0)
	for i, reg := range r.p.Keys {
		v := &r.regs[reg]
		k, ok := groupValue(r.p.Regs[reg], v)
		if !ok {
			return false
		}
		aux := int64(HashAux)
		x := uint64(k.Val) + uint64(int64(k.Aux)*aux)
		if !v.null && r.p.Regs[reg] == ClassStr && len(v.str) > 8 {
			x ^= hashString(v.str)
		}
		keys[i], h = k, hashMix(h, x)
	}
	index := unsafe.Slice((*uint32)(unsafe.Pointer(&r.block[l.Index])), 2*r.p.Groups)
	for slot := h; ; slot++ {
		e := index[slot%uint64(len(index))]
		if e == 0 {
			break
		}
		if e>>16 != uint32(h>>48) {
			continue
		}
		at := l.Keys + l.KeySize*(int(e&0xFFFF)-1)
		known := unsafe.Slice((*groupKey)(unsafe.Pointer(&r.block[at+groupKeyHeaderSize])), len(keys))
		if slices.EqualFunc(known, keys, func(a, b groupKey) bool { return a.Val == b.Val && a.Aux == b.Aux }) && r.sameStrings(known) {
			r.group = int((*groupKeyHeader)(unsafe.Pointer(&r.block[at])).Group)
			return true
		}
	}
	row := (*groupRow)(unsafe.Pointer(&r.block[l.Row]))
	row.Hash, row.Unknown = h, 1
	copy(unsafe.Slice((*groupKey)(unsafe.Add(unsafe.Pointer(row), groupRowSize)), len(keys)), keys)
	return false
}

func (r *rowRun) sameStrings(known []groupKey) bool {
	for i, reg := range r.p.Keys {
		if v := &r.regs[reg]; !v.null && r.p.Regs[reg] == ClassStr && len(v.str) > 8 {
			if string(r.block[known[i].Off:][:len(v.str)]) != string(v.str) {
				return false
			}
		}
	}
	return true
}

// states are those of the aggregates of a group, in the block.
func (r *rowRun) states(group int) []AggState {
	return aggStates(r.block, r.layout, len(r.p.Aggs), group)
}

func aggStates(block []byte, l *Layout, aggs, group int) []AggState {
	if aggs == 0 {
		return nil
	}
	return unsafe.Slice((*AggState)(unsafe.Pointer(&block[l.Aggs+aggStateSize*aggs*group])), aggs)
}

// groupTable is what State knows of the table.
type groupTable struct {
	keys, strings int // that are used
	groups        int // the highest number, plus 1
}

func (s *State) groupRow() *groupRow {
	return (*groupRow)(unsafe.Pointer(&s.block[s.layout.Groups.Row]))
}

// UnknownKey reports whether RunAgg has stopped because it did not know the key of the row.
func (s *State) UnknownKey() bool {
	return len(s.program().Keys) > 0 && s.groupRow().Unknown != 0
}

// AddKey makes the unknown key at which RunAgg has stopped one of the group, whose number is
// less than KernelProgram.Groups. page is that of RunAgg. It returns false if there is no room.
func (s *State) AddKey(page []byte, group int) bool {
	p, l, row := s.program(), &s.layout.Groups, s.groupRow()
	if row.Unknown == 0 || group < 0 || group >= p.Groups {
		panic(fmt.Sprintf("jit: a key of group %d", group))
	}
	if s.table.keys == p.Groups {
		return false
	}
	at := l.Keys + l.KeySize*s.table.keys
	keys := unsafe.Slice((*groupKey)(unsafe.Pointer(&s.block[at+groupKeyHeaderSize])), len(p.Keys))
	copy(keys, unsafe.Slice((*groupKey)(unsafe.Add(unsafe.Pointer(row), groupRowSize)), len(p.Keys)))
	end := s.table.strings
	for i, reg := range p.Keys {
		k := &keys[i]
		if p.Regs[reg] != ClassStr {
			continue
		}
		off := k.Off
		if k.Off = 0; k.Aux > 8 {
			to := s.block[l.Strings+end : l.Strings+groupStringBytes*p.Groups]
			if len(to) < int(k.Aux) {
				return false
			}
			k.Off = uint32(l.Strings + end)
			end += copy(to, page[off:][:k.Aux])
		}
	}
	s.table = groupTable{keys: s.table.keys + 1, strings: end, groups: max(s.table.groups, group+1)}
	index := unsafe.Slice((*uint32)(unsafe.Pointer(&s.block[l.Index])), 2*p.Groups)
	slot := row.Hash % uint64(len(index))
	for index[slot] != 0 {
		slot = (slot + 1) % uint64(len(index))
	}
	index[slot] = uint32(row.Hash>>48)<<16 | uint32(s.table.keys)
	*(*groupKeyHeader)(unsafe.Pointer(&s.block[at])) = groupKeyHeader{Group: uint32(group), Slot: uint32(slot)}
	row.Unknown = 0
	return true
}

// ForgetKeys empties the table and clears all states.
func (s *State) ForgetKeys() {
	p, l := s.program(), &s.layout.Groups
	if len(p.Keys) == 0 {
		clear(s.GroupAggs(0))
		return
	}
	for i := range s.table.keys {
		slot := (*groupKeyHeader)(unsafe.Pointer(&s.block[l.Keys+l.KeySize*i])).Slot
		*(*uint32)(unsafe.Pointer(&s.block[l.Index+4*int(slot)])) = 0
	}
	clear(s.block[s.layout.Aggs:][:aggStateSize*len(p.Aggs)*s.table.groups])
	s.groupRow().Unknown = 0
	s.table = groupTable{}
}

// GroupAggs are the states of the aggregates of a group in the block, or those of a program
// without keys for group 0. The caller can change them between two calls.
func (s *State) GroupAggs(group int) []AggState {
	return aggStates(s.block, &s.layout, len(s.program().Aggs), group)
}

func (s *State) program() *KernelProgram { return s.kernel.Program.(*KernelProgram) }
