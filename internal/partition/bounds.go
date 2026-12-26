package partition

import (
	"fmt"
	"slices"
	"sort"

	"github.com/goopg/goopg/internal/catalog"
)

// BoundInfo is PartitionBoundInfoData. Indexes are canonical: they point into
// Desc.Parts.
type BoundInfo struct {
	Strategy Strategy
	// Datums are the sorted list values (one per entry), the sorted distinct
	// range bounds, or modulus and remainder of each hash partition.
	Datums [][]Value
	// Indexes[i] is, for a list, the partition of Datums[i]; for a range, the
	// partition whose upper bound is Datums[i], or -1 for a gap below it, with
	// one more -1 at the end; for a hash, the partition of remainder i of the
	// greatest modulus.
	Indexes      []int
	NullIndex    int
	DefaultIndex int
	// Interleaved are the list partitions that can hold a value between two
	// values of another one.
	Interleaved map[int]bool

	greatestModulus int64
}

// maxHashIndexes bounds the array of remainders. PostgreSQL allocates it for
// any modulus; above this size the partitions are searched one by one.
const maxHashIndexes = 1 << 20

// createBounds is partition_bounds_create for the bounds at idx. mapping[i] is
// the index in bounds of the partition with canonical index i. The info is nil
// when the bounds overlap, or hash moduli do not divide each other.
func (k *Key) createBounds(env Env, bounds []*Bound, idx []int) (*BoundInfo, []int, error) {
	info := &BoundInfo{Strategy: k.Strategy, NullIndex: -1, DefaultIndex: -1}
	canon := map[int]int{}
	var mapping []int
	number := func(i int) int {
		c, ok := canon[i]
		if !ok {
			c = len(mapping)
			canon[i] = c
			mapping = append(mapping, i)
		}
		return c
	}
	def := -1
	overlap := false
	setDefault := func(i int) {
		overlap = overlap || def >= 0
		def = i
	}
	var sortErr error
	switch k.Strategy {
	case Hash:
		sorted := slices.Clone(idx)
		sort.SliceStable(sorted, func(x, y int) bool {
			a, b := bounds[sorted[x]], bounds[sorted[y]]
			return a.Modulus < b.Modulus || a.Modulus == b.Modulus && a.Remainder < b.Remainder
		})
		for _, i := range sorted {
			b := bounds[i]
			info.Datums = append(info.Datums, []Value{{Int: b.Modulus}, {Int: b.Remainder}})
			info.greatestModulus = b.Modulus
			number(i)
		}
		if info.greatestModulus <= maxHashIndexes {
			info.Indexes = slices.Repeat([]int{-1}, int(info.greatestModulus))
		}
		for c, d := range info.Datums {
			if c > 0 && d[0].Int%info.Datums[c-1][0].Int != 0 {
				overlap = true
			}
			if info.Indexes == nil {
				for _, e := range info.Datums[:c] {
					overlap = overlap || d[1].Int%e[0].Int == e[1].Int
				}
				continue
			}
			for r := d[1].Int; r < info.greatestModulus; r += d[0].Int {
				overlap = overlap || info.Indexes[r] >= 0
				info.Indexes[r] = c
			}
		}
		if overlap {
			info = nil
		}
		return info, mapping, nil

	case List:
		type listValue struct {
			v    Value
			part int
		}
		var all []listValue
		null := -1
		for _, i := range idx {
			if bounds[i].Default {
				setDefault(i)
				continue
			}
			for _, v := range bounds[i].Values {
				if v.Kind == Null {
					overlap = overlap || null >= 0 && null != i
					null = i
				} else {
					all = append(all, listValue{v, i})
				}
			}
		}
		sort.SliceStable(all, func(x, y int) bool {
			c, err := k.Cols[0].compare(env, all[x].v, all[y].v)
			if err != nil {
				sortErr = err
			}
			return c < 0
		})
		for i, v := range all {
			if i > 0 && all[i-1].part != v.part {
				c, err := k.Cols[0].compare(env, all[i-1].v, v.v)
				if err != nil {
					return nil, nil, err
				}
				overlap = overlap || c == 0
			}
			info.Datums = append(info.Datums, []Value{v.v})
			info.Indexes = append(info.Indexes, number(v.part))
		}
		if null >= 0 {
			info.NullIndex = number(null)
		}

	case Range:
		type rangeBound struct {
			vals  []Value
			part  int
			lower bool
		}
		var all []rangeBound
		for _, i := range idx {
			if bounds[i].Default {
				setDefault(i)
				continue
			}
			all = append(all, rangeBound{bounds[i].Lower, i, true}, rangeBound{bounds[i].Upper, i, false})
		}
		sort.SliceStable(all, func(x, y int) bool {
			c, err := k.compareBounds(env, all[x].vals, all[x].lower, all[y].vals, all[y].lower)
			if err != nil {
				sortErr = err
			}
			return c < 0
		})
		for i, b := range all {
			if b.lower != (i%2 == 0) || !b.lower && all[i-1].part != b.part {
				overlap = true
			}
			if i > 0 {
				c, err := k.compareBounds(env, b.vals, true, all[i-1].vals, true)
				if err != nil {
					return nil, nil, err
				}
				if c == 0 {
					// The lower bound of a partition that directly follows the
					// last one; with overlaps it can also be an upper bound.
					if !b.lower {
						number(b.part)
					}
					continue
				}
			}
			info.Datums = append(info.Datums, b.vals)
			if b.lower {
				info.Indexes = append(info.Indexes, -1)
			} else {
				info.Indexes = append(info.Indexes, number(b.part))
			}
		}
		info.Indexes = append(info.Indexes, -1)
	}
	if sortErr != nil {
		return nil, nil, sortErr
	}
	if def >= 0 {
		info.DefaultIndex = number(def)
	}
	if overlap {
		return nil, mapping, nil
	}
	if k.Strategy == List {
		info.setInterleaved(len(mapping))
	}
	return info, mapping, nil
}

// setInterleaved is the last part of create_list_bounds.
func (b *BoundInfo) setInterleaved(nparts int) {
	if nparts < 2 {
		return
	}
	b.Interleaved = map[int]bool{}
	n := len(b.Datums)
	if b.NullIndex >= 0 {
		n++
	}
	if b.DefaultIndex >= 0 {
		n++
	}
	if n != nparts {
		last := -1
		for _, i := range b.Indexes {
			if i < last || b.NullIndex >= 0 && i == b.NullIndex {
				b.Interleaved[i] = true
			}
			last = i
		}
	}
	if b.DefaultIndex >= 0 {
		b.Interleaved[b.DefaultIndex] = true
	}
}

func (b *BoundInfo) hashIndex(h uint64) int {
	if len(b.Indexes) > 0 {
		return b.Indexes[h%uint64(b.greatestModulus)]
	}
	for i, d := range b.Datums {
		if h%uint64(d[0].Int) == uint64(d[1].Int) {
			return i
		}
	}
	return -1
}

func (b *BoundInfo) listIndex(env Env, k *Key, v Value) (int, error) {
	if v.Kind == Null {
		return b.NullIndex, nil
	}
	at, equal, err := b.ListSearch(env, k, v)
	if at < 0 || !equal || err != nil {
		return -1, err
	}
	return b.Indexes[at], nil
}

func (b *BoundInfo) rangeIndex(env Env, k *Key, vals []Value) (int, error) {
	// A row with a NULL in its key belongs to the default partition.
	for i := range vals {
		if vals[i].Kind == Null {
			return -1, nil
		}
	}
	at, _, err := b.RangeSearch(env, k, vals)
	if err != nil {
		return -1, err
	}
	return b.Indexes[at+1], nil
}

// search is the binary search all of partition_*_bsearch share: the greatest i
// for which cmp(i), the order of Datums[i] against the probe, is <= 0.
func (b *BoundInfo) search(cmp func(i int) (int, error)) (at, last int, err error) {
	lo, hi := -1, len(b.Datums)-1
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if last, err = cmp(mid); err != nil {
			return -1, 0, err
		}
		if last > 0 {
			hi = mid - 1
			continue
		}
		lo = mid
		if last == 0 {
			break
		}
	}
	return lo, last, nil
}

// ListSearch is partition_list_bsearch.
func (b *BoundInfo) ListSearch(env Env, k *Key, v Value) (at int, equal bool, err error) {
	at, last, err := b.search(func(i int) (int, error) { return k.Cols[0].compare(env, b.Datums[i][0], v) })
	return at, last == 0 && at >= 0, err
}

// RangeSearch is partition_range_datum_bsearch. vals may be a prefix.
func (b *BoundInfo) RangeSearch(env Env, k *Key, vals []Value) (at int, equal bool, err error) {
	at, last, err := b.search(func(i int) (int, error) { return k.compareKey(env, b.Datums[i], vals) })
	return at, last == 0 && at >= 0, err
}

// overlaps finds the pairs of bounds that share a key.
func (k *Key) overlaps(env Env, bounds []*Bound, idx []int) ([][2]int, error) {
	var out [][2]int
	for n, i := range idx {
		for _, j := range idx[:n] {
			o, err := k.overlap(env, bounds[j], bounds[i])
			if err != nil {
				return nil, err
			}
			if o {
				out = append(out, [2]int{j, i})
			}
		}
	}
	return out, nil
}

func (k *Key) overlap(env Env, a, b *Bound) (bool, error) {
	if a.Default || b.Default {
		return a.Default && b.Default, nil
	}
	switch k.Strategy {
	case Hash:
		g := gcd(a.Modulus, b.Modulus)
		return a.Remainder%g == b.Remainder%g, nil
	case List:
		for _, v := range a.Values {
			if in, err := k.accepts(env, b, []Value{v}, 0); in || err != nil {
				return in, err
			}
		}
		return false, nil
	}
	c, err := k.compareBounds(env, a.Lower, true, b.Upper, false)
	if c > 0 || err != nil {
		return false, err
	}
	c, err = k.compareBounds(env, b.Lower, true, a.Upper, false)
	return c < 0, err
}

func gcd(a, b int64) int64 {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}

// CheckNewBound is check_new_partition_bound: the error for a new partition
// with this name and bound, or nil.
func CheckNewBound(env Env, d *Desc, name string, b *Bound) error {
	if b.Default {
		if i := d.DefaultIndex(); i >= 0 {
			return &Error{Code: "42P17", Pos: b.Pos,
				Message: fmt.Sprintf("partition \"%s\" conflicts with existing default partition \"%s\"", name, d.Parts[i].Name)}
		}
		return nil
	}
	if d.Key.Strategy == Range {
		c, err := d.Key.compareBounds(env, b.Lower, true, b.Upper, false)
		if err != nil {
			return err
		}
		if c > 0 {
			return &Error{Code: "42P17", Pos: at(b.LowerPos, c-1),
				Message: fmt.Sprintf("empty range bound specified for partition \"%s\"", name),
				Detail: fmt.Sprintf("Specified lower bound %s is greater than or equal to upper bound %s.",
					d.Key.rangeText(b.Lower), d.Key.rangeText(b.Upper))}
		}
	}
	if d.Bounds == nil {
		return checkBesideBroken(env, d, name, b)
	}
	overlap := func(with, pos int) error {
		return &Error{Code: "42P17", Pos: pos,
			Message: fmt.Sprintf("partition \"%s\" would overlap partition \"%s\"", name, d.Parts[with].Name)}
	}
	info := d.Bounds
	switch d.Key.Strategy {
	case Hash:
		if len(info.Datums) == 0 {
			return nil
		}
		off := sort.Search(len(info.Datums), func(i int) bool {
			m, r := info.Datums[i][0].Int, info.Datums[i][1].Int
			return m > b.Modulus || m == b.Modulus && r > b.Remainder
		}) - 1
		modulusError := func(format string, args ...any) error {
			return &Error{Code: "42P17", Message: "every hash partition modulus must be a factor of the next larger modulus",
				Detail: fmt.Sprintf(format, args...)}
		}
		if off >= 0 {
			if prev := info.Datums[off][0].Int; b.Modulus%prev != 0 {
				return modulusError("The new modulus %d is not divisible by %d, the modulus of existing partition \"%s\".",
					b.Modulus, prev, d.Parts[off].Name)
			}
		}
		if off+1 < len(info.Datums) {
			if next := info.Datums[off+1][0].Int; next%b.Modulus != 0 {
				return modulusError("The new modulus %d is not a factor of %d, the modulus of existing partition \"%s\".",
					b.Modulus, next, d.Parts[off+1].Name)
			}
		}
		for r := b.Remainder % info.greatestModulus; r < info.greatestModulus; r += b.Modulus {
			if with := info.hashIndex(uint64(r)); with >= 0 {
				return overlap(with, b.Pos)
			}
		}
	case List:
		for i, v := range b.Values {
			with, err := info.listIndex(env, d.Key, v)
			if err != nil {
				return err
			}
			if with >= 0 {
				return overlap(with, at(b.ValuePos, i))
			}
		}
	case Range:
		off, last, err := info.search(func(i int) (int, error) {
			return d.Key.compareBounds(env, info.Datums[i], info.Indexes[i] == -1, b.Lower, true)
		})
		if err != nil {
			return err
		}
		if with := info.Indexes[off+1]; with >= 0 {
			return overlap(with, at(b.LowerPos, max(abs(last), 1)-1))
		}
		if off+1 < len(info.Datums) {
			c, err := d.Key.compareBounds(env, info.Datums[off+1], true, b.Upper, false)
			if err != nil {
				return err
			}
			if c < 0 {
				return overlap(info.Indexes[off+2], at(b.UpperPos, -c-1))
			}
		}
	}
	return nil
}

// checkBesideBroken compares a new bound with each old one, as the old ones
// have no order.
func checkBesideBroken(env Env, d *Desc, name string, b *Bound) error {
	for i, old := range d.specs {
		if old == nil || d.problem(d.Parts[i], Empty) {
			continue
		}
		o, err := d.Key.overlap(env, old, b)
		if err != nil {
			return err
		}
		if o {
			return &Error{Code: "42P17", Pos: b.Pos,
				Message: fmt.Sprintf("partition \"%s\" would overlap partition \"%s\"", name, d.Parts[i].Name)}
		}
	}
	return nil
}

func at(pos []int, i int) int {
	if i < len(pos) {
		return pos[i]
	}
	return 0
}

func abs(i int) int {
	if i < 0 {
		return -i
	}
	return i
}

// Equal is partition_bounds_equal: whether both tables divide their keys the
// same way. The caller has compared the types of the keys.
func Equal(env Env, a, b *Desc) (bool, error) {
	x, y := a.Bounds, b.Bounds
	if x == nil || y == nil || x.Strategy != y.Strategy || len(x.Datums) != len(y.Datums) ||
		len(a.Key.Cols) != len(b.Key.Cols) || x.NullIndex != y.NullIndex || x.DefaultIndex != y.DefaultIndex ||
		x.greatestModulus != y.greatestModulus || !slices.Equal(x.Indexes, y.Indexes) {
		return false, nil
	}
	for i := range x.Datums {
		for j, v := range x.Datums[i] {
			w := y.Datums[i][j]
			if v.Kind != w.Kind {
				return false, nil
			}
			if v.Kind != Finite {
				break
			}
			if x.Strategy == Hash {
				if v.Int != w.Int {
					return false, nil
				}
				continue
			}
			if c, err := a.Key.Cols[j].compare(env, v, w); c != 0 || err != nil {
				return false, err
			}
		}
	}
	return true, nil
}

// SameBounds is partition_bounds_equal for the partitions at the same place in
// as and bs, which are of two tables with the same scheme.
func SameBounds(env Env, a *Desc, as []*catalog.Table, b *Desc, bs []*catalog.Table) (bool, error) {
	if len(as) != len(bs) || len(a.Key.Cols) != len(b.Key.Cols) || a.Key.Strategy != b.Key.Strategy {
		return false, nil
	}
	for i := range as {
		x, y := a.Index(as[i].OID), b.Index(bs[i].OID)
		if x < 0 || y < 0 || a.specs[x] == nil || b.specs[y] == nil {
			return false, nil
		}
		if same, err := a.Key.sameBound(env, a.specs[x], b.specs[y]); !same || err != nil {
			return false, err
		}
	}
	return true, nil
}

func (k *Key) sameBound(env Env, a, b *Bound) (bool, error) {
	if a.Default || b.Default {
		return a.Default == b.Default, nil
	}
	switch k.Strategy {
	case Hash:
		return a.Modulus == b.Modulus && a.Remainder == b.Remainder, nil
	case List:
		for _, pair := range [2][2]*Bound{{a, b}, {b, a}} {
			for _, v := range pair[0].Values {
				if in, err := k.accepts(env, pair[1], []Value{v}, 0); !in || err != nil {
					return false, err
				}
			}
		}
		return true, nil
	}
	c, err := k.compareBounds(env, a.Lower, true, b.Lower, true)
	if c != 0 || err != nil {
		return false, err
	}
	c, err = k.compareBounds(env, a.Upper, false, b.Upper, false)
	return c == 0, err
}

// CompareLower orders two lower bounds.
func (k *Key) CompareLower(env Env, a, b []Value) (int, error) {
	return k.compareBounds(env, a, true, b, true)
}

// SortValues sorts list values, NULL last.
func (k *Key) SortValues(env Env, vals []Value) error {
	var sortErr error
	sort.SliceStable(vals, func(i, j int) bool {
		if vals[i].Kind == Null || vals[j].Kind == Null {
			return vals[i].Kind < vals[j].Kind
		}
		c, err := k.Cols[0].compare(env, vals[i], vals[j])
		if err != nil {
			sortErr = err
		}
		return c < 0
	})
	return sortErr
}

// SameValue compares two finite values of column i.
func (k *Key) SameValue(env Env, i int, a, b Value) (bool, error) {
	c, err := k.Cols[i].compare(env, a, b)
	return c == 0 && err == nil, err
}
