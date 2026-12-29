package partition

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// ResolveKey builds the key of a partitioned table from its catalog entry, with
// the type functions of its columns. The executor sets it. oldHash asks for
// goopg's old partition hash function.
var ResolveKey func(cat *catalog.InMemory, parent *catalog.Table, oldHash bool) (*Key, error)

// ReadBound reads the stored bound of a partition. The executor sets it.
var ReadBound func(env Env, cat *catalog.InMemory, parent *catalog.Table, key *Key, bound *catalog.PartitionBound) (*Bound, error)

type cached struct {
	version uint64
	from    []source
	key     []string // with exprs, what the key was made of; a renaming replaces both
	exprs   []parser.Expr
	types   []string // of the key's columns
	desc    *Desc
}

func (c *cached) current(parent *catalog.Table) bool {
	return c != nil && c.desc.Parent == parent && slices.Equal(c.key, parent.PartitionKey) && slices.Equal(c.exprs, parent.PartitionKeyExprs) &&
		// goopg has types by name, and a type can get another one.
		slices.Equal(c.types, keyTypeNames(parent, c.desc.Key))
}

// keyTypeNames has the type names of the columns in the key. That of a KeyCol is
// the base type of a domain.
func keyTypeNames(parent *catalog.Table, key *Key) []string {
	names := make([]string, len(key.Cols))
	for i, k := range key.Cols {
		if k.AttNum >= 0 {
			names[i] = parent.Columns[k.AttNum].Type.Name
		}
	}
	return names
}

// source is what a descriptor was built from. Another change of the catalog
// leaves it as it is and the descriptor valid.
type source struct {
	part   *catalog.Table
	stored string
}

// Describe is RelationBuildPartitionDesc: the descriptor of a partitioned
// table, kept until the table's partitions change. The error says that the
// table's key cannot be read; bad bounds are in Desc.Broken.
func Describe(env Env, cat *catalog.InMemory, parent *catalog.Table) (*Desc, error) {
	cache := cat.PartitionDescCache()
	version := cat.Version()
	c, _ := cache.Load(parent.OID)
	old, _ := c.(*cached)
	if old.current(parent) && old.version == version {
		return old.desc, nil
	}
	children := cat.PartitionChildrenToRead(parent.OID, catalog.NamespaceDBOid(parent.DBOid))
	from := make([]source, len(children))
	for i, t := range children {
		from[i].part = t
		if b := OwnBound(t); b != nil {
			from[i].stored = b.Text()
		}
	}
	if old.current(parent) && slices.Equal(old.from, from) {
		cache.Store(parent.OID, &cached{version, from, old.key, old.exprs, old.types, old.desc})
		return old.desc, nil
	}
	var known map[string]*Bound
	if old.current(parent) {
		known = old.desc.boundsByText()
	}
	d, err := describe(env, cat, parent, children, known)
	if err != nil {
		return nil, err
	}
	cache.Store(parent.OID, &cached{version, from, slices.Clone(parent.PartitionKey), slices.Clone(parent.PartitionKeyExprs), keyTypeNames(parent, d.Key), d})
	return d, nil
}

// OwnBound is the stored bound of a partition, nil when there is none.
func OwnBound(t *catalog.Table) *catalog.PartitionBound {
	if len(t.PartitionBounds) == 0 {
		return nil
	}
	return &t.PartitionBounds[0]
}

// NewForm reports whether a bound is stored as PostgreSQL's node tree.
func NewForm(b *catalog.PartitionBound) bool { return strings.HasPrefix(b.Text(), "{") }

// boundsByText has the bounds of d by their stored texts, so that a new partition
// does not make those of all others be read again.
func (d *Desc) boundsByText() map[string]*Bound {
	if d.OldForm {
		return nil
	}
	m := make(map[string]*Bound, len(d.Parts))
	for i, t := range d.Parts {
		if b := OwnBound(t); b != nil && d.specs[i] != nil {
			m[b.Text()] = d.specs[i]
		}
	}
	return m
}

func describe(env Env, cat *catalog.InMemory, parent *catalog.Table, children []*catalog.Table, known map[string]*Bound) (*Desc, error) {
	// The order they were loaded in is not always the same.
	children = slices.Clone(children)
	slices.SortFunc(children, func(a, b *catalog.Table) int { return cmp.Compare(a.OID, b.OID) })
	var first [2]*catalog.Table // the first partition in the old and in the new form
	for _, t := range children {
		if b := OwnBound(t); b != nil {
			form := 0
			if NewForm(b) {
				form = 1
			}
			if first[form] == nil {
				first[form] = t
			}
		}
	}
	key, err := ResolveKey(cat, parent, first[0] != nil)
	if err != nil {
		return nil, err
	}
	bounds := make([]*Bound, len(children))
	errs := make([]error, len(children))
	for i, t := range children {
		b := OwnBound(t)
		if b == nil {
			errs[i] = errors.New("it has no bound")
			continue
		}
		if first[0] == nil {
			if bounds[i] = known[b.Text()]; bounds[i] != nil {
				continue
			}
		}
		bounds[i], errs[i] = ReadBound(env, cat, parent, key, b)
	}
	d, err := NewDesc(env, parent, key, children, bounds, errs)
	if err != nil {
		return nil, err
	}
	d.OldForm = first[0] != nil
	if first[0] != nil && first[1] != nil {
		d.Broken = append(d.Broken, Problem{Part: first[1], Other: first[0], Reason: Mixed})
		d.Bounds = nil
	}
	return d, nil
}

// KeyError is the refusal of a table whose key cannot be read.
func KeyError(parent *catalog.Table) error {
	return &Error{Code: "XX000", Message: fmt.Sprintf("could not read the partition key of relation \"%s\"", parent.Name)}
}
