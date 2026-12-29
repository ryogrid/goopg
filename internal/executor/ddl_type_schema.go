package executor

import (
	"fmt"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// setTypeSchema is AlterTypeNamespace (typecmds.c), for ALTER DOMAIN too.
func (o *ddlOp) setTypeSchema(im *catalog.InMemory, name parser.ObjectName, schema string) error {
	db := o.ctx.CurrentDatabaseOid
	im = im.ByBareTypeName()
	if isTempSchemaName(schema) || isTempSchemaName(name.Schema) {
		return &ExecError{Code: "0A000", Message: "cannot move objects into or out of temporary schemas"}
	}
	if err := o.requireSchema(schema, 0); err != nil {
		return err
	}
	ns := o.ctx.Catalog.SchemaOID(schema, catalog.NamespaceDBOid(db))
	move := func(at *uint32, typeName string) error {
		if typeNamespace(*at) == ns {
			return nil
		}
		if _, taken := pgTypeByName(o.ctx, typeName, ns); taken {
			return &ExecError{Code: "42710", Message: fmt.Sprintf("type \"%s\" already exists in schema \"%s\"", typeName, schema)}
		}
		im.Assign(func() { *at = ns })
		return nil
	}
	domain := name.Name
	if name.Schema != "" {
		domain = name.Schema + "." + name.Name
	}
	if d, ok := im.LookupDomain(domain, db); ok {
		at := d.NamespaceOID
		if err := move(&at, d.Name); err != nil {
			return err
		}
		catalog.Track(im, d)
		im.SetDomainSchema(d, at)
		o.resyncDomainHeapAfterAlter(im, schema+"."+d.Name, db)
		return nil
	}
	if et, ok := im.LookupEnum(name.Name, db); ok {
		_, err := im.ChangeEnum(name.Name, func(et *catalog.EnumType) error {
			return move(&et.NamespaceOID, et.Name)
		}, db)
		if err != nil {
			return err
		}
		o.resyncEnumHeapAfterAlter(im, et.Name)
		return nil
	}
	if ct := im.LookupCompositeType(name.Name, db); ct != nil {
		catalog.Track(im, ct)
		if err := move(&ct.NamespaceOID, ct.Name); err != nil {
			return err
		}
		o.resyncCompositeCatalogRows(im, ct.Name)
		return nil
	}
	if rt, ok := im.LookupRangeType(name.Name, db); ok {
		catalog.Track(im, rt)
		if err := move(&rt.NamespaceOID, rt.Name); err != nil {
			return err
		}
		o.resyncRangeHeapAfterAlter(im, rt.Name)
		return nil
	}
	if rt, ok := im.LookupRangeTypeByMultirangeName(name.Name, db); ok {
		catalog.Track(im, rt)
		if err := move(&rt.MultirangeNamespaceOID, rt.MultirangeName); err != nil {
			return err
		}
		o.resyncRangeHeapAfterAlter(im, rt.Name)
		return nil
	}
	if t, ok := o.ctx.Catalog.LookupTable(name, catalog.NamespaceDBOid(db)); ok {
		return &ExecError{Code: "42809", Message: fmt.Sprintf("%s is a table's row type", t.Name), Hint: "Use ALTER TABLE instead."}
	}
	return &ExecError{Code: "42704", Message: fmt.Sprintf("type \"%s\" does not exist", name.String())}
}

// userTypeNamespace is typnamespace of an enum, composite or range type.
func userTypeNamespace(im *catalog.InMemory, name string, db uint32) uint32 {
	im = im.ByBareTypeName()
	if et, ok := im.LookupEnum(name, db); ok {
		return et.NamespaceOID
	}
	if ct := im.LookupCompositeType(name, db); ct != nil {
		return ct.NamespaceOID
	}
	if rt, ok := im.LookupRangeType(name, db); ok {
		return rt.NamespaceOID
	}
	if rt, ok := im.LookupRangeTypeByMultirangeName(name, db); ok {
		return rt.MultirangeNamespaceOID
	}
	return 0
}
