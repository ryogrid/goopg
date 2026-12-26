package executor

import (
	"errors"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
)

// FindTempLeftovers lists the objects of ended sessions' temporary schemas that
// an older version of goopg left in the catalogs, and takes them out of the
// registries. An object in pg_catalog is one unless an extension has it, or its
// owner is a superuser or may create objects there. A type that something uses
// stays and is returned in used.
func FindTempLeftovers(im *catalog.InMemory) (found, used []catalog.TempLeftover) {
	all := im.TakeTempLeftovers(func(l catalog.TempLeftover) bool {
		if im.IsSuperuser(l.Owner) || im.ExtensionOf(l.DBOid, catalog.ObjectAddress{Class: l.Class, OID: l.OID}) != 0 {
			return false
		}
		pgCatalog := schemaACLObject(im, "pg_catalog", catalog.PGCatalogNamespaceOID, l.DBOid)
		return !aclAnyHeld(im, l.Owner, pgCatalog, []privWant{{letter: 'C'}})
	})
	for _, l := range all {
		if l.Class == pgTypeRelOID && slices.ContainsFunc(
			typeDependentObjects(&Context{Catalog: im, CurrentDatabaseOid: l.DBOid}, l.Name, l.OID, l.Types[0]),
			func(t typeDepTarget) bool { return !t.node.internal }) {
			used = append(used, l)
			continue
		}
		im.ForgetTempLeftover(l)
		found = append(found, l)
	}
	return found, used
}

// DropTempLeftover deletes the catalog rows of l.
func DropTempLeftover(ctx *Context, l catalog.TempLeftover) error {
	if err := ctx.MaterializeWriterXID(); err != nil {
		return err
	}
	switch l.Class {
	case pgProcRelOID:
		if l.Kind == "aggregate" {
			deleteAggregateCatalogRows(ctx, l.OID)
		} else if err := deleteRoutineCatalogHeapRow(ctx, l.OID); err != nil {
			return err
		}
	case pgOperatorRelOID:
		deleteOperatorCatalogRow(ctx, l.OID)
	case pgTypeRelOID:
		for _, oid := range append([]uint32{l.OID}, l.Types...) {
			if oid != 0 {
				deleteTypeFromCatalogHeap(ctx, tableCatalogHeapDBOid(ctx), oid, ctx.Tx.XID)
			}
		}
		deleteRangeCatalogRow(ctx, l.OID, ctx.Tx.XID)
		mirrorTypeCatalogFiles(ctx)
	default:
		return errors.New("unknown class of object")
	}
	deleteShdependRowsForObject(ctx, l.Class, l.OID)
	return nil
}
