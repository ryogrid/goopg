package optimizer

import (
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/partition"
)

// describePartitions is RelationGetPartitionDesc, nil when the table's key
// cannot be read. Such a table is scanned like any other, but nothing is
// concluded from its partitions.
func describePartitions(cat catalog.Catalog, parent *catalog.Table) *partition.Desc {
	im := inMemoryCat(cat)
	if im == nil || parent == nil || parent.PartitionMethod == "" || partition.ResolveKey == nil {
		return nil
	}
	d, err := partition.Describe(nil, im, parent)
	if err != nil {
		return nil
	}
	return d
}

// partitionsSound reports whether a plan may rely on the bounds.
func partitionsSound(d *partition.Desc) bool {
	return d != nil && d.Sound()
}

// partitionDescOrder returns children in the order of the PartitionDesc, which
// is that of the bounds (partition_bounds_create). expand_partitioned_rtentry
// (inherit.c) expands them in this order, so the members of the appendrel,
// their RT indexes and the subplans of an Append follow it.
func partitionDescOrder(d *partition.Desc, children []*catalog.Table) []*catalog.Table {
	if len(children) < 2 || d == nil {
		return children
	}
	out := make([]*catalog.Table, 0, len(children))
	for _, p := range d.Parts {
		if slices.Contains(children, p) {
			out = append(out, p)
		}
	}
	if len(out) != len(children) {
		return children
	}
	return out
}

// PartitionsInOrder returns children, partitions of parent, in the order of their
// bounds, as PostgreSQL goes through them.
func PartitionsInOrder(cat catalog.Catalog, parent *catalog.Table, children []*catalog.Table) []*catalog.Table {
	return partitionDescOrder(describePartitions(cat, parent), children)
}

// lowerBound is the lower bound of a RANGE partition, nil for the default one
// and any other table.
func lowerBound(d *partition.Desc, part *catalog.Table) []partition.Value {
	if i := d.Index(part.OID); i >= 0 && d.Spec(i) != nil {
		return d.Spec(i).Lower
	}
	return nil
}
