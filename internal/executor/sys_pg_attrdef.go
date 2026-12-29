package executor

// B5 Slice B (retire RmgrGoopgCatalog=128): column DEFAULT expressions now
// journal as real pg_attrdef heap rows (per-DB, base/<dbOid>/2604) via
// XLOG_HEAP_INSERT, replacing the goopg-private RecordKindColumnDefaults(69)
// record. pg_attrdef was a VIRTUAL table (rows synthesized on demand); it is
// now heap-backed. A real PG18 standby replays the heap inserts (no rmid-128).
//
// Since AI-20260810-011258-003 the two declared indexes ARE materialized:
// initdb bootstraps 2656 (adrelid, adnum) / 2657 (oid) and writeAttrdefRow
// inserts a leaf entry into both after each heap row. goopg's own reload
// still seq-scans base/<dbOid>/2604; the indexes exist for PG's
// AttrDefaultFetch, which has no seq-scan fallback. adbin is stored as SQL text (goopg's
// established pg_node_tree-as-text convention, same as pg_index.indpred),
// re-parsed via parser.ParseExpr on reload — canonical node-tree bytes are a
// separate concern (only matter when PG evaluates the default, not at WAL
// replay). Column layout: postgres/src/include/catalog/pg_attrdef.h.

import (
	"slices"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/nodes"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage"
)

const pgAttrdefRelOID = 2604 // pg_attrdef

// canonicalAttrdefText computes the pg_attrdef.adbin text for a defaulted or
// generated column.
// M0123-S2 (sub-slice 2): when the column's DEFAULT expression is fully
// representable as a canonical PG18 pg_node_tree AND its top-level result type
// matches the column type exactly (pgnodes.ResolveForColumn), it emits the
// canonical S-expression (a leading-'{' string a real PG18 standby can parse via
// stringToNode and EVALUATE — e.g. INSERT ... DEFAULT VALUES on a promoted
// standby); otherwise it degrades to goopg's established SQL-text convention
// (FormatExprForAttrdef, re-parsed by the reload). All-or-nothing per 02e §3: a
// partial canonical emit is never produced, and a type mismatch (DEFAULT 0 on a
// numeric/smallint column) falls back to text so a standby never inserts a
// mistyped Datum. The canonical form is pure ASCII (datum bytes are rendered as
// decimals in nodeToString), so it stores byte-identically through NewStringDatum
// and the reload's StringValue() decode — no codec change; the leading '{' is the
// reload discriminator between the two forms.
func canonicalAttrdefText(ctx *Context, tbl *catalog.Table, col catalog.Column) string {
	if storedAttrdefHolds(ctx.Catalog, tbl, col) {
		return col.StoredExpr
	}
	if col.GeneratedExpr != "" {
		return storedGenerationText(ctx, tbl, col)
	}
	if col.DefaultExpr == nil {
		return ""
	}
	if _, _, text, ok := catalog.UnreadableDefaultOf(col.DefaultExpr); ok {
		return text
	}
	targetOID := catalog.TypeNameToOID(col.Type.Name)
	// Thread the column's typmod so a length-qualified DEFAULT (numeric(p,s),
	// varchar(N), bpchar(N), …) emits the implicit length-coercion FuncExpr PG uses.
	// ColumnTypmod returns the packed atttypmod for modeled types and -1 for bare or
	// non-length-qualified columns, which correctly rejects an inapplicable cast.
	targetTypmod := nodes.ColumnTypmod(col.Type.Name, col.Type.Args)
	if node, ok := nodes.ResolveForColumnTypmod(col.DefaultExpr, targetOID, targetTypmod); ok {
		return nodes.Out(node)
	}
	return catalog.FormatExprForAttrdef(labelledDefault(ctx, col))
}

func isDomainColumn(ctx *Context, col catalog.Column) bool {
	c := functionCatalog(ctx)
	_, domain := c.IsDomain(c.TypeOID(col.Type))
	return domain
}

// labelledDefault is the default with the type of the column on an untyped
// literal, which pg_get_expr shows (coerce_type makes the constant one of it).
func labelledDefault(ctx *Context, col catalog.Column) parser.Expr {
	if col.Type.Name == "interval" && !col.Type.IsArray && len(col.Type.Args) == 0 && intervalFields(col.DefaultExpr) {
		// The constant loses its fields to a column without any.
		return &parser.CastExpr{Operand: col.DefaultExpr, Type: parser.ObjectName{Name: "interval"}}
	}
	lit, ok := col.DefaultExpr.(*parser.StringConst)
	if !ok || lit.BitString {
		return col.DefaultExpr
	}
	c := functionCatalog(ctx)
	typ := c.GetBaseType(c.TypeOID(col.Type))
	name := c.GoopgTypeName(typ)
	if typ == 0 || typ == catalog.OIDText || name == "" {
		return col.DefaultExpr
	}
	cast := &parser.CastExpr{Operand: lit, Type: parser.ObjectName{Name: name}}
	if typ == catalog.OIDInterval {
		cast.Typmods = col.Type.Args
	}
	return cast
}

// intervalFields says that e is a constant of a type like interval hour to minute.
func intervalFields(e parser.Expr) bool {
	switch x := e.(type) {
	case *parser.IntervalLit:
		return x.Typmod != 0
	case *parser.CastExpr:
		_, constant := x.Operand.(*parser.StringConst)
		return constant && len(x.Typmods) > 0 && x.Type.Name == "interval"
	}
	return false
}

// shownAttrdefRows gives the literals among the defaults their type and leaves out
// DEFAULT NULL, for which PostgreSQL stores nothing.
func shownAttrdefRows(ctx *Context, rows [][]string) [][]string {
	im := catalog.BaseInMemory(ctx.Catalog)
	if im == nil {
		return rows
	}
	db, out := catalog.NamespaceDBOid(ctx.CurrentDatabaseOid), rows[:0:0]
	for _, row := range rows {
		rel, _ := strconv.ParseUint(row[1], 10, 32)
		num, _ := strconv.Atoi(row[2])
		if tbl, ok := im.LookupTableByOID(uint32(rel), db); ok && num > 0 && num <= len(tbl.Columns) {
			col := tbl.Columns[num-1]
			if _, null := col.DefaultExpr.(*parser.NullConst); null && col.GeneratedExpr == "" && !isDomainColumn(ctx, col) {
				continue
			}
			if e := labelledDefault(ctx, col); e != col.DefaultExpr && col.GeneratedExpr == "" {
				row = slices.Clone(row)
				row[3] = catalog.FormatExprForAttrdef(e)
			}
		}
		out = append(out, row)
	}
	return out
}

// checkDefaultStorable refuses a default that would read differently after a
// restart, when its text is parsed again.
// ROW(1, 2) comes back as a call of row.
func checkDefaultStorable(e parser.Expr) error {
	if e == nil {
		return nil
	}
	text := catalog.FormatExprForAttrdef(e)
	if back, err := parser.ParseExpr(text); err != nil || !strings.EqualFold(catalog.FormatExprForAttrdef(back), text) {
		return &ExecError{Code: "0A000", Pos: e.Pos(), Message: "this default expression is not supported"}
	}
	return nil
}

// storedGenerationText is what adbin gets for a generated column: normally the
// text itself. An expression that StoredExprText read from a node tree
// becomes one again, since PostgreSQL may have to read the row later.
func storedGenerationText(ctx *Context, tbl *catalog.Table, col catalog.Column) string {
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok {
		return col.GeneratedExpr
	}
	e, err := parser.ParseExpr(col.GeneratedExpr)
	if err != nil || catalog.FormatExprForAttrdef(e) != col.GeneratedExpr {
		return col.GeneratedExpr
	}
	r, err := optimizer.ResolveExprOver(e, im, "", []*catalog.Table{tbl}, []string{""})
	if err != nil {
		return col.GeneratedExpr
	}
	typ := partitionExprType(im, tbl, e, r)
	if typ.IsArray != col.Type.IsArray || typ.Name != col.Type.Name && !catalog.SameBuiltinType(typ.Name, col.Type.Name) ||
		nodes.ColumnTypmod(col.Type.Name, col.Type.Args) != -1 {
		return col.GeneratedExpr // it needs a coercion
	}
	tree, ok := nodes.EncodeKeyExprs([]parser.Expr{e}, relationOfNodes(im, tbl), attributeNames(tbl))
	if !ok {
		return col.GeneratedExpr
	}
	return strings.TrimSuffix(strings.TrimPrefix(tree, "("), ")")
}

// StoredExprText is the text of a generated column's adbin, which is a
// node tree if PostgreSQL wrote it. One that cannot be read is returned as it
// is: writes to the table fail then instead of storing NULL.
func StoredExprText(tbl *catalog.Table, adbin string) string {
	if strings.HasPrefix(adbin, "{") {
		if l, err := nodes.DecodeKeyExprs("("+adbin+")", attributeNames(tbl)); err == nil && len(l) == 1 {
			return catalog.FormatExprForAttrdef(l[0])
		}
	}
	return adbin
}

// PGAttrdefColumnsPG18 mirrors FormData_pg_attrdef (oid, adrelid, adnum, adbin).
// Exported for the initdb heap reload (loadColumnDefaultsFromHeap).
func PGAttrdefColumnsPG18() []catalog.Column {
	return []catalog.Column{
		{Name: "oid", Type: catalog.Type{Name: "oid"}, Ordinal: 0},
		{Name: "adrelid", Type: catalog.Type{Name: "oid"}, Ordinal: 1},
		{Name: "adnum", Type: catalog.Type{Name: "int2"}, Ordinal: 2},
		{Name: "adbin", Type: catalog.Type{Name: "pg_node_tree"}, Ordinal: 3},
	}
}

// writeAttrdefRow writes one pg_attrdef heap row for a table's defaulted column
// (adrelid = table OID, adnum = 1-based ordinal, adbin = the default expression
// as SQL text) into the connecting database's own pg_attrdef heap
// (base/<dbOid>/2604 via tableCatalogHeapDBOid — same routing as the pg_class /
// pg_attribute rows written alongside it). Heap-only. The row's own oid is a
// fresh allocation (identity only; the reload keys on adrelid/adnum).
func writeAttrdefRow(ctx *Context, adrelid uint32, adnum int16, adbin string) (uint32, error) {
	rel := storage.RelFileNode{DBOid: tableCatalogHeapDBOid(ctx), RelOid: pgAttrdefRelOID, Fork: storage.MainFork}
	oid := ctx.Catalog.AllocOID()
	row := Row{
		NewIntDatum(int64(oid)),
		NewIntDatum(int64(adrelid)),
		NewIntDatum(int64(adnum)),
		NewStringDatum(adbin),
	}
	tid, err := writeHeapRowCanonical(ctx, rel, PGAttrdefColumnsPG18(), row)
	if err != nil {
		return 0, err
	}
	// AI-20260810-011258-003: index the row in pg_attrdef's two declared
	// btrees. goopg's own reload seq-scans base/<dbOid>/2604 and needs
	// neither, but PG's AttrDefaultFetch reads defaults ONLY through
	// AttrDefaultIndexId (2656), so an unindexed row leaves a PG standby
	// unable to build the relcache entry of any table with a DEFAULT.
	if err := insertPgAttrdefAdrelidAdnumIndexEntry(ctx, adrelid, adnum, tid); err != nil {
		return 0, err
	}
	return oid, insertPgAttrdefOidIndexEntry(ctx, oid, tid)
}
