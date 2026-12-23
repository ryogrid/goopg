package executor

import (
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/partition"
	"github.com/goopg/goopg/internal/storage"
)

// PartitionMaintenance makes the goopg_partition_... functions below callable.
// "goopg check-partitions" sets it for the server it runs for itself; no other
// server has them.
var PartitionMaintenance bool

// renamedChildren are the tables whose column names LoadPartitionBounds repaired
// in memory. It is complete before the server takes connections.
var renamedChildren = map[uint32]bool{}

func evalPartitionMaintenance(ctx *Context, name string, oid Datum) (Datum, error) {
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok {
		return NullDatum, partitionMaintenanceMissing(name)
	}
	if oid := uint32(oid.Int); oid < catalog.FirstUserOID && name != "goopg_partition_stray" {
		return systemCatalogState(ctx, oid, name == "goopg_partition_convert")
	}
	tbl, ok := im.LookupTableByOID(uint32(oid.Int), catalog.NamespaceDBOid(ctx.CurrentDatabaseOid))
	if !ok {
		return NullDatum, nil // a system catalog
	}
	switch name {
	case "goopg_partition_state":
		return partitionState(ctx, im, tbl)
	case "goopg_partition_stray":
		return partitionStrayRows(ctx, im, tbl)
	}
	return convertPartitions(ctx, im, tbl)
}

func partitionMaintenanceMissing(name string) error {
	return &ExecError{Code: "42883", Message: fmt.Sprintf("function %s(oid) does not exist", name)}
}

// partitionState describes a table in lines: "old" if its bounds are in goopg's
// old form, "renamed" if the catalogs have other column names than its parent,
// the catalogGaps,
// and "problem: ..." for what makes it unusable.
func partitionState(ctx *Context, im *catalog.InMemory, tbl *catalog.Table) (Datum, error) {
	lines := catalogGaps(ctx, im, tbl)
	if renamedChildren[tbl.OID] {
		lines = append(lines, "renamed")
	}
	if tbl.PartitionMethod != "" {
		d, err := describePartitions(ctx, tbl)
		if err != nil {
			return NewStringDatum("problem: " + strings.TrimSpace(err.(*ExecError).Message)), nil
		}
		if d.OldForm {
			lines = append(lines, "old")
		}
		for _, p := range d.Broken {
			lines = append(lines, "problem: "+p.String())
		}
	}
	return NewStringDatum(strings.Join(lines, "\n")), nil
}

// partitionStrayRows counts the rows in the heap of a partitioned table itself.
// Older versions stored rows there when they could not read the partitions of a
// cluster made by PostgreSQL.
func partitionStrayRows(ctx *Context, im *catalog.InMemory, tbl *catalog.Table) (Datum, error) {
	n := int64(0)
	if tbl.PartitionMethod == "" {
		return NewIntDatum(0), nil
	}
	err := scanMatching(ctx, im.RelFileNode(tbl), tbl.OID, tbl.Columns, nil, func(storage.BlockNumber, uint16, Row) error {
		n++
		return nil
	})
	return NewIntDatum(n), err
}

// convertPartitions writes a table's catalog rows again: the names of repaired
// columns and, for a partitioned table, its key and bounds in PostgreSQL's form.
// The rows of a hash table are in the wrong partitions then.
func convertPartitions(ctx *Context, im *catalog.InMemory, tbl *catalog.Table) (Datum, error) {
	if tbl.PartitionMethod != "" {
		d, err := describePartitions(ctx, tbl)
		if err != nil {
			return NullDatum, err
		}
		if len(d.Broken) > 0 {
			return NullDatum, &ExecError{Code: "55000", Message: brokenPartitionsMessage(d)}
		}
		if d.OldForm {
			nodes := make([]string, len(d.Parts))
			for i := range d.Parts {
				if nodes[i], err = partitionBoundNode(ctx, im, tbl, d.Key, d.Spec(i)); err != nil {
					return NullDatum, err
				}
			}
			for i, part := range im.PartitionChildren(tbl.OID, catalog.NamespaceDBOid(tbl.DBOid)) {
				i = d.Index(part.OID)
				b := *partition.OwnBound(part)
				b.Stored = nodes[i]
				part.PartitionBounds = []catalog.PartitionBound{b}
				if err := resyncPartitionLinkCtx(ctx, part); err != nil {
					return NullDatum, err
				}
			}
			im.PartitionDescCache().Delete(tbl.OID)
			if err := updateDefaultPartition(ctx, tbl); err != nil {
				return NullDatum, err
			}
		}
	}
	if len(catalogGaps(ctx, im, tbl)) > 0 {
		if err := fillCatalogGaps(ctx, im, tbl); err != nil {
			return NullDatum, err
		}
	} else if renamedChildren[tbl.OID] {
		if err := resyncPartitionLinkCtx(ctx, tbl); err != nil {
			return NullDatum, err
		}
	}
	return NewBoolDatum(true), nil
}
