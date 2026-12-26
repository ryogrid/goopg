package executor

import (
	"encoding/binary"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage"
)

// The languages of CREATE LANGUAGE as pg_language heap rows (proclang.c).

const (
	pgLanguageNameIndexOID = 2681
	pgLanguageOidIndexOID  = 2682
)

// PGLanguageColumnsPG18 mirrors FormData_pg_language.
func PGLanguageColumnsPG18() []catalog.Column {
	return []catalog.Column{
		{Name: "oid", Type: catalog.Type{Name: "oid"}},
		{Name: "lanname", Type: catalog.Type{Name: "name"}},
		{Name: "lanowner", Type: catalog.Type{Name: "oid"}},
		{Name: "lanispl", Type: catalog.Type{Name: "bool"}},
		{Name: "lanpltrusted", Type: catalog.Type{Name: "bool"}},
		{Name: "lanplcallfoid", Type: catalog.Type{Name: "oid"}},
		{Name: "laninline", Type: catalog.Type{Name: "oid"}},
		{Name: "lanvalidator", Type: catalog.Type{Name: "oid"}},
		{Name: "lanacl", Type: catalog.Type{Name: "aclitem", IsArray: true}},
	}
}

func pgLanguageRel(ctx *Context) storage.RelFileNode {
	return storage.RelFileNode{DBOid: tableCatalogHeapDBOid(ctx), RelOid: pgLanguageRelOID, Fork: storage.MainFork}
}

// writeLanguageRow writes the row of l in place of the one it has.
func writeLanguageRow(ctx *Context, l *catalog.UserLanguage) error {
	if !catalogHeapSyncAvailable(ctx) {
		return nil
	}
	if err := deleteLanguageRow(ctx, l.OID); err != nil {
		return err
	}
	tid, err := writeHeapRowCanonical(ctx, pgLanguageRel(ctx), PGLanguageColumnsPG18(), Row{
		NewIntDatum(int64(l.OID)),
		NewStringDatum(l.Name),
		NewIntDatum(int64(l.Owner)),
		NewBoolDatum(true),
		NewBoolDatum(l.Trusted),
		NewIntDatum(int64(l.Handler)),
		NewIntDatum(int64(l.Inline)),
		NewIntDatum(int64(l.Validator)),
		NullDatum,
	})
	if err != nil {
		return err
	}
	if err := insertCanonicalSysBtreeLeaf(ctx, pgLanguageNameIndexOID,
		buildIndexTupleNameKey(uint32(tid.Block), tid.Offset, l.Name), cmpKeyName); err != nil {
		return err
	}
	return insertCanonicalSysBtreeLeaf(ctx, pgLanguageOidIndexOID, buildIndexTupleOidKey(uint32(tid.Block), tid.Offset, l.OID), cmpKeyUint32)
}

func deleteLanguageRow(ctx *Context, oid uint32) error {
	if !catalogHeapSyncAvailable(ctx) {
		return nil
	}
	if err := ctx.MaterializeWriterXID(); err != nil {
		return err
	}
	stampCatalogRows(ctx, pgLanguageRel(ctx), ctx.Tx.XID, func(data []byte) bool {
		return len(data) >= 4 && binary.LittleEndian.Uint32(data) == oid
	})
	return nil
}
