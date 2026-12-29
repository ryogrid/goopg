package executor

import (
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// From a user-defined type's pg_type OID back to its name, as CREATE DOMAIN and
// the startup reload of pg_attribute need it (userTypeOID is the other way).
// P0-E25.

// UserTypeByOID names the user-defined type oid stands for. isArray is set for
// a type's auto-generated array type, whose element is then named. kind is
// pg_type.typtype of the type named: 'e', 'd', 'c', 'r' or 'm'; 0 when oid is
// none of them.
func UserTypeByOID(im *catalog.InMemory, oid uint32) (name string, isArray bool, kind byte) {
	if et, ok := im.LookupEnumByOID(oid); ok {
		return im.TypeReference(et.NamespaceOID, et.Name), false, 'e'
	}
	if et, ok := im.LookupEnumByArrayOID(oid); ok {
		return im.TypeReference(et.NamespaceOID, et.Name), true, 'e'
	}
	if d, ok := im.LookupDomainByOID(oid); ok {
		return d.Name, false, 'd'
	}
	if d, ok := im.LookupDomainByArrayOID(oid); ok {
		return d.Name, true, 'd'
	}
	if ct, ok := im.LookupCompositeTypeByOID(oid); ok {
		return im.TypeReference(ct.NamespaceOID, ct.Name), false, 'c'
	}
	if ct, ok := im.LookupCompositeTypeByArrayOID(oid); ok {
		return im.TypeReference(ct.NamespaceOID, ct.Name), true, 'c'
	}
	if rt, ok := im.LookupRangeTypeByOID(oid); ok {
		return im.TypeReference(rt.NamespaceOID, rt.Name), false, 'r'
	}
	if rt, ok := im.LookupRangeTypeByArrayOID(oid); ok {
		return im.TypeReference(rt.NamespaceOID, rt.Name), true, 'r'
	}
	if rt, ok := im.LookupRangeTypeByMultirangeOID(oid); ok {
		return im.TypeReference(rt.MultirangeNamespaceOID, rt.MultirangeName), false, 'm'
	}
	if rt, ok := im.LookupRangeTypeByMultirangeArrayOID(oid); ok {
		return im.TypeReference(rt.MultirangeNamespaceOID, rt.MultirangeName), true, 'm'
	}
	return "", false, 0
}

// SetDomainBaseOID records the user-defined type a domain is declared over
// (typbasetype) and, below any further domains, the type its values are stored
// as.
func SetDomainBaseOID(im *catalog.InMemory, to *catalog.Domain, baseOID uint32) {
	d := new(catalog.Domain)
	*d = *to
	name, isArray, kind := UserTypeByOID(im, baseOID)
	if kind == 0 {
		row, ok := im.RowTypeName(baseOID)
		if !ok {
			stored, found := im.StoredRowType(baseOID)
			if row = stored.Type; !found {
				return
			}
		}
		name, isArray, kind, d.Base.RowTypeOID = row.Name, row.IsArray, catalog.ClassComposite, row.RowTypeOID
	}
	d.BaseOID, d.BaseIsEnum, d.StorageTypType = baseOID, false, 0
	d.Base.Name = name
	if kind == catalog.ClassEnum {
		d.Base.Class = kind
	} else if _, ok := im.RowTypeName(baseOID); ok {
		d.Base.Class = catalog.ClassComposite
	}
	switch {
	case isArray:
		if elem, ok := im.LookupDomainByArrayOID(baseOID); ok {
			d.Base.Name = im.DomainReference(elem)
		}
		d.Base.Name += "[]"
		d.StorageTypType = 'A'
	case kind == 'e':
		d.BaseIsEnum = true
	case kind == 'd':
		if base, ok := im.LookupDomainByOID(baseOID); ok {
			d.Base.Name = im.DomainReference(base)
			d.Base.Class = base.Base.Class
			d.BaseIsEnum, d.StorageTypType = base.BaseIsEnum, base.StorageTypType
			if d.StorageOID = base.StorageOID; d.StorageOID == 0 {
				if d.StorageOID = base.BaseOID; d.StorageOID == 0 {
					d.StorageOID = catalog.TypeNameToOID(base.Base.Name)
				}
			}
		}
	default:
		d.StorageTypType = kind
	}
	im.Assign(func() { *to = *d })
}

// domainStorage is the pg_type OID a domain's values are stored as, with its
// physical attributes and category, which DefineDomain copies from the base.
func domainStorage(d *catalog.Domain) (oid uint32, attrs userTypeAttrs, typcategory byte) {
	oid = d.StorageOID
	if oid == 0 {
		oid = d.BaseOID
	}
	if oid == 0 {
		oid = catalog.TypeNameToOID(d.Base.Name)
	}
	switch {
	case d.BaseIsEnum:
		return oid, enumTypeAttrs, 'E'
	case d.StorageTypType == 'A':
		align := byte('i')
		if catalog.PhysicalTypeAlignName(d.Base.SplitArray()) == 8 {
			align = 'd'
		}
		return oid, userTypeAttrs{TypLen: -1, TypAlign: align, TypStorage: 'x'}, 'A'
	case d.StorageTypType == 'c':
		return oid, userTypeAttrs{TypLen: -1, TypAlign: 'd', TypStorage: 'x'}, 'C'
	case d.StorageTypType != 0:
		return oid, userTypeAttrs{TypLen: -1, TypAlign: 'i', TypStorage: 'x'}, 'R'
	}
	typcategory = 'U'
	if t := parsefunc.NewCatalog(nil).Type(oid); t != nil {
		typcategory = t.Category
	}
	return oid, userTypeAttrsForOID(oid), typcategory
}

// DomainColumnType is the storage type of a column declared over domain d, the
// type resolveDomainColumnType gives it at CREATE TABLE: the base type below
// any further domains, with its typmod. isArray is for a column of d[].
func DomainColumnType(im *catalog.InMemory, d *catalog.Domain, isArray bool) catalog.Type {
	for range 64 {
		base, ok := im.LookupDomainByOID(d.BaseOID)
		if !ok || d.BaseOID == 0 {
			break
		}
		d = base
	}
	t := d.Base
	t.Args = append([]int64(nil), t.Args...)
	return domainColumnType(catalog.Type{IsArray: isArray}, t.SplitArray())
}
