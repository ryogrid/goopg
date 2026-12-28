package executor

import (
	"encoding/binary"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage"
)

// The pg_depend rows of a table and of what belongs to it: row type, indexes,
// constraints, defaults and triggers. goopg finds these objects without them;
// PostgreSQL's DROP TABLE, DROP CONSTRAINT and DROP COLUMN leave behind what
// they do not find here.

type dependObject struct {
	class, oid uint32
	sub        int32
}

func (o dependObject) whole() dependObject { return dependObject{o.class, o.oid, 0} }

type dependRow struct {
	obj, ref dependObject
	kind     byte
}

func decodeDependRow(data []byte) (r dependRow, ok bool) {
	if len(data) < 25 {
		return r, false
	}
	u := func(at int) uint32 { return binary.LittleEndian.Uint32(data[at:]) }
	return dependRow{dependObject{u(0), u(4), int32(u(8))}, dependObject{u(12), u(16), int32(u(20))}, data[24]}, true
}

// pinnedObject is IsPinnedObject: nothing records that it depends on such an
// object.
func pinnedObject(o dependObject) bool {
	return o.oid < 12000 && !(o.class == pgNamespaceRelOID && o.oid == catalog.PublicNamespaceOID)
}

// tableDependRows is what PostgreSQL records for tbl. defaults has the OIDs of
// the pg_attrdef rows by column number.
func tableDependRows(ctx *Context, tbl *catalog.Table, defaults map[int16]uint32) (rows []dependRow) {
	add := func(obj, ref dependObject, kind byte) {
		r := dependRow{obj, ref, kind}
		if ref.oid != 0 && !pinnedObject(ref) && !slices.Contains(rows, r) {
			rows = append(rows, r)
		}
	}
	dbOid := ctxSeqDBOid(ctx)
	self := dependObject{class: catalog.RelationRelationId, oid: tbl.OID}
	column := func(n int16) dependObject { return dependObject{self.class, self.oid, int32(n)} }
	// onColumns records the columns, or the whole table when there are none.
	onColumns := func(obj dependObject, cols []int16, kind byte) {
		for _, n := range cols {
			add(obj, column(n), kind)
		}
		if len(cols) == 0 {
			add(obj, self, kind)
		}
	}

	add(self, dependObject{class: pgNamespaceRelOID, oid: namespaceOIDForSchema(ctx.Catalog, tbl.Schema, dbOid)}, 'n')
	if tbl.PartitionParentOID != 0 {
		add(self, dependObject{class: self.class, oid: tbl.PartitionParentOID}, 'a')
	}
	for _, key := range tbl.PartitionKey {
		if n := columnNumber(tbl, key); n >= 0 {
			add(column(int16(n+1)), self, 'i')
		}
	}
	if tbl.RowTypeOID != 0 {
		rowType := dependObject{class: pgTypeRelOID, oid: tbl.RowTypeOID}
		add(rowType, self, 'i')
		add(dependObject{class: pgTypeRelOID, oid: tbl.RowTypeOID - 1}, rowType, 'i')
	}
	for i, c := range tbl.Columns {
		if c.Dropped {
			continue
		}
		n := int16(i + 1)
		add(column(n), dependObject{class: pgTypeRelOID, oid: uint32(buildUserPGAttributeRow(ctx.Catalog, tbl, c)[2].Int)}, 'n')
		if def := (dependObject{class: pgAttrdefRelOID, oid: defaults[n]}); def.oid != 0 && c.GeneratedExpr == "" {
			add(def, column(n), 'a')
		} else if def.oid != 0 {
			add(def, column(n), 'i')
			if e, err := parser.ParseExpr(c.GeneratedExpr); err == nil {
				for _, used := range exprColumnNumbers(tbl, e) {
					add(def, column(used), 'n')
				}
			}
		}
	}

	constraintOf := map[uint32]bool{} // the indexes that a constraint owns
	eachConstraint(ctx, tbl.OID, func(row Row) {
		con := dependObject{class: pgConstraintRelOID, oid: uint32(row[0].Int)}
		index := dependObject{class: self.class, oid: uint32(row[10].Int)}
		key := int2ArrayValues(row[20])
		switch row[3].StringValue() {
		case "p", "u", "x":
			constraintOf[index.oid] = true
			add(index, con, 'i')
			onColumns(con, key, 'a')
		case "f":
			onColumns(con, key, 'a')
			for _, n := range int2ArrayValues(row[21]) {
				add(con, dependObject{self.class, uint32(row[12].Int), int32(n)}, 'n')
			}
			add(con, index, 'n')
		case "c":
			i := slices.IndexFunc(tbl.NamedChecks, func(c catalog.NamedCheckConstraint) bool { return c.OID == con.oid })
			if i >= 0 {
				if e, err := parser.ParseExpr(tbl.NamedChecks[i].Expr); err == nil {
					key = exprColumnNumbers(tbl, e)
				}
			}
			onColumns(con, key, 'a')
			if len(key) > 0 {
				onColumns(con, key, 'n')
			}
		default:
			onColumns(con, key, 'a')
		}
	})
	if tbl.HasToast {
		toast := dependObject{class: self.class, oid: tbl.ToastOID()}
		index := dependObject{class: self.class, oid: tbl.ToastIndexOID()}
		add(toast, self, 'i')
		add(index, dependObject{self.class, toast.oid, 1}, 'a')
		add(index, dependObject{self.class, toast.oid, 2}, 'a')
	}
	for _, idx := range ctx.Catalog.IndexesOnTable(tbl, dbOid) {
		index := dependObject{class: self.class, oid: idx.OID}
		if !constraintOf[idx.OID] {
			plain, inExprs := indexColumnNumbers(tbl, idx)
			onColumns(index, plain, 'a')
			for _, n := range inExprs {
				add(index, column(n), 'a')
			}
		}
		if idx.PartitionParentOID != 0 {
			add(index, dependObject{class: self.class, oid: idx.PartitionParentOID}, 'P')
			add(index, self, 'S')
		}
	}
	for _, list := range [][]catalog.Trigger{tbl.Triggers, tbl.InternalTriggers} {
		for i := range list {
			t := &list[i]
			trigger := dependObject{class: pgTriggerRelOID, oid: t.OID}
			add(trigger, dependObject{class: pgProcRelOID, oid: t.FuncOID}, 'n')
			if t.Internal {
				add(trigger, dependObject{class: pgConstraintRelOID, oid: t.ConstraintOID}, 'i')
				continue
			}
			if t.ParentOID != 0 {
				add(trigger, dependObject{class: pgTriggerRelOID, oid: t.ParentOID}, 'P')
				add(trigger, self, 'S')
			} else {
				add(trigger, self, 'a')
			}
			for _, c := range t.UpdateColumns {
				add(trigger, column(int16(columnNumber(tbl, c)+1)), 'n')
			}
		}
	}
	return rows
}

func int2ArrayValues(d Datum) (out []int16) {
	if d.IsNull() {
		return nil
	}
	for _, s := range strings.FieldsFunc(d.StringValue(), func(r rune) bool { return r < '0' || r > '9' }) {
		n, _ := strconv.Atoi(s)
		out = append(out, int16(n))
	}
	return out
}

// exprColumnNumbers has the columns of tbl in e.
func exprColumnNumbers(tbl *catalog.Table, e parser.Expr) (out []int16) {
	rewriteParserExpr(e, func(x parser.Expr) (parser.Expr, bool) {
		if ref, ok := x.(*parser.ColumnRef); ok {
			if n := int16(columnNumber(tbl, ref.Column) + 1); n > 0 && !slices.Contains(out, n) {
				out = append(out, n)
			}
		}
		return nil, false
	})
	return out
}

func indexColumnNumbers(tbl *catalog.Table, idx *catalog.Index) (plain, inExprs []int16) {
	for i, c := range slices.Concat(idx.Columns, idx.IncludeColumns) {
		if i < len(idx.Columns) && i < len(idx.ColExprs) && idx.ColExprs[i] != nil {
			inExprs = append(inExprs, exprColumnNumbers(tbl, *idx.ColExprs[i])...)
		} else if n := columnNumber(tbl, c); n >= 0 {
			plain = append(plain, int16(n+1))
		}
	}
	if idx.PredicateString != "" {
		if e, err := parser.ParseExpr(idx.PredicateString); err == nil {
			inExprs = append(inExprs, exprColumnNumbers(tbl, e)...)
		}
	}
	return plain, inExprs
}

// syncTableDepend brings the stored rows of tbl up to date. defaults is nil
// when the pg_attrdef rows were not written anew.
func syncTableDepend(ctx *Context, tbl *catalog.Table, defaults map[int16]uint32) error {
	if tbl.IsSequence || !catalogHeapSyncAvailable(ctx) {
		return nil
	}
	want := tableDependRows(ctx, tbl, defaults)
	own := map[dependObject]bool{}
	for _, r := range want {
		own[r.obj] = true
	}
	self := dependObject{class: catalog.RelationRelationId, oid: tbl.OID}
	var gone []dependObject
	outdated := func(r dependRow) bool {
		switch {
		case r.obj == self:
			return r.ref.class == pgNamespaceRelOID || r.kind == 'a' // moved, detached
		case r.obj.whole() == self:
			return r.ref.class == pgTypeRelOID
		case r.obj.class == pgConstraintRelOID:
			return own[r.obj] && r.ref.class == self.class && r.kind != 'S' // S: a partition's copy
		case r.obj.class == self.class:
			return own[r.obj] && (r.ref.whole() == self || r.ref.class == pgConstraintRelOID || r.kind == 'P')
		}
		return false
	}
	have := map[dependRow]bool{}
	eachCatalogTuple(ctx, pgDependRel(ctx), func(ht storage.HeapTuple) {
		r, ok := decodeDependRow(ht.Data)
		if !ok || r.obj.whole() != self && r.ref.whole() != self && !own[r.obj] {
			return
		}
		have[r] = true
		if r.ref.whole() == self && !own[r.obj] &&
			(r.obj.class == pgConstraintRelOID && r.kind == 'a' || r.obj.class == pgAttrdefRelOID && defaults != nil) {
			gone = append(gone, r.obj.whole())
		}
	})
	if len(gone) > 0 {
		if err := dropDependRows(ctx, gone...); err != nil {
			return err
		}
	}
	old := map[dependRow]bool{}
	for r := range have {
		if outdated(r) && !slices.Contains(want, r) {
			old[r] = true
		}
	}
	if err := ctx.MaterializeWriterXID(); err != nil {
		return err
	}
	if len(old) > 0 {
		stampDependRows(ctx, func(r dependRow) bool { return old[r] })
	}
	for _, r := range want {
		if have[r] {
			continue
		}
		if _, err := writeHeapRowCanonical(ctx, pgDependRel(ctx), PGDependColumnsPG18(), Row{
			NewIntDatum(int64(r.obj.class)), NewIntDatum(int64(r.obj.oid)), NewIntDatum(int64(r.obj.sub)),
			NewIntDatum(int64(r.ref.class)), NewIntDatum(int64(r.ref.oid)), NewIntDatum(int64(r.ref.sub)),
			NewStringDatum(string(r.kind)),
		}); err != nil {
			return fmt.Errorf("pg_depend: %w", err)
		}
	}
	return nil
}

func stampDependRows(ctx *Context, match func(dependRow) bool) {
	stampOwnAndLegacyCatalogRows(ctx, pgDependRelOID, ctx.Tx.XID, func(data []byte) bool {
		r, ok := decodeDependRow(data)
		return ok && match(r)
	})
}

// dropDependRows deletes the rows of dropped objects and of what goes with
// them. Tables and indexes go only when named.
func dropDependRows(ctx *Context, objects ...dependObject) error {
	if len(objects) == 0 || !catalogHeapSyncAvailable(ctx) {
		return nil
	}
	if err := ctx.MaterializeWriterXID(); err != nil {
		return err
	}
	var rows []dependRow
	eachCatalogTuple(ctx, pgDependRel(ctx), func(ht storage.HeapTuple) {
		if r, ok := decodeDependRow(ht.Data); ok {
			rows = append(rows, r)
		}
	})
	gone := map[dependObject]bool{}
	for _, o := range objects {
		gone[o] = true
	}
	for more := true; more; {
		more = false
		for _, r := range rows {
			obj := r.obj.whole()
			if gone[r.ref.whole()] && !gone[obj] && r.kind != 'n' &&
				slices.Contains([]uint32{pgTypeRelOID, pgAttrdefRelOID, pgConstraintRelOID, pgTriggerRelOID}, obj.class) {
				gone[obj], more = true, true
			}
		}
	}
	stampDependRows(ctx, func(r dependRow) bool { return gone[r.obj.whole()] || gone[r.ref.whole()] })
	return nil
}

// dropRelationDepend is dropDependRows for tables and indexes.
func dropRelationDepend(ctx *Context, oids ...uint32) error {
	objects := make([]dependObject, len(oids))
	for i, oid := range oids {
		objects[i] = dependObject{class: catalog.RelationRelationId, oid: oid}
	}
	return dropDependRows(ctx, objects...)
}
