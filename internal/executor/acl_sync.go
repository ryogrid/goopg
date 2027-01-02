package executor

import (
	"fmt"

	"github.com/goopg/goopg/internal/catalog"
)

// ACLObjectClass names the catalog that holds an object's ACL.
type ACLObjectClass int

const (
	ACLRelation ACLObjectClass = iota
	ACLSchema
	ACLFunction
	ACLForeignDataWrapper
	ACLForeignServer
	ACLType
	ACLDatabase
	ACLLanguage
	ACLTablespace
)

// ACLObject is an object whose ACL a GRANT or REVOKE changed. Name is set for
// a schema only.
type ACLObject struct {
	Kind ACLObjectClass
	OID  uint32
	Name string
}

// SyncObjectACL rewrites obj's catalog row after its ACL changed in the
// catalog's store (ExecGrant_common's CatalogTupleUpdate). The row builders
// read the ACL from there. M0146-0161.
func SyncObjectACL(ctx *Context, obj ACLObject) error {
	im, ok := underlyingInMemory(ctx.Catalog)
	if ok && obj.Kind == ACLForeignServer {
		im.ForeignRowChanged(obj.OID) // also without a catalog heap to write to
	}
	if !ok || !catalogHeapSyncAvailable(ctx) {
		return nil
	}
	dbOid := catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)
	switch obj.Kind {
	case ACLRelation:
		if obj.OID < catalog.FirstUserOID {
			// A system relation's row is initdb's; only its relacl changes.
			return resyncCatalogClassACL(ctx, im, obj.OID)
		}
		tbl, ok := im.LookupTableByOID(obj.OID, dbOid)
		// A temporary relation's row goes away with its session.
		if !ok || tbl.Temp {
			return nil
		}
		return resyncTableClassHeapRowForIndexSet(ctx, tbl)
	case ACLSchema:
		return syncSchemaACL(ctx, im, obj)
	case ACLFunction:
		if r := im.Routines().LookupByOID(obj.OID); r != nil && obj.OID >= catalog.FirstUserOID {
			return syncRoutineToCatalogHeap(ctx, r)
		}
		if obj.OID < catalog.FirstUserOID {
			return syncBuiltinProcACL(ctx, im, obj.OID)
		}
	case ACLForeignDataWrapper:
		if fdw := im.LookupForeignDataWrapperByOID(obj.OID); fdw != nil {
			return writeFdwCatalogRow(ctx, fdw)
		}
	case ACLForeignServer:
		if srv := im.LookupForeignServerByOID(obj.OID); srv != nil {
			return writeForeignServerCatalogRow(ctx, srv)
		}
	case ACLDatabase:
		return resyncDatabaseACLHeapRow(ctx, im, obj.OID)
	case ACLType:
		return syncTypeACL(ctx, im, obj.OID)
	case ACLLanguage:
		return syncLanguageACL(ctx, im, obj.OID)
	case ACLTablespace:
		return syncTablespaceACL(ctx, im, obj.OID)
	default:
		return fmt.Errorf("SyncObjectACL: class %d", obj.Kind)
	}
	return nil
}

// syncSchemaACL replaces a schema's pg_namespace row, found by OID: a
// built-in schema's row has no entry in the TID cache ALTER SCHEMA uses.
func syncSchemaACL(ctx *Context, im *catalog.InMemory, obj ACLObject) error {
	if err := ctx.MaterializeWriterXID(); err != nil {
		return err
	}
	stampByOID(ctx, pgNamespaceRel(ctx), obj.OID)
	return syncSchemaToCatalogHeap(ctx, im, obj.Name, obj.OID, im.SchemaOwnerOID(obj.Name, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)))
}

func syncTypeACL(ctx *Context, im *catalog.InMemory, oid uint32) error {
	var row Row
	if t, ok := im.LookupEnumByOID(oid); ok {
		if t.TempOwner != "" {
			return nil // has no row
		}
		row = buildUserPGTypeRowForEnum(t)
	} else if t, ok := im.LookupDomainByOID(oid); ok {
		row = domainTypeRow(ctx, t)
	} else if t, ok := im.LookupCompositeTypeByOID(oid); ok && t.Base != nil {
		// A base or shell type shares the composite registry: its row is
		// typtype 'b' / 'p', not a composite's (M0110-0001q — GRANT USAGE ON
		// TYPE dump_test.int42 turned it into typtype 'c' with record_in).
		if t.TempOwner != "" {
			return nil
		}
		row = buildUserPGTypeRowForBase(t)
	} else if t, ok := im.LookupCompositeTypeByOID(oid); ok {
		row = buildUserPGTypeRowForComposite(t)
	} else if t, ok := im.LookupRangeTypeByOID(oid); ok {
		row = buildUserPGTypeRowForRange(t)
	} else {
		return nil
	}
	if err := ctx.MaterializeWriterXID(); err != nil {
		return err
	}
	deleteTypeFromCatalogHeap(ctx, tableCatalogHeapDBOid(ctx), oid, ctx.Tx.XID)
	if err := writeTypeHeapRowWithIndexes(ctx, row); err != nil {
		return err
	}
	mirrorTypeCatalogFiles(ctx)
	return nil
}
