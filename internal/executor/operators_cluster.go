package executor

// CLUSTER (cluster.c). clusterRel does the work.

import (
	"errors"
	"fmt"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/optimizer"
)


// clusterOp implements the CLUSTER statement.
type clusterOp struct {
	stmt *parser.ClusterStmt
	ctx  *Context
	done bool
}

func newClusterOp(s *parser.ClusterStmt) *clusterOp { return &clusterOp{stmt: s} }

func (o *clusterOp) Schema() optimizer.Schema { return nil }

func (o *clusterOp) Open(ctx *Context) error {
	o.ctx = ctx
	// Allowed in a read-only transaction, refused during recovery
	// (ClassifyUtilityCommandAsReadOnly). M0149-0009a.
	return checkUtilityReadOnly(ctx, o.stmt, UtilityCommandTag(o.stmt))
}

func (o *clusterOp) Close() error { return nil }

// Next runs CLUSTER as a one-shot side effect.
func (o *clusterOp) Next() (TupleSlot, error) {
	if o.done {
		return nil, EOF
	}
	o.done = true
	if o.ctx == nil || o.ctx.Catalog == nil || o.ctx.Pool == nil || o.ctx.TxnMgr == nil {
		return nil, EOF
	}
	if o.stmt.Target == nil {
		if err := preventInTransactionBlock(o.ctx, "CLUSTER"); err != nil {
			return nil, err
		}
		return nil, o.many(o.clusteredTables(), true)
	}

	db := catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid)
	tbl, ok := lookupTableOnSearchPath(o.ctx, *o.stmt.Target, db)
	if !ok {
		return nil, &ExecError{Code: "42P01", Message: fmt.Sprintf("relation %q does not exist", o.stmt.Target.Name)}
	}
	if err := checkMaintainsTable(o.ctx, tbl); err != nil {
		return nil, err
	}
	if err := o.ctx.lockForRewrite(tbl); err != nil {
		var ee *ExecError
		if errors.As(err, &ee) && ee.Pos == 0 {
			ee.Pos = o.stmt.Pos()
		}
		return nil, err
	}
	if !relationStillExists(o.ctx, tbl) {
		return nil, &ExecError{Code: "42P01", Message: fmt.Sprintf("relation %q does not exist", o.stmt.Target.Name)}
	}

	var idx *catalog.Index
	if o.stmt.IndexName == "" {
		for _, i := range o.ctx.Catalog.IndexesOnTable(tbl, db) {
			if i.IsClustered {
				idx = i
			}
		}
		if idx == nil {
			return nil, &ExecError{Code: "42704", Message: fmt.Sprintf("there is no previously clustered index for table \"%s\"", o.stmt.Target.Name)}
		}
	}
	if tbl.PartitionMethod != "" {
		if err := preventInTransactionBlock(o.ctx, "CLUSTER"); err != nil {
			return nil, err
		}
		idx, err := clusterableIndex(o.ctx, tbl, o.stmt.IndexName)
		if err != nil {
			return nil, err
		}
		return nil, o.many(o.partitionsToCluster(idx), false)
	}
	if err := checkTableNotInUse(o.ctx, tbl, "CLUSTER"); err != nil {
		return nil, err
	}
	if idx != nil {
		if err := checkClusterable(idx); err != nil {
			return nil, err
		}
	} else {
		var err error
		if idx, err = clusterableIndex(o.ctx, tbl, o.stmt.IndexName); err != nil {
			return nil, err
		}
	}
	if err := o.one(tbl, idx); err != nil {
		return nil, err
	}
	return nil, EOF
}

// one is rebuild_relation with an index. The caller has the lock.
func (o *clusterOp) one(tbl *catalog.Table, idx *catalog.Index) error {
	done := recordCatalogChanges(o.ctx, true)
	err := markIndexClustered(o.ctx, tbl, idx)
	if conflict := done(); err == nil {
		err = conflict
	}
	if err != nil {
		return err
	}
	return clusterRel(o.ctx, tbl, idx, o.stmt.Verbose)
}

type tableToCluster struct{ table, index uint32 }

// clusteredTables are the tables with a clustered index that the user may
// cluster (get_tables_to_cluster).
func (o *clusterOp) clusteredTables() (out []tableToCluster) {
	im, ok := underlyingInMemory(o.ctx.Catalog)
	if !ok {
		return nil
	}
	db := catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid)
	for _, tbl := range im.UserTableHandles(db) {
		for _, idx := range o.ctx.Catalog.IndexesOnTable(tbl, db) {
			if idx.IsClustered && o.permitted(tbl) {
				out = append(out, tableToCluster{tbl.OID, idx.OID})
			}
		}
	}
	return out
}

// partitionsToCluster are the leaf partitions with their part of a partitioned
// index (get_tables_to_cluster_partitioned).
func (o *clusterOp) partitionsToCluster(root *catalog.Index) (out []tableToCluster) {
	im, ok := underlyingInMemory(o.ctx.Catalog)
	if !ok {
		return nil
	}
	db := catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid)
	for tree := []*catalog.Index{root}; len(tree) > 0; tree = tree[1:] {
		idx := tree[0]
		tree = append(tree, im.IndexPartitionChildren(idx.OID, db)...)
		if idx.Table != nil && idx.Table.PartitionMethod == "" && o.permitted(idx.Table) {
			out = append(out, tableToCluster{idx.Table.OID, idx.OID})
		}
	}
	return out
}

func (o *clusterOp) permitted(tbl *catalog.Table) bool {
	if maintenancePermitted(o.ctx, tbl) {
		return true
	}
	o.ctx.AddWarning(fmt.Sprintf("permission denied to cluster \"%s\", skipping it", tbl.Name))
	return false
}

// many clusters each table in a transaction of its own (cluster_multiple_rels)
// if it is still as it was, with marked set also the choice of the index.
func (o *clusterOp) many(list []tableToCluster, marked bool) error {
	im, ok := underlyingInMemory(o.ctx.Catalog)
	if !ok {
		return EOF
	}
	db := catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid)
	for _, t := range list {
		if err := o.ctx.commitBetweenRelations(); err != nil {
			return err
		}
		tbl, in, ok := im.LookupTableByOIDAllDBs(t.table)
		if !ok || in != db {
			continue
		}
		if err := o.ctx.lockForRewrite(tbl); err != nil {
			return err
		}
		idx, ok := im.LookupIndexByOID(t.index, db)
		if !ok || !relationStillExists(o.ctx, tbl) || marked && !idx.IsClustered || !o.permitted(tbl) {
			continue
		}
		if err := checkClusterable(idx); err != nil {
			return err
		}
		if err := o.one(tbl, idx); err != nil {
			return err
		}
	}
	return EOF
}

// markTableClusterIndex is ALTER TABLE ... CLUSTER ON (ATExecClusterOn).
func markTableClusterIndex(ctx *Context, tbl *catalog.Table, idxName string) error {
	idx, err := clusterableIndex(ctx, tbl, idxName)
	if err != nil {
		return err
	}
	return markIndexClustered(ctx, tbl, idx)
}

// markIndexClustered is mark_index_clustered.
func markIndexClustered(ctx *Context, tbl *catalog.Table, chosen *catalog.Index) error {
	if tbl.PartitionMethod != "" {
		return &ExecError{Code: "0A000", Message: "cannot mark index clustered in partitioned table"}
	}
	for _, idx := range ctx.Catalog.IndexesOnTable(tbl, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)) {
		want := idx.OID == chosen.OID
		if idx.IsClustered != want {
			recordCatalogUndo(ctx, func() { idx.IsClustered = !want })
			idx.IsClustered = want
			if err := resyncIndexHeapRow(ctx, idx); err != nil {
				return err
			}
		}
	}
	return nil
}

// clearTableClusterIndex clears the clustering selection on every index of tbl
// (pg_index.indisclustered → false), mirroring `ALTER TABLE … SET WITHOUT
// CLUSTER` (tablecmds.c ATExecSetWithoutCluster → mark_index_clustered(rel,
// InvalidOid)). DU-002 slice 321.
func clearTableClusterIndex(ctx *Context, tbl *catalog.Table) error {
	if tbl.PartitionMethod != "" {
		return &ExecError{Code: "0A000", Message: "cannot mark index clustered in partitioned table"}
	}
	for _, idx := range ctx.Catalog.IndexesOnTable(tbl, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)) {
		if idx.IsClustered {
			idx.IsClustered = false
			if err := resyncIndexHeapRow(ctx, idx); err != nil {
				return err
			}
		}
	}
	return nil
}
