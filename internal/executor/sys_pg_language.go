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
		{Name: "lanacl", Type: catalog.Type{Name: "aclitem[]"}}, // the binary codec of the other ACL columns
	}
}

func pgLanguageRel(ctx *Context) storage.RelFileNode {
	return storage.RelFileNode{DBOid: tableCatalogHeapDBOid(ctx), RelOid: pgLanguageRelOID, Fork: storage.MainFork}
}

// builtinLanguages are initdb's rows of pg_language (pg_language.dat and
// plpgsql's CREATE EXTENSION), as the bootstrap heap holds them.
var builtinLanguages = map[uint32]catalog.UserLanguage{
	12:    {OID: 12, Name: "internal", Owner: catalog.BootstrapSuperuserOID, Validator: 2246},
	13:    {OID: 13, Name: "c", Owner: catalog.BootstrapSuperuserOID, Validator: 2247},
	14:    {OID: 14, Name: "sql", Owner: catalog.BootstrapSuperuserOID, Trusted: true, Validator: 2248},
	13627: {OID: 13627, Name: "plpgsql", Owner: catalog.BootstrapSuperuserOID, Trusted: true, Handler: 13624, Inline: 13625, Validator: 13626},
}

// syncLanguageACL rewrites the pg_language row of a language whose ACL a
// GRANT or REVOKE changed. M0150-0012a.
func syncLanguageACL(ctx *Context, im *catalog.InMemory, oid uint32) error {
	if l, ok := builtinLanguages[oid]; ok {
		return writeLanguageRow(ctx, &l)
	}
	name, _, ok := im.LanguageByOID(ctx.CurrentDatabaseOid, oid)
	if !ok {
		return nil
	}
	if l, ok := im.LookupUserLanguage(ctx.CurrentDatabaseOid, name); ok {
		return writeLanguageRow(ctx, l)
	}
	return nil
}

// writeLanguageRow writes the row of l in place of the one it has, with the
// ACL the catalog's store holds for it.
func writeLanguageRow(ctx *Context, l *catalog.UserLanguage) error {
	if !catalogHeapSyncAvailable(ctx) {
		return nil
	}
	if err := deleteLanguageRow(ctx, l.OID); err != nil {
		return err
	}
	_, builtin := builtinLanguages[l.OID]
	acl := NullDatum
	if im, ok := underlyingInMemory(ctx.Catalog); ok {
		acl = storedACLDatum(im, catalog.ObjectACLKey(ctx.CurrentDatabaseOid, l.OID))
	}
	tid, err := writeHeapRowCanonical(ctx, pgLanguageRel(ctx), PGLanguageColumnsPG18(), Row{
		NewIntDatum(int64(l.OID)),
		NewStringDatum(l.Name),
		NewIntDatum(int64(l.Owner)),
		NewBoolDatum(!builtin || l.Name == "plpgsql"), // lanispl
		NewBoolDatum(l.Trusted),
		NewIntDatum(int64(l.Handler)),
		NewIntDatum(int64(l.Inline)),
		NewIntDatum(int64(l.Validator)),
		acl,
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
