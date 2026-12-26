// Package partition holds the typed form of partition keys and bounds, the
// routing of rows and the comparison of bounds: PartitionKeyData (partcache.c),
// PartitionBoundInfoData (partbounds.c) and PartitionDescData (partdesc.c).
//
// Input, comparison and hash functions belong to the types and live in the
// executor, which the catalog and the optimizer cannot import. The executor
// hands them over through ResolveKey and ReadBound.
package partition

import (
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// Strategy is pg_partitioned_table.partstrat.
type Strategy byte

const (
	List  Strategy = 'l'
	Range Strategy = 'r'
	Hash  Strategy = 'h'
)

func (s Strategy) String() string {
	switch s {
	case List:
		return "list"
	case Range:
		return "range"
	case Hash:
		return "hash"
	}
	return fmt.Sprintf("strategy %q", byte(s))
}

// Kind orders like the values it stands for (PartitionRangeDatumKind). Null
// occurs in keys and in list bounds only.
type Kind int8

const (
	MinValue Kind = -1
	Finite   Kind = 0
	MaxValue Kind = 1
	Null     Kind = 2
)

// Value is one key or bound value. A type that compares as an integer keeps it
// in Int, so that routing such a key allocates nothing; any other type is in V.
type Value struct {
	Kind Kind
	Int  int64
	V    any
	// Text is the output form of a bound value, independent of the settings of
	// a session. Keys of rows have none.
	Text string
}

// Env is what a type function of the executor needs to run, its *Context. It
// may be nil: only operator classes made by users look at it.
type Env any

// KeyCol is one column of a partition key.
type KeyCol struct {
	AttNum    int         // index in Table.Columns, -1 for an expression
	Expr      parser.Expr // nil for a column
	Name      string      // the column, or the expression as text
	Type      catalog.Type
	Collation string

	// Compare is nil when the values are in Value.Int.
	Compare func(env Env, a, b any) (int, error)
	// Hash is the extended hash function of the operator class; nil when the
	// strategy is not Hash.
	Hash func(env Env, v Value, seed uint64) (uint64, error)
	// Input reads the value of a constant.
	Input func(env Env, text string) (Value, error)
	// Literal prints a finite value as get_const_expr does without a label.
	Literal func(v Value) string
}

// Key is PartitionKeyData.
type Key struct {
	Strategy Strategy
	Cols     []KeyCol
	// OldHash is goopg's old hash function, of a table in the old form.
	OldHash func(env Env, vals []Value) (uint64, error)
	// OwnOrder: Compare calls values equal, or orders them, differently from
	// goopg's operators, which know no nondeterministic collations.
	OwnOrder bool
	// Ext is the executor's part of the key: how a row becomes values.
	Ext any
}

// Bound is PartitionBoundSpec with evaluated values.
type Bound struct {
	Default            bool
	Values             []Value // List
	Lower, Upper       []Value // Range
	Modulus, Remainder int64   // Hash

	// Positions in the statement: of the whole bound, and of each value.
	Pos                          int
	ValuePos, LowerPos, UpperPos []int
}

// Error is an error of this package; the executor turns it into its own.
type Error struct {
	Code, Message, Detail, Hint string
	Pos                         int
}

func (e *Error) Error() string { return e.Message }

// Reason says what is wrong with a stored bound.
type Reason int8

const (
	Unreadable Reason = iota // the stored text gives no bound
	Empty                    // a range that contains no key
	Overlap                  // Other accepts some of the same keys
	Mixed                    // the partitions of one table are in both forms
)

// Problem is a bound that CREATE TABLE must not have accepted, or that cannot
// be read. Clusters of older versions hold such bounds.
type Problem struct {
	Part, Other *catalog.Table
	Reason      Reason
	Err         error
}

func (p Problem) String() string {
	switch p.Reason {
	case Empty:
		return fmt.Sprintf("the bound of partition \"%s\" contains no value", p.Part.Name)
	case Overlap:
		return fmt.Sprintf("partitions \"%s\" and \"%s\" overlap", p.Part.Name, p.Other.Name)
	case Mixed:
		return fmt.Sprintf("the bound of partition \"%s\" is stored in another form than that of \"%s\"", p.Part.Name, p.Other.Name)
	}
	return fmt.Sprintf("the bound of partition \"%s\" cannot be read: %v", p.Part.Name, p.Err)
}

// Desc is PartitionDescData with its key. Parts is in canonical order, as
// partition_bounds_create gives it; a partition with a problem that has no
// place in that order comes last.
type Desc struct {
	Parent *catalog.Table
	Key    *Key
	Parts  []*catalog.Table
	Bounds *BoundInfo // nil when the partitions overlap or are in both forms
	Broken []Problem
	// OldForm: the bounds are stored as text, and rows were placed by code
	// that could misplace them. Nothing may rely on the placement.
	OldForm bool

	// Warned has the sessions that know of the problems.
	Warned sync.Map

	specs []*Bound // by index in Parts, nil when unreadable
}

// Spec is the bound of Parts[i], nil if it cannot be read.
func (d *Desc) Spec(i int) *Bound { return d.specs[i] }

// Sound reports whether every row can be relied on to be where its key
// belongs, so that partitions can be left out of a scan or joined pairwise.
func (d *Desc) Sound() bool { return !d.OldForm && len(d.Broken) == 0 && d.Bounds != nil && !d.Key.OwnOrder }

// Index is the index of the partition with this OID in Parts, or -1.
func (d *Desc) Index(oid uint32) int {
	return slices.IndexFunc(d.Parts, func(t *catalog.Table) bool { return t.OID == oid })
}

// DefaultIndex is the index of the default partition in Parts, or -1.
func (d *Desc) DefaultIndex() int {
	return slices.IndexFunc(d.specs, func(b *Bound) bool { return b != nil && b.Default })
}

// NewDesc builds the descriptor of parent from the bounds of its partitions.
// bounds[i] is nil when errs[i] says why it cannot be read. Bounds that no
// CREATE TABLE should have accepted do not make it fail, they are in Broken.
func NewDesc(env Env, parent *catalog.Table, key *Key, parts []*catalog.Table, bounds []*Bound, errs []error) (*Desc, error) {
	d := &Desc{Parent: parent, Key: key}
	var usable []int
	order := make([]int, 0, len(parts))
	var last []int
	for i, b := range bounds {
		switch {
		case b == nil:
			d.Broken = append(d.Broken, Problem{Part: parts[i], Reason: Unreadable, Err: errs[i]})
			last = append(last, i)
			continue
		case key.Strategy == Range && !b.Default:
			c, err := key.compareBounds(env, b.Lower, true, b.Upper, false)
			if err != nil {
				return nil, err
			}
			if c > 0 {
				d.Broken = append(d.Broken, Problem{Part: parts[i], Reason: Empty})
				last = append(last, i)
				continue
			}
		}
		usable = append(usable, i)
	}
	info, mapping, err := key.createBounds(env, bounds, usable)
	if err != nil {
		return nil, err
	}
	d.Bounds = info
	if info == nil {
		overlaps, err := key.overlaps(env, bounds, usable)
		if err != nil {
			return nil, err
		}
		for _, o := range overlaps {
			d.Broken = append(d.Broken, Problem{Part: parts[o[0]], Other: parts[o[1]], Reason: Overlap})
		}
	}
	order = append(order, mapping...)
	order = append(order, last...)
	for _, i := range order {
		d.Parts = append(d.Parts, parts[i])
		d.specs = append(d.specs, bounds[i])
	}
	return d, nil
}

// problem reports whether part, or any partition if it is nil, has problem r.
func (d *Desc) problem(part *catalog.Table, r Reason) bool {
	return slices.ContainsFunc(d.Broken, func(p Problem) bool {
		return p.Reason == r && (part == nil || p.Part == part || p.Other == part)
	})
}

// Hash is compute_partition_hash_value.
func (k *Key) Hash(env Env, vals []Value) (uint64, error) {
	if k.OldHash != nil {
		return k.OldHash(env, vals)
	}
	var row uint64
	for i := range k.Cols {
		if vals[i].Kind == Null {
			continue
		}
		h, err := k.Cols[i].Hash(env, vals[i], HashSeed)
		if err != nil {
			return 0, err
		}
		row = hashCombine64(row, h)
	}
	return row, nil
}

// HashSeed is HASH_PARTITION_SEED (partbounds.h).
const HashSeed uint64 = 0x7A5B22367996DCFD

// hashCombine64 is hash_combine64 (hashfn.h).
func hashCombine64(a, b uint64) uint64 {
	return a ^ (b + 0x49a0f4dd15e5a8e3 + (a << 54) + (a >> 7))
}

// Route is get_partition_for_tuple: the index in Parts of the partition that
// takes a row with this key, or -1.
func (d *Desc) Route(env Env, vals []Value) (int, error) {
	if d.Bounds == nil || d.problem(nil, Unreadable) {
		return d.routeBroken(env, vals)
	}
	if d.Key.Strategy == Hash {
		h, err := d.Key.Hash(env, vals)
		if err != nil {
			return -1, err
		}
		return d.Bounds.hashIndex(h), nil
	}
	i := -1
	var err error
	if d.Key.Strategy == List {
		i, err = d.Bounds.listIndex(env, d.Key, vals[0])
	} else {
		i, err = d.Bounds.rangeIndex(env, d.Key, vals)
	}
	if i < 0 && err == nil {
		i = d.Bounds.DefaultIndex
	}
	return i, err
}

// routeBroken routes in a table whose bounds have no order. A key that one
// partition alone accepts goes there. To take the first of several would lose
// the row for a reader that takes the other, and to put a key into the default
// that an unreadable bound may cover would do the same.
func (d *Desc) routeBroken(env Env, vals []Value) (int, error) {
	if d.problem(nil, Mixed) {
		p := d.Broken[slices.IndexFunc(d.Broken, func(p Problem) bool { return p.Reason == Mixed })]
		return -1, &Error{Code: "55000", Message: fmt.Sprintf("the partitions of \"%s\" are stored in two forms", d.Parent.Name), Detail: upperFirst(p.String()) + "."}
	}
	var hash uint64
	if d.Key.Strategy == Hash {
		h, err := d.Key.Hash(env, vals)
		if err != nil {
			return -1, err
		}
		hash = h
	}
	found := -1
	for i, b := range d.specs {
		if b == nil || b.Default || d.problem(d.Parts[i], Empty) {
			continue
		}
		in, err := d.Key.accepts(env, b, vals, hash)
		if err != nil {
			return -1, err
		}
		if !in {
			continue
		}
		if found >= 0 {
			return -1, &Error{Code: "55000",
				Message: fmt.Sprintf("partitions \"%s\" and \"%s\" of \"%s\" both accept this row", d.Parts[found].Name, d.Parts[i].Name, d.Parent.Name),
				Hint:    "Detach one of the partitions, and attach it again with a bound that does not overlap."}
		}
		found = i
	}
	if found >= 0 {
		return found, nil
	}
	for i, b := range d.specs {
		if b == nil {
			return -1, d.unreadable(i)
		}
	}
	return d.DefaultIndex(), nil
}

// accepts reports whether a non-default bound contains the key.
func (k *Key) accepts(env Env, b *Bound, vals []Value, hash uint64) (bool, error) {
	switch k.Strategy {
	case Hash:
		return hash%uint64(b.Modulus) == uint64(b.Remainder), nil
	case List:
		for _, v := range b.Values {
			if v.Kind == Null || vals[0].Kind == Null {
				if v.Kind == vals[0].Kind {
					return true, nil
				}
				continue
			}
			c, err := k.Cols[0].compare(env, v, vals[0])
			if c == 0 || err != nil {
				return err == nil, err
			}
		}
		return false, nil
	}
	if slices.ContainsFunc(vals, func(v Value) bool { return v.Kind == Null }) {
		return false, nil
	}
	c, err := k.compareKey(env, b.Lower, vals)
	if c > 0 || err != nil {
		return false, err
	}
	c, err = k.compareKey(env, b.Upper, vals)
	return c > 0, err
}

func (c *KeyCol) compare(env Env, a, b Value) (int, error) {
	if c.Compare != nil {
		return c.Compare(env, a.V, b.V)
	}
	switch {
	case a.Int < b.Int:
		return -1, nil
	case a.Int > b.Int:
		return 1, nil
	}
	return 0, nil
}

// compareKey is partition_rbound_datum_cmp for a key without NULL. vals may be
// a prefix of the key.
func (k *Key) compareKey(env Env, bound, vals []Value) (int, error) {
	for i := range vals {
		if bound[i].Kind != Finite {
			return int(bound[i].Kind), nil
		}
		if c, err := k.Cols[i].compare(env, bound[i], vals[i]); c != 0 || err != nil {
			return c, err
		}
	}
	return 0, nil
}

// compareBounds is partition_rbound_cmp: the sign is the order, the absolute
// value the number of the column that decided it.
func (k *Key) compareBounds(env Env, a []Value, lowerA bool, b []Value, lowerB bool) (int, error) {
	col, c := 0, 0
	for i := range k.Cols {
		col++
		if a[i].Kind != b[i].Kind {
			if a[i].Kind < b[i].Kind {
				return -col, nil
			}
			return col, nil
		}
		if a[i].Kind != Finite {
			break
		}
		var err error
		if c, err = k.Cols[i].compare(env, a[i], b[i]); err != nil {
			return 0, err
		}
		if c != 0 {
			break
		}
	}
	if c == 0 && lowerA != lowerB {
		c = -1
		if lowerA {
			c = 1
		}
	}
	switch {
	case c < 0:
		return -col, nil
	case c > 0:
		return col, nil
	}
	return 0, nil
}

// Format prints a bound as PostgreSQL's pg_get_expr does.
func (k *Key) Format(b *Bound) string {
	switch {
	case b.Default:
		return "DEFAULT"
	case k.Strategy == Hash:
		return fmt.Sprintf("FOR VALUES WITH (modulus %d, remainder %d)", b.Modulus, b.Remainder)
	case k.Strategy == List:
		s := make([]string, len(b.Values))
		for i, v := range b.Values {
			s[i] = k.Cols[0].FormatValue(v)
		}
		return "FOR VALUES IN (" + strings.Join(s, ", ") + ")"
	}
	return "FOR VALUES FROM " + k.rangeText(b.Lower) + " TO " + k.rangeText(b.Upper)
}

// rangeText is get_range_partbound_string.
func (k *Key) rangeText(vals []Value) string {
	s := make([]string, len(vals))
	for i, v := range vals {
		s[i] = k.Cols[i].FormatValue(v)
	}
	return "(" + strings.Join(s, ", ") + ")"
}

// FormatValue prints a value as Format does.
func (c *KeyCol) FormatValue(v Value) string {
	switch v.Kind {
	case Null:
		return "NULL"
	case MinValue:
		return "MINVALUE"
	case MaxValue:
		return "MAXVALUE"
	}
	return c.Literal(v)
}

func upperFirst(s string) string { return strings.ToUpper(s[:1]) + s[1:] }

// Accepts evaluates the partition constraint of Parts[i]
// (get_qual_from_partbound): that of the default partition is that no other one
// takes the row.
func (d *Desc) Accepts(env Env, i int, vals []Value) (bool, error) {
	b := d.specs[i]
	switch {
	case b == nil:
		return false, d.unreadable(i)
	case b.Default:
		at, err := d.Route(env, vals)
		return at == i, err
	case d.problem(d.Parts[i], Empty):
		return false, nil
	}
	return d.Key.Contains(env, b, vals)
}

func (d *Desc) unreadable(i int) error {
	return &Error{Code: "55000",
		Message: fmt.Sprintf("could not read the bound of partition \"%s\" of \"%s\", which may accept this row", d.Parts[i].Name, d.Parent.Name),
		Hint:    "Detach the partition, and attach it again with its bound."}
}

// Contains reports whether a bound that is not the default takes the key.
func (k *Key) Contains(env Env, b *Bound, vals []Value) (bool, error) {
	var hash uint64
	if k.Strategy == Hash {
		h, err := k.Hash(env, vals)
		if err != nil {
			return false, err
		}
		hash = h
	}
	return k.accepts(env, b, vals, hash)
}
