package executor

import (
	"fmt"

	"github.com/goopg/goopg/internal/catalog"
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
	return nil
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
