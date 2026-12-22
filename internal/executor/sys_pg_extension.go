package executor

import (
	"encoding/binary"
	"fmt"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/extension"
	"github.com/goopg/goopg/internal/storage"
)

// The heap rows of an extension: pg_extension (3079) with its indexes on oid
// and name, and the pg_depend entries of the extension and its members. The
// server reads them back at startup.

const (
	pgExtensionRelOID       = 3079
	pgExtensionOidIndexOID  = 3080
	pgExtensionNameIndexOID = 3081
)

// PGExtensionColumnsPG18 mirrors FormData_pg_extension (8 columns).
// Exported for the initdb reload.
func PGExtensionColumnsPG18() []catalog.Column {
	return []catalog.Column{
		{Name: "oid", Type: catalog.Type{Name: "oid"}},
		{Name: "extname", Type: catalog.Type{Name: "name"}},
		{Name: "extowner", Type: catalog.Type{Name: "oid"}},
		{Name: "extnamespace", Type: catalog.Type{Name: "oid"}},
		{Name: "extrelocatable", Type: catalog.Type{Name: "bool"}},
		{Name: "extversion", Type: catalog.Type{Name: "text"}},
		{Name: "extconfig", Type: catalog.Type{Name: "oid[]"}},
		{Name: "extcondition", Type: catalog.Type{Name: "text[]"}},
	}
}

func buildPGExtensionRow(e catalog.Extension) Row {
	return Row{
		NewIntDatum(int64(e.OID)),
		NewStringDatum(e.Name),
		NewIntDatum(int64(aclOwnerOrBootstrap(e.Owner))),
		NewIntDatum(int64(e.NamespaceOID)),
		NewBoolDatum(e.Relocatable),
		NewStringDatum(e.Version),
		NullDatum, // extconfig: goopg has no pg_extension_config_dump
		NullDatum, // extcondition
	}
}

func pgExtensionRel(ctx *Context) storage.RelFileNode {
	return storage.RelFileNode{
		DBOid:  tableCatalogHeapDBOid(ctx),
		RelOid: pgExtensionRelOID,
		Fork:   storage.MainFork,
	}
}

// storeExtensionRows replaces the extension's pg_extension row and the
// pg_depend rows about its schema and the extensions it requires.
func storeExtensionRows(ctx *Context, im *catalog.InMemory, e catalog.Extension) error {
	if !catalogHeapSyncAvailable(ctx) {
		return nil
	}
	if err := deleteExtensionRows(ctx, e.OID); err != nil {
		return err
	}
	tid, err := writeHeapRowCanonical(ctx, pgExtensionRel(ctx), PGExtensionColumnsPG18(), buildPGExtensionRow(e))
	if err != nil {
		return fmt.Errorf("pg_extension: %w", err)
	}
	blk, off := uint32(tid.Block), tid.Offset
	if err := insertCanonicalSysBtreeLeaf(ctx, pgExtensionOidIndexOID,
		buildIndexTupleOidKey(blk, off, e.OID), cmpKeyUint32); err != nil {
		return err
	}
	if err := insertCanonicalSysBtreeLeaf(ctx, pgExtensionNameIndexOID,
		buildIndexTupleNameKey(blk, off, e.Name), cmpKeyName); err != nil {
		return err
	}
	mirrorExtensionCatalogFiles(ctx)

	self := catalog.ObjectAddress{Class: pgExtensionRelOID, OID: e.OID}
	if err := writeDependRow(ctx, self, catalog.ObjectAddress{Class: describeClassNamespace, OID: e.NamespaceOID}, "n"); err != nil {
		return err
	}
	if x, ok := extension.Find(e.Name); ok {
		for _, name := range x.Requires {
			if req, ok := im.LookupExtension(name, ctx.CurrentDatabase); ok {
				if err := writeDependRow(ctx, self, catalog.ObjectAddress{Class: pgExtensionRelOID, OID: req.OID}, "n"); err != nil {
					return err
				}
			}
		}
	}
	mirrorDependCatalogFiles(ctx)
	return nil
}

func deleteExtensionRows(ctx *Context, oid uint32) error {
	if !catalogHeapSyncAvailable(ctx) {
		return nil
	}
	if err := ctx.MaterializeWriterXID(); err != nil {
		return err
	}
	stampOwnAndLegacyCatalogRows(ctx, pgExtensionRelOID, ctx.Tx.XID, func(data []byte) bool {
		return len(data) >= 4 && binary.LittleEndian.Uint32(data) == oid
	})
	mirrorExtensionCatalogFiles(ctx)
	return deleteDependRows(ctx, catalog.ObjectAddress{Class: pgExtensionRelOID, OID: oid}, false)
}

// writeDependRow is recordDependencyOn for whole objects.
func writeDependRow(ctx *Context, obj, ref catalog.ObjectAddress, deptype string) error {
	if !catalogHeapSyncAvailable(ctx) {
		return nil
	}
	if err := ctx.MaterializeWriterXID(); err != nil {
		return err
	}
	_, err := writeHeapRowCanonical(ctx, pgDependRel(ctx), PGDependColumnsPG18(), Row{
		NewIntDatum(int64(obj.Class)), NewIntDatum(int64(obj.OID)), NewIntDatum(0),
		NewIntDatum(int64(ref.Class)), NewIntDatum(int64(ref.OID)), NewIntDatum(0),
		NewStringDatum(deptype),
	})
	if err != nil {
		return fmt.Errorf("pg_depend: %w", err)
	}
	mirrorDependCatalogFiles(ctx)
	return nil
}

// deleteDependRows removes the rows about what obj depends on; with
// membership, only the one that makes it an extension's member.
func deleteDependRows(ctx *Context, obj catalog.ObjectAddress, membership bool) error {
	if !catalogHeapSyncAvailable(ctx) {
		return nil
	}
	if err := ctx.MaterializeWriterXID(); err != nil {
		return err
	}
	stampOwnAndLegacyCatalogRows(ctx, pgDependRelOID, ctx.Tx.XID, func(data []byte) bool {
		// classid 0, objid 4, objsubid 8, refclassid 12, refobjid 16,
		// refobjsubid 20, deptype 24.
		return len(data) >= 25 && binary.LittleEndian.Uint32(data) == obj.Class &&
			binary.LittleEndian.Uint32(data[4:]) == obj.OID && (!membership || data[24] == 'e')
	})
	mirrorDependCatalogFiles(ctx)
	return nil
}

// mirrorExtensionCatalogFiles propagates the pg_extension heap + both indexes
// to the postgres DB's copies (reload reads base/5).
func mirrorExtensionCatalogFiles(ctx *Context) {
	_ = mirrorCatalogRelToPostgresDB(ctx, pgExtensionRelOID)
	_ = mirrorCatalogRelToPostgresDB(ctx, pgExtensionOidIndexOID)
	_ = mirrorCatalogRelToPostgresDB(ctx, pgExtensionNameIndexOID)
}
