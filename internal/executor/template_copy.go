package executor

import (
	"fmt"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage"
)

// StoreTemplateForeignObjects writes the wrappers, servers and user mappings
// that CREATE DATABASE copied from its template into the catalogs of the new
// database, which ctx is in.
func StoreTemplateForeignObjects(ctx *Context, t *catalog.TemplateObjects) error {
	for _, f := range t.Wrappers {
		if err := writeFdwCatalogRow(ctx, f); err != nil {
			return err
		}
	}
	for _, s := range t.Servers {
		if err := writeForeignServerCatalogRow(ctx, s); err != nil {
			return err
		}
	}
	for _, m := range t.Mappings {
		if err := writeUserMappingCatalogRow(ctx, m); err != nil {
			return err
		}
	}
	return nil
}

// StoreTemplateObjects writes the other copied objects. It comes after the
// relations, whose row types the routines may use.
func StoreTemplateObjects(ctx *Context, t *catalog.TemplateObjects) error {
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok {
		return nil
	}
	for _, r := range t.Routines {
		copyRowTypes(ctx, im, r)
		if err := syncRoutineToCatalogHeap(ctx, r); err != nil {
			return err
		}
	}
	for _, op := range t.Operators {
		if err := upsertOperatorCatalogRow(ctx, op); err != nil {
			return err
		}
	}
	for _, e := range t.DroppedExtensions {
		if err := deleteExtensionRows(ctx, e.OID); err != nil {
			return err
		}
	}
	for _, e := range t.Extensions {
		if err := storeExtensionRows(ctx, im, e); err != nil {
			return err
		}
	}
	for _, d := range t.DefaultACLs {
		if err := storeDefaultACL(ctx, im, d, false); err != nil {
			return err
		}
	}
	for m, ext := range t.Members {
		if err := writeDependRow(ctx, m, catalog.ObjectAddress{Class: pgExtensionRelOID, OID: ext}, "e"); err != nil {
			return err
		}
	}
	return StoreCommentRows(ctx)
}

// copyRowTypes gives a copied routine the row types of the copied relations.
func copyRowTypes(ctx *Context, im *catalog.InMemory, r *catalog.Routine) {
	copied := func(oid uint32) uint32 {
		old, array, ok := im.LookupTableByRowTypeOID(oid)
		if !ok {
			return oid
		}
		tbl, ok := im.LookupTable(parser.ObjectName{Schema: old.Schema, Name: old.Name}, ctxSeqDBOid(ctx))
		switch {
		case !ok:
			return 0
		case array:
			return tbl.RowTypeOID - 1
		}
		return tbl.RowTypeOID
	}
	r.ArgTypes, r.ArgTypeOIDs = slices.Clone(r.ArgTypes), slices.Clone(r.ArgTypeOIDs)
	for i := range r.ArgTypeOIDs {
		r.ArgTypeOIDs[i] = copied(r.ArgTypeOIDs[i])
	}
	for i := range r.ArgTypes {
		r.ArgTypes[i].RowTypeOID = copied(r.ArgTypes[i].RowTypeOID)
	}
	r.ReturnTypeOID, r.ReturnType.RowTypeOID = copied(r.ReturnTypeOID), copied(r.ReturnType.RowTypeOID)
}

// CheckTemplateTypes refuses the copied routines and operators that use a type
// the new database lacks: CREATE DATABASE does not copy user-defined types.
func CheckTemplateTypes(cat catalog.Catalog, t *catalog.TemplateObjects, src uint32) error {
	missing := func(name string, db uint32) bool {
		base, isArray := depTypeRef(name)
		return userTypeOID(cat, base, isArray, src) != 0 && userTypeOID(cat, base, isArray, db) == 0
	}
	refuse := func(kind, name, typ string) error {
		return fmt.Errorf("copying %s \"%s\" is not supported because it uses the user-defined type \"%s\"", kind, name, typ)
	}
	for _, r := range t.Routines {
		types := []string{r.ReturnType.Name}
		for _, a := range r.ArgTypes {
			types = append(types, a.Name)
		}
		for _, typ := range types {
			if missing(typ, r.DBOid) {
				return refuse("function", r.Name, typ)
			}
		}
	}
	for _, op := range t.Operators {
		for _, typ := range []string{op.LeftType, op.RightType} {
			if missing(typ, op.DBOid) {
				return refuse("operator", op.Name, typ)
			}
		}
	}
	return nil
}

// notCopied are the catalogs of the objects that CREATE DATABASE does not copy
// from its template, besides pg_type.
var notCopied = []struct {
	oid  uint32
	kind string
	name bool // the second column is the object's name
}{
	{2600, "aggregate", false},
	{2605, "cast", false},
	{3456, "collation", true},
	{2607, "conversion", true},
	{2612, "language", true},
	{2616, "operator class", false},
	{2753, "operator family", false},
	{3602, "text search configuration", true},
	{3600, "text search dictionary", true},
	{3601, "text search parser", true},
	{3764, "text search template", true},
	{3576, "transform", false},
	{3381, "statistics object", false},
	{6104, "publication", true},
	{3466, "event trigger", true},
	{2995, "large object", false},
}

// CheckTemplateObjects refuses a template, the database of ctx, with an object
// that the new database would lack without a word.
func CheckTemplateObjects(ctx *Context) error {
	db := tableCatalogHeapDBOid(ctx)
	scan := func(cat uint32, cols []catalog.Column, refuse func(oid uint32, row Row) error) error {
		rel := storage.RelFileNode{DBOid: db, RelOid: cat, Fork: storage.MainFork}
		if !ctx.Pool.Manager().Exists(rel) {
			return nil
		}
		return scanHeap(ctx, rel, cols, ctx.tupleVisible, func(_ storage.ItemPointer, _ storage.HeapTuple, row Row) (bool, error) {
			if oid := uint32(row[0].Int); oid >= catalog.FirstUserOID {
				if err := refuse(oid, row); err != nil {
					return true, err
				}
			}
			return false, nil
		})
	}
	types := pgTypeColumnsPG18()
	at := func(name string) int {
		return slices.IndexFunc(types, func(c catalog.Column) bool { return c.Name == name })
	}
	typtype, typrelid, typelem := at("typtype"), at("typrelid"), at("typelem")
	im, _ := underlyingInMemory(ctx.Catalog)
	err := scan(pgTypeRelOID, types, func(oid uint32, row Row) error {
		if relid := uint32(row[typrelid].Int); relid != 0 && im != nil {
			if _, ok := im.LookupTableByOID(relid, ctxSeqDBOid(ctx)); ok {
				return nil // the row type of a relation
			}
		}
		if row[typtype].Format() == "b" && row[typelem].Int != 0 {
			return nil // an array type; its element type decides
		}
		return fmt.Errorf("copying the type \"%s\" is not supported", row[1].Format())
	})
	for _, c := range notCopied {
		if err != nil {
			return err
		}
		cols := []catalog.Column{{Name: "oid", Type: catalog.Type{Name: "oid"}}}
		if c.name {
			cols = append(cols, catalog.Column{Name: "name", Type: catalog.Type{Name: "name"}, Ordinal: 1})
		}
		err = scan(c.oid, cols, func(oid uint32, row Row) error {
			if c.name {
				return fmt.Errorf("copying the %s \"%s\" is not supported", c.kind, row[1].Format())
			}
			return fmt.Errorf("copying the %s with OID %d is not supported", c.kind, oid)
		})
	}
	return err
}
