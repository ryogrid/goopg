package executor

import (
	"slices"
	"strconv"

	"github.com/goopg/goopg/internal/catalog"
)

// typeDependRows has the pg_depend rows of the types that users made and of the
// relations, functions and casts that use them, as the pg_depend of a session shows them.
// pg_dump orders its objects by them: a domain before the composite type with a field
// of it. See GenerateTypeDependencies, AddNewAttributeTuples and ProcedureCreate.
func typeDependRows(ctx *Context) (out [][]string) {
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok {
		return nil
	}
	db := catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)
	var rows []dependRow // of one object
	add := func(obj, ref dependObject, kind byte) {
		if r := (dependRow{obj, ref, kind}); obj.oid != 0 && ref.oid != 0 && !pinnedObject(ref) && !slices.Contains(rows, r) {
			rows = append(rows, r)
		}
	}
	flush := func() {
		u := func(v uint32) string { return strconv.FormatUint(uint64(v), 10) }
		for _, r := range rows {
			out = append(out, []string{u(r.obj.class), u(r.obj.oid), strconv.Itoa(int(r.obj.sub)),
				u(r.ref.class), u(r.ref.oid), strconv.Itoa(int(r.ref.sub)), string(r.kind)})
		}
		rows = rows[:0]
	}
	typ := func(oid uint32) dependObject { return dependObject{class: pgTypeRelOID, oid: oid} }
	proc := func(oid uint32) dependObject { return dependObject{class: pgProcRelOID, oid: oid} }
	types := functionCatalog(ctx)
	named := func(oid uint32, name string) dependObject {
		if oid == 0 && name != "" {
			oid = types.StoredTypeOID(name)
		}
		return typ(oid)
	}

	baseType := slices.IndexFunc(pgTypeColumnsPG18(), func(c catalog.Column) bool { return c.Name == "typbasetype" })
	for _, e := range im.AllEnums() {
		if catalog.NamespaceDBOid(e.DBOid) == db {
			add(typ(e.ArrayOID), typ(e.OID), 'i')
		}
	}
	flush()
	for _, d := range im.AllDomains() {
		if catalog.NamespaceDBOid(d.DBOid) == db {
			add(typ(d.OID), typ(uint32(buildUserPGTypeRowForDomain(d)[baseType].Int)), 'n')
			add(typ(d.ArrayOID), typ(d.OID), 'i')
		}
		flush()
	}
	for _, r := range im.ListRangeTypes() {
		if catalog.NamespaceDBOid(r.DBOid) == db {
			add(typ(r.OID), typ(r.SubtypeOID), 'n')
			// RangeCreate: the subtype's operator class and collation
			// (M0110-0001t: pg_dump puts a user opclass before the range).
			add(typ(r.OID), dependObject{class: pgOpclassRelOID, oid: r.OpclassOID}, 'n')
			add(typ(r.OID), dependObject{class: 3456 /* pg_collation */, oid: r.CollationOID}, 'n')
			add(typ(r.OID), proc(r.SubtypeDiffOID), 'n')
			add(typ(r.ArrayOID), typ(r.OID), 'i')
			add(typ(r.MultirangeOID), typ(r.OID), 'i')
			add(typ(r.MultirangeArrayOID), typ(r.MultirangeOID), 'i')
		}
		flush()
	}
	for _, c := range im.AllCompositeTypes() {
		if catalog.NamespaceDBOid(c.DBOid) != db {
			continue
		}
		self := dependObject{class: catalog.RelationRelationId, oid: c.RelOID}
		if b := c.Base; b != nil {
			for _, f := range []uint32{b.Input, b.Output, b.Receive, b.Send, b.TypmodIn, b.TypmodOut, b.Analyze, b.Subscript} {
				add(typ(c.OID), proc(f), 'n')
			}
			add(typ(c.OID), typ(b.Elem), 'n')
		} else {
			add(self, typ(c.OID), 'i')
			for i, f := range c.Attrs {
				if f.Dropped {
					continue
				}
				self.sub = int32(i + 1)
				add(self, typ(uint32(buildUserPGAttributeRowForCompositeField(ctx.Catalog, c, f, i+1)[2].Int)), 'n')
			}
		}
		add(typ(c.ArrayOID), typ(c.OID), 'i')
		flush()
	}
	for _, t := range slices.Concat(im.UserTableHandles(db), im.AllUserViews(db)) {
		self := dependObject{class: catalog.RelationRelationId, oid: t.OID}
		if t.RowTypeOID != 0 && !t.IsSequence {
			add(typ(t.RowTypeOID), self, 'i')
			add(typ(t.RowTypeOID-1), typ(t.RowTypeOID), 'i')
		}
		for i, c := range t.Columns {
			if self.sub = int32(i + 1); !c.Dropped {
				add(self, typ(uint32(buildUserPGAttributeRow(ctx.Catalog, t, c)[2].Int)), 'n')
			}
		}
		flush()
	}
	if rs := im.Routines(); rs != nil {
		for _, r := range rs.ListInDB(db) {
			add(proc(r.OID), named(r.ReturnTypeOID, r.ReturnType.Name), 'n')
			if isRangeConstructor(r) {
				add(proc(r.OID), typ(r.ReturnTypeOID), 'i')
			}
			for i, a := range r.ArgTypes {
				var oid uint32
				if i < len(r.ArgTypeOIDs) {
					oid = r.ArgTypeOIDs[i]
				}
				add(proc(r.OID), named(oid, a.Name), 'n')
			}
			flush()
		}
	}
	for _, a := range (&foreignDDL{ctx: ctx, im: im, dbOid: db}).aggregates() {
		for _, f := range a.FunctionOIDs() {
			add(proc(a.OID), proc(f), 'n')
		}
		for _, n := range a.ArgTypes {
			add(proc(a.OID), named(0, n), 'n')
		}
		flush()
	}
	for _, c := range im.ListCasts(db) {
		self := dependObject{class: pgCastRelOID, oid: c.OID}
		kind := byte('n')
		if isRangeCast(im, c) {
			kind = 'i'
		}
		add(self, named(c.SourceOID, c.SourceType), kind)
		add(self, named(c.TargetOID, c.TargetType), kind)
		add(self, proc(c.FuncOID), kind)
		flush()
	}
	return out
}
