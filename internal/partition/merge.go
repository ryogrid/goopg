package partition

import "slices"

// Join is the type of a join as the merge of bounds sees it.
type Join int8

const (
	Inner Join = iota // or semi
	Left              // or anti: all rows of the outer side
	Full
)

// Side is one side of a join: its bounds, the number of its partitions, and
// which of them have no rows (is_dummy_partition).
type Side struct {
	Bounds *BoundInfo
	Parts  int
	Empty  func(i int) bool
}

// partitionMap is PartitionMap: for each partition of one side the partition of
// the join that it went into.
type partitionMap struct {
	Side
	merged []int  // merged_indexes
	paired []bool // merged: with a partition of the other side, not with nothing
	// old has the number that a partition had before it was given another one.
	old        []int
	remapped   bool
	hasDefault bool
}

func newPartitionMap(s Side) *partitionMap {
	none := slices.Repeat([]int{-1}, s.Parts)
	return &partitionMap{Side: s, merged: none, old: slices.Clone(none), paired: make([]bool, s.Parts),
		// A default partition that is empty is none.
		hasDefault: s.Bounds.DefaultIndex >= 0 && !s.Empty(s.Bounds.DefaultIndex)}
}

type merger struct {
	key          *Key
	env          Env
	join         Join
	outer, inner *partitionMap
	next         int
	def, null    int
	datums       [][]Value
	indexes      []int
}

// Merge is partition_bounds_merge: the bounds of the join of two tables with the
// same kind of key, and for each partition of the join those of the two sides that
// make it, -1 for none. It is nil if a partition would have to be joined with
// several of the other side.
func (k *Key) Merge(env Env, outer, inner Side, join Join) (*BoundInfo, [][2]int, error) {
	m := &merger{key: k, env: env, join: join, outer: newPartitionMap(outer), inner: newPartitionMap(inner), def: -1, null: -1}
	var ok bool
	var err error
	switch k.Strategy {
	case List:
		ok, err = m.lists()
	case Range:
		ok, err = m.ranges()
	}
	if !ok || err != nil || m.next == 0 {
		return nil, nil, err
	}
	return m.result()
}

// match is merge_matching_partitions; it is -1 if the two cannot be joined.
func (m *merger) match(o, i int) int {
	a, b := m.outer, m.inner
	switch x, y := a.merged[o], b.merged[i]; {
	case x >= 0 && y >= 0:
		if x == y {
			return x
		}
		if a.paired[o] || b.paired[i] {
			return -1
		}
		// Both were joined with nothing. The smaller number keeps the order of
		// list partitions, which is that of their smallest values.
		a.paired[o], b.paired[i] = true, true
		if x < y {
			b.merged[i], b.old[i], b.remapped = x, y, true
			return x
		}
		a.merged[o], a.old[o], a.remapped = y, x, true
		return y
	case x < 0 && y < 0:
		a.merged[o], b.merged[i] = m.next, m.next
		m.next++
	case x >= 0 && !a.paired[o]:
		b.merged[i] = x
	case y >= 0 && !b.paired[i]:
		a.merged[o] = y
	default:
		return -1
	}
	a.paired[o], b.paired[i] = true, true
	return a.merged[o]
}

// alone is merge_partition_with_dummy, for a partition that may have been given
// a number already.
func (m *merger) alone(p *partitionMap, i int) int {
	if p.merged[i] < 0 {
		p.merged[i] = m.next
		m.next++
	}
	return p.merged[i]
}

// outerOnly is process_outer_partition, for values that no partition of the
// inner side has but its default one. ok is false if the merge fails.
func (m *merger) outerOnly(o int) (at int, ok bool) {
	if m.inner.hasDefault {
		if m.outer.hasDefault {
			return -1, false // the inner default partition would have two partners
		}
		if at = m.match(o, m.inner.Bounds.DefaultIndex); at >= 0 && m.join == Full {
			m.def = at // it has all keys of the default partition
		}
		return at, at >= 0
	}
	if m.join == Inner {
		return -1, true
	}
	return m.alone(m.outer, o), true
}

// innerOnly is process_inner_partition.
func (m *merger) innerOnly(i int) (at int, ok bool) {
	if m.outer.hasDefault {
		if m.inner.hasDefault {
			return -1, false
		}
		if at = m.match(m.outer.Bounds.DefaultIndex, i); at >= 0 && m.join != Inner {
			m.def = at
		}
		return at, at >= 0
	}
	if m.join != Full {
		return -1, true
	}
	return m.alone(m.inner, i), true
}

// lists is merge_list_bounds.
func (m *merger) lists() (bool, error) {
	a, b := m.outer, m.inner
	next := func(p *partitionMap, pos int) int {
		for pos < len(p.Bounds.Datums) && p.Empty(p.Bounds.Indexes[pos]) {
			pos++
		}
		return pos
	}
	o, i := next(a, 0), next(b, 0)
	for o < len(a.Bounds.Datums) || i < len(b.Bounds.Datums) {
		// The side that ends first has a last value that is above all others.
		c := 1
		if i >= len(b.Bounds.Datums) {
			c = -1
		} else if o < len(a.Bounds.Datums) {
			var err error
			if c, err = m.key.Cols[0].compare(m.env, a.Bounds.Datums[o][0], b.Bounds.Datums[i][0]); err != nil {
				return false, err
			}
		}
		at, ok := -1, true
		var datum []Value
		switch {
		case c == 0:
			at = m.match(a.Bounds.Indexes[o], b.Bounds.Indexes[i])
			ok, datum = at >= 0, a.Bounds.Datums[o]
			o, i = next(a, o+1), next(b, i+1)
		case c < 0:
			at, ok = m.outerOnly(a.Bounds.Indexes[o])
			datum = a.Bounds.Datums[o]
			o = next(a, o+1)
		default:
			at, ok = m.innerOnly(b.Bounds.Indexes[i])
			datum = b.Bounds.Datums[i]
			i = next(b, i+1)
		}
		if !ok {
			return false, nil
		}
		if at >= 0 && at != m.def {
			m.datums, m.indexes = append(m.datums, datum), append(m.indexes, at)
		}
	}
	m.nulls()
	m.defaults()
	return true, nil
}

// nulls is merge_null_partitions. A null joins with nothing, so that partitions
// that have only nulls are read by outer joins only.
func (m *merger) nulls() {
	left := func(p *partitionMap) int {
		if n := p.Bounds.NullIndex; n >= 0 && !p.Empty(n) && p.merged[n] < 0 {
			return n
		}
		return -1
	}
	o, i := left(m.outer), left(m.inner)
	switch {
	case o >= 0 && i >= 0 && m.join != Inner:
		m.null = m.match(o, i)
	case o >= 0 && i < 0 && m.join != Inner:
		m.null = m.alone(m.outer, o)
	case i >= 0 && o < 0 && m.join == Full:
		m.null = m.alone(m.inner, i)
	}
}

// defaults is merge_default_partitions.
func (m *merger) defaults() {
	o, i := m.outer.Bounds.DefaultIndex, m.inner.Bounds.DefaultIndex
	switch {
	case m.outer.hasDefault && m.inner.hasDefault:
		m.def = m.match(o, i)
	case m.outer.hasDefault && m.join != Inner:
		m.def = m.alone(m.outer, o)
	case m.inner.hasDefault && m.join == Full:
		m.def = m.alone(m.inner, i)
	}
}

// rangePart is a partition with its bounds; index is -1 after the last one.
type rangePart struct {
	index        int
	lower, upper []Value
}

// nextRange is get_range_partition: the first partition with rows whose lower
// bound is at pos or above, and the place to go on.
func (p *partitionMap) nextRange(pos int) (rangePart, int) {
	for b := p.Bounds; pos+1 < len(b.Datums); {
		part := rangePart{b.Indexes[pos+1], b.Datums[pos], b.Datums[pos+1]}
		pos++
		if pos+1 < len(b.Datums) && b.Indexes[pos+1] < 0 {
			pos++ // a gap, where the next bound is a lower one
		}
		if !p.Empty(part.index) {
			return part, pos
		}
	}
	return rangePart{index: -1}, pos
}

// ranges is merge_range_bounds.
func (m *merger) ranges() (bool, error) {
	var failed error
	compare := func(a []Value, lowerA bool, b []Value, lowerB bool) int {
		c, err := m.key.compareBounds(m.env, a, lowerA, b, lowerB)
		if err != nil {
			failed = err
		}
		return c
	}
	o, opos := m.outer.nextRange(0)
	i, ipos := m.inner.nextRange(0)
	for o.index >= 0 || i.index >= 0 {
		// compare_range_partitions
		overlap, lower, upper := false, 0, 0
		switch {
		case o.index < 0:
			upper = 1
		case i.index < 0:
			upper = -1
		case compare(o.upper, false, i.lower, true) < 0:
			upper = -1
		case compare(o.lower, true, i.upper, false) > 0:
			upper = 1
		default:
			overlap = true
			lower, upper = compare(o.lower, true, i.lower, true), compare(o.upper, false, i.upper, false)
		}
		at, ok := -1, true
		var merged rangePart
		switch {
		case overlap:
			at = m.match(o.index, i.index)
			// get_merged_range_bounds
			merged = o
			if m.join == Inner && lower <= 0 || m.join == Full && lower >= 0 {
				merged.lower = i.lower
			}
			if m.join == Inner && upper >= 0 || m.join == Full && upper <= 0 {
				merged.upper = i.upper
			}
			lastO, lastI := o.upper, i.upper
			o, opos = m.outer.nextRange(opos)
			i, ipos = m.inner.nextRange(ipos)
			// A partition that reaches into the next one of the other side, or
			// into its default one, has two partners.
			ok = at >= 0 && !(upper > 0 && i.index >= 0 && compare(lastO, false, i.lower, true) > 0) &&
				!(upper < 0 && o.index >= 0 && compare(o.lower, true, lastI, false) < 0) &&
				!(m.outer.hasDefault && (lower > 0 || upper < 0)) &&
				!(m.inner.hasDefault && (lower < 0 || upper > 0))
		case upper < 0:
			at, ok = m.outerOnly(o.index)
			merged = o
			o, opos = m.outer.nextRange(opos)
		default:
			at, ok = m.innerOnly(i.index)
			merged = i
			i, ipos = m.inner.nextRange(ipos)
		}
		if failed != nil || !ok {
			return false, failed
		}
		if at < 0 || at == m.def {
			continue
		}
		// add_merged_range_bounds
		if n := len(m.datums); n == 0 || compare(merged.lower, false, m.datums[n-1], false) > 0 {
			m.datums, m.indexes = append(m.datums, merged.lower), append(m.indexes, -1)
		}
		m.datums, m.indexes = append(m.datums, merged.upper), append(m.indexes, at)
	}
	m.defaults()
	return failed == nil, failed
}

// result is generate_matching_part_pairs, fix_merged_indexes and
// build_merged_partition_bounds. Numbers that a partition gave up are left out.
func (m *merger) result() (*BoundInfo, [][2]int, error) {
	pairs := slices.Repeat([][2]int{{-1, -1}}, m.next)
	number := make([]int, m.next)
	for n := range number {
		number[n] = n
	}
	for side, p := range []*partitionMap{m.outer, m.inner} {
		for i, at := range p.merged {
			if at >= 0 {
				pairs[at][side] = i
			}
			if p.remapped && p.old[i] >= 0 {
				number[p.old[i]] = at
			}
		}
	}
	var out [][2]int
	place := slices.Repeat([]int{-1}, m.next)
	for n, pair := range pairs {
		if pair != [2]int{-1, -1} {
			place[n] = len(out)
			out = append(out, pair)
		}
	}
	at := func(n int) int {
		if n < 0 {
			return -1
		}
		return place[number[n]]
	}
	info := &BoundInfo{Strategy: m.key.Strategy, Datums: m.datums, NullIndex: at(m.null), DefaultIndex: at(m.def)}
	for _, n := range m.indexes {
		info.Indexes = append(info.Indexes, at(n))
	}
	if m.key.Strategy == Range {
		info.Indexes = append(info.Indexes, -1)
	}
	return info, out, nil
}
