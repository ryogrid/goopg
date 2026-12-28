package executor

import (
	"fmt"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/partition"
)

// addPartition checks the bound of a table that becomes a partition of parent
// and returns the catalog's entry for it. child is nil when the table does not
// exist yet, else the attached table whose rows must fit the bound.
func (o *ddlOp) addPartition(parent, child *catalog.Table, name string, poc *parser.PartitionOfClause) (catalog.PartitionBound, error) {
	d, b, err := newPartitionBound(o.ctx, parent, name, poc)
	if err != nil {
		return catalog.PartitionBound{}, err
	}
	if child != nil {
		if err := o.checkAttachedRows(parent, child, d, b); err != nil {
			return catalog.PartitionBound{}, err
		}
	}
	if err := o.checkDefaultPartitionContents(parent, d, b, child != nil); err != nil {
		return catalog.PartitionBound{}, err
	}
	pb := catalogPartitionBound(d.Key, b, name)
	// The partitions of a table are all in one form; a table without partitions
	// starts in PostgreSQL's.
	im, ok := underlyingInMemory(o.ctx.Catalog)
	if ok && !d.OldForm {
		if pb.Stored, err = partitionBoundNode(o.ctx, im, parent, d.Key, b); err != nil {
			return catalog.PartitionBound{}, err
		}
	}
	return pb, nil
}

// checkDefaultPartitionContents is check_default_partition_contents
// (partbounds.c), and for ATTACH the scan of phase 3 (ATRewriteTable): the
// default partition must hold no row that belongs into the new partition.
func (o *ddlOp) checkDefaultPartitionContents(parent *catalog.Table, d *partition.Desc, b *partition.Bound, attach bool) error {
	i := d.DefaultIndex()
	if i < 0 {
		return nil
	}
	def := d.Parts[i]
	bound, err := o.boundCondition(d, b)
	if err != nil {
		return err
	}
	return o.forEachPartitionKey(parent, def, d.Key, notCondition(bound), func(leaf *catalog.Table) {
		if !attach {
			o.ctx.AddWarningWithHint("23514", fmt.Sprintf("skipped scanning foreign table \"%s\" which is a partition of default partition \"%s\"", leaf.Name, def.Name), "")
		}
	}, func(leaf *catalog.Table, vals []partition.Value) error {
		in, err := d.Key.Contains(o.ctx, b, vals)
		if err != nil || !in {
			return err
		}
		name := def.Name
		if attach {
			name = leaf.Name
		}
		return (&ExecError{Code: "23514", Message: fmt.Sprintf("updated partition constraint for default partition \"%s\" would be violated by some row", name)}).aboutTable(leaf)
	})
}

// checkAttachedRows is the scan of phase 3 of ALTER TABLE for an attached
// table: its rows must fit the bound, and parent's own partition constraint.
func (o *ddlOp) checkAttachedRows(parent, child *catalog.Table, d *partition.Desc, b *partition.Bound) error {
	violated := func(leaf *catalog.Table) error {
		return (&ExecError{Code: "23514", Message: fmt.Sprintf("partition constraint of relation \"%s\" is violated by some row", leaf.Name)}).aboutTable(leaf)
	}
	bound, err := o.boundCondition(d, b)
	if err != nil {
		return err
	}
	err = o.forEachPartitionKey(parent, child, d.Key, bound, nil, func(leaf *catalog.Table, vals []partition.Value) error {
		if b.Default {
			at, err := d.Route(o.ctx, vals)
			if err != nil {
				return partitionError(err)
			}
			if at >= 0 {
				return violated(leaf)
			}
			return nil
		}
		in, err := d.Key.Contains(o.ctx, b, vals)
		if err != nil || in {
			return err
		}
		return violated(leaf)
	})
	if err != nil {
		return err
	}
	im, ok := underlyingInMemory(o.ctx.Catalog)
	if !ok {
		return nil
	}
	for cur := parent; ; {
		oid, ok := im.PartitionParentOf(cur.OID)
		if !ok {
			break
		}
		above, ok := im.LookupTableByOID(oid, catalog.NamespaceDBOid(cur.DBOid))
		if !ok {
			break
		}
		d, err := describePartitions(o.ctx, above)
		if err != nil {
			return err
		}
		i := d.Index(cur.OID)
		if i < 0 {
			break
		}
		bound, err := o.boundCondition(d, d.Spec(i))
		if err != nil {
			return err
		}
		err = o.forEachPartitionKey(above, child, d.Key, bound, nil, func(leaf *catalog.Table, vals []partition.Value) error {
			in, err := d.Accepts(o.ctx, i, vals)
			if err != nil || in {
				return partitionError(err)
			}
			return violated(leaf)
		})
		if err != nil {
			return err
		}
		cur = above
	}
	return nil
}

// boundCondition writes the constraint of a partition with bound b, "" if there is none.
func (o *ddlOp) boundCondition(d *partition.Desc, b *partition.Bound) (string, error) {
	im, ok := underlyingInMemory(o.ctx.Catalog)
	if !ok || b == nil {
		return "", nil
	}
	q, err := newPartitionQual(o.ctx, im, d)
	if err != nil {
		return "", err
	}
	q.stored = true
	quals, err := q.bound(b)
	if err != nil {
		return "", err
	}
	return sqlAnd(quals), nil
}

// notCondition is the condition of the rows that a default partition keeps beside a
// partition with the condition cond.
func notCondition(cond string) string {
	if cond == "" {
		return ""
	}
	return "NOT (" + cond + ")"
}

// forEachPartitionKey calls fn with the key, by the key of parent, of each row
// in the leaves of tree, and foreign with each leaf that is not scanned. Where the
// constraints of tree or of a leaf imply cond there is nothing to look for.
func (o *ddlOp) forEachPartitionKey(parent, tree *catalog.Table, key *partition.Key, cond string, foreign func(leaf *catalog.Table), fn func(leaf *catalog.Table, vals []partition.Value) error) error {
	implied := func(t *catalog.Table) bool {
		return cond != "" && optimizer.ImpliedByConstraints(o.ctx.Catalog, t, cond)
	}
	if implied(tree) {
		return nil
	}
	leaves := []*catalog.Table{tree}
	if tree.PartitionMethod != "" {
		im, ok := underlyingInMemory(o.ctx.Catalog)
		if !ok {
			return nil
		}
		leaves = collectDMLPartitionLeaves(im, tree.OID, snapDetachEpoch(o.ctx), catalog.NamespaceDBOid(tree.DBOid))
	}
	for _, leaf := range leaves {
		if leaf != tree && implied(leaf) {
			continue
		}
		if leaf.ForeignServerName != "" {
			if foreign != nil {
				foreign(leaf)
			}
			continue
		}
		err := o.forEachLiveRowRel(parent, leaf, func(row Row, _ string) error {
			ds, err := partitionKeyDatums(o.ctx, parent, key, row)
			if err != nil {
				return err
			}
			vals, err := partitionKeyValues(o.ctx, key, ds)
			if err != nil {
				return err
			}
			return fn(leaf, vals)
		})
		if err != nil {
			return partitionError(err)
		}
	}
	return nil
}
