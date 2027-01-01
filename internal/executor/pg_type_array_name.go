package executor

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
	"github.com/goopg/goopg/internal/storage"
)

// Array type naming for relation rowtypes (pg_type.c makeArrayTypeName /
// moveArrayTypeName, heap.c heap_create_with_catalog). M0149-0001h1a36.
//
// The pg_type heap is the record of which type names a namespace holds, so
// the checks scan it: a row version this transaction has stamped deleted (a
// rewrite in progress) does not count, as in PG's catalog snapshot after the
// delete.

// pg_type physical offsets (pgTypeColumnsPG18, PG 18 FormData_pg_type).
const (
	pgTypeOffName      = 4
	pgTypeOffNamespace = 68
	pgTypeOffIsDefined = 82
	pgTypeOffRelid     = 84
	pgTypeOffElem      = 92
	pgTypeOffArray     = 96
	pgTypeMinFixed     = 100
)

// pgTypeHeapRow is the part of a live pg_type heap row the naming rules read.
type pgTypeHeapRow struct {
	oid, namespace, elem, array, relid uint32
	name                        string
	defined                     bool
	tuple                       storage.HeapTuple // a copy, for a rewrite
}

// livePgTypeRows returns the live rows of the session database's pg_type heap
// for which keep returns true.
func livePgTypeRows(ctx *Context, keep func(r pgTypeHeapRow) bool) []pgTypeHeapRow {
	if ctx == nil || ctx.Pool == nil {
		return nil
	}
	rel := storage.RelFileNode{DBOid: tableCatalogHeapDBOid(ctx), RelOid: catalog.TypeRelationId, Fork: storage.MainFork}
	nBlocks, err := ctx.Pool.NBlocks(rel)
	if err != nil {
		return nil
	}
	var out []pgTypeHeapRow
	for blk := storage.BlockNumber(0); blk < nBlocks; blk++ {
		pinned, err := ctx.Pool.Pin(storage.BufferTag{Rel: rel, Block: blk})
		if err != nil {
			continue
		}
		pinned.RLock()
		page := pinned.Page()
		if count, err := storage.PageLinePointerCount(page); err == nil {
			for lineNo := uint16(1); lineNo <= uint16(count); lineNo++ {
				ht, err := storage.PageGetHeapTuple(page, lineNo)
				if err != nil || !catalogTupleLive(ctx, ht.Header) || len(ht.Data) < pgTypeMinFixed {
					continue
				}
				d := ht.Data
				name := d[pgTypeOffName : pgTypeOffName+64]
				if i := bytes.IndexByte(name, 0); i >= 0 {
					name = name[:i]
				}
				r := pgTypeHeapRow{
					oid:       binary.LittleEndian.Uint32(d[0:4]),
					name:      string(name),
					namespace: binary.LittleEndian.Uint32(d[pgTypeOffNamespace : pgTypeOffNamespace+4]),
					defined:   d[pgTypeOffIsDefined] != 0,
					elem:      binary.LittleEndian.Uint32(d[pgTypeOffElem : pgTypeOffElem+4]),
					array:     binary.LittleEndian.Uint32(d[pgTypeOffArray : pgTypeOffArray+4]),
					relid:     binary.LittleEndian.Uint32(d[pgTypeOffRelid : pgTypeOffRelid+4]),
				}
				if !keep(r) {
					continue
				}
				r.tuple = storage.HeapTuple{Header: ht.Header,
					Bitmap: append([]byte(nil), ht.Bitmap...), Data: append([]byte(nil), ht.Data...)}
				out = append(out, r)
			}
		}
		pinned.RUnlock()
		ctx.Pool.Unpin(pinned)
	}
	return out
}

// pgTypeByName is the TYPENAMENSP syscache probe: the live pg_type row named
// name in namespace ns.
func pgTypeByName(ctx *Context, name string, ns uint32) (pgTypeHeapRow, bool) {
	rows := livePgTypeRows(ctx, func(r pgTypeHeapRow) bool { return r.namespace == ns && r.name == name })
	for _, r := range rows {
		if !staleRowtypeRow(ctx, r) {
			return r, true
		}
	}
	return pgTypeHeapRow{}, false
}

// staleRowtypeRow reports a pg_type row left behind by a catalog path that
// dropped a relation without its rowtype rows (M0150-0120): a rowtype whose
// relation no longer exists, or the array of one. Such a row names no live
// type, so the naming rules do not count it.
func staleRowtypeRow(ctx *Context, r pgTypeHeapRow) bool {
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok {
		return false
	}
	// A rowtype is stale when its relation is gone; a composite type's
	// typrelid names its implicit relation, which is not a table, so a
	// registered composite type is never stale.
	staleRowtype := func(typeOID, relid uint32) bool {
		if relid < catalog.FirstUserOID {
			return false
		}
		if ct, ok := im.LookupCompositeTypeByOID(typeOID); ok && ct != nil {
			return false
		}
		_, _, exists := im.LookupTableByOIDAllDBs(relid)
		return !exists
	}
	if r.relid != 0 {
		return staleRowtype(r.oid, r.relid)
	}
	if r.elem >= catalog.FirstUserOID {
		elems := livePgTypeRows(ctx, func(e pgTypeHeapRow) bool { return e.oid == r.elem })
		return len(elems) == 1 && elems[0].relid != 0 && staleRowtype(elems[0].oid, elems[0].relid)
	}
	return false
}

// makeObjectNameForArray is makeObjectName("", name2, label) (indexcmds.c):
// "_" + name2 [+ "_" + label], with name2 clipped on a character boundary so
// the result fits NAMEDATALEN-1 bytes.
func makeObjectNameForArray(name2, label string) string {
	overhead := 1 // the separator before name2
	if label != "" {
		overhead += len(label) + 1
	}
	avail := 64 - 1 - overhead // NAMEDATALEN - 1
	n := clipToBytes(name2, avail)
	out := "_" + n
	if label != "" {
		out += "_" + label
	}
	return out
}

// clipToBytes is pg_mbcliplen: the longest prefix of s within n bytes that
// ends on a UTF-8 character boundary.
func clipToBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	if n < 0 {
		n = 0
	}
	for n > 0 && n < len(s) && s[n]&0xC0 == 0x80 {
		n--
	}
	return s[:n]
}

// makeArrayTypeName is pg_type.c makeArrayTypeName: "_" + typeName, or, when
// that name is taken in the namespace, "_" + typeName + "_" + N for the first
// free N.
// selfOID is a type whose own row does not count as a conflict (the array
// being named, when a rewrite still finds it; 0 for none).
func makeArrayTypeName(ctx *Context, typeName string, ns, selfOID uint32) string {
	name := makeObjectNameForArray(typeName, "")
	for pass := 1; ; pass++ {
		if r, taken := pgTypeByName(ctx, name, ns); !taken || (selfOID != 0 && r.oid == selfOID) {
			return name
		}
		name = makeObjectNameForArray(typeName, strconv.Itoa(pass))
	}
}

// moveRelationTypeNameConflict is heap_create_with_catalog's type-name check
// for a relation named relName in namespace ns (heap.c): a type of that name
// that is an autogenerated array type is renamed out of the way with
// moveArrayTypeName; any other type of that name is 42710 "type already
// exists". selfOID is the relation's own rowtype, which a rewrite may still
// find. A shell type is left to the caller, as PG does.
func moveRelationTypeNameConflict(ctx *Context, relName string, ns, selfOID uint32) error {
	old, ok := pgTypeByName(ctx, relName, ns)
	if !ok || old.oid == selfOID || old.oid == selfOID-1 || !old.defined {
		return nil
	}
	if moved, err := moveArrayTypeName(ctx, old, relName, ns); err != nil || moved {
		return err
	}
	return &ExecError{Code: "42710", Message: fmt.Sprintf("type %q already exists", relName),
		Hint: "A relation has an associated type of the same name, so you must use a name that doesn't conflict with any existing type."}
}

// moveArrayTypeName is pg_type.c moveArrayTypeName: when old is an
// autogenerated array type (its element's typarray is old), rename it to
// makeArrayTypeName(typeName) so typeName becomes free. It reports false for
// any other type.
func moveArrayTypeName(ctx *Context, old pgTypeHeapRow, typeName string, ns uint32) (bool, error) {
	if old.elem == 0 {
		return false, nil
	}
	elems := livePgTypeRows(ctx, func(r pgTypeHeapRow) bool { return r.oid == old.elem })
	if len(elems) == 0 || elems[0].array != old.oid {
		return false, nil
	}
	newName := makeArrayTypeName(ctx, typeName, ns, old.oid)
	row := make(Row, len(pgTypeColumnsPG18()))
	if err := DecodeHeapTupleRowInto(row, pgTypeColumnsPG18(), old.tuple, nil); err != nil {
		return false, fmt.Errorf("pg_type %d: %w", old.oid, err)
	}
	row[1] = NewStringDatum(newName)
	if err := updateTypeHeapRowWithIndexes(ctx, row); err != nil {
		return false, err
	}
	return true, nil
}

// pgTypeRowName is the typname of a pg_type heap row's data.
func pgTypeRowName(data []byte) string {
	if len(data) < pgTypeOffName+64 {
		return ""
	}
	name := data[pgTypeOffName : pgTypeOffName+64]
	if i := bytes.IndexByte(name, 0); i >= 0 {
		name = name[:i]
	}
	return string(name)
}

// deletedRowtypeNames are a relation's rowtype and array type names as a
// catalog rewrite found them when it stamped the rows deleted.
type deletedRowtypeNames struct{ rowName, arrayName string }

type rowtypeNamesKey struct{ db, rel uint32 }

// rememberDeletedRowtypeNames carries the names from
// deleteRelationRowtypeFromCatalogHeap to the syncTableToCatalogHeap that
// re-writes the rows in the same command (ctx.deletedRowtypes). It used to be
// a process-wide map that a DROP, which writes nothing back, left one entry
// in per dropped relation until restart (M0150-0124).
func rememberDeletedRowtypeNames(ctx *Context, db, rel uint32, n deletedRowtypeNames) {
	if n.arrayName == "" {
		return
	}
	if ctx.deletedRowtypes == nil {
		ctx.deletedRowtypes = map[rowtypeNamesKey]deletedRowtypeNames{}
	}
	ctx.deletedRowtypes[rowtypeNamesKey{db, rel}] = n
}

// relationArrayTypeName is the name the relation's rowtype array is written
// under. A rewrite that keeps the relation's name keeps the array's name too
// — PG renames the array only in RenameTypeInternal, and ALTER ... OWNER /
// ADD COLUMN / SET SCHEMA leave typname alone — so an array once named
// `_x_1` stays so after the conflicting type is gone. A new relation, or one
// renamed, takes makeArrayTypeName's first free name.
func relationArrayTypeName(ctx *Context, tbl *catalog.Table, ns uint32) string {
	key := rowtypeNamesKey{tableCatalogHeapDBOid(ctx), tbl.OID}
	if n, ok := ctx.deletedRowtypes[key]; ok {
		delete(ctx.deletedRowtypes, key)
		if n.rowName == tbl.Name {
			if r, taken := pgTypeByName(ctx, n.arrayName, ns); !taken || r.oid == tbl.RowTypeOID-1 {
				return n.arrayName
			}
		}
	}
	return makeArrayTypeName(ctx, tbl.Name, ns, tbl.RowTypeOID-1)
}

// relationTypeNamespaceOID is the namespace a relation's rowtype lives in:
// the relation's own. A temporary relation's is its session's pg_temp_N
// (heap_create_with_catalog passes relnamespace to AddNewRelationType); the
// rows used to name public, so a temp table's rowtype collided with a
// public type of the same name. M0149-0001h1a36.
func relationTypeNamespaceOID(cat catalog.Catalog, tbl *catalog.Table, dbOid ...uint32) uint32 {
	if tbl.Temp && tbl.TempOwner != "" {
		if im, ok := underlyingInMemory(cat); ok {
			if oid := im.TempNamespaceOID(tbl.TempOwner); oid != 0 {
				return oid
			}
		}
	}
	return namespaceOIDForSchema(cat, tbl.Schema, dbOid...)
}

// pgTypeStoredName is the typname of oid's live pg_type row, "" when none.
func pgTypeStoredName(ctx *Context, oid uint32) string {
	rows := livePgTypeRows(ctx, func(r pgTypeHeapRow) bool { return r.oid == oid })
	if len(rows) == 0 {
		return ""
	}
	return rows[0].name
}

// moveArrayHoldingName is the moveArrayTypeName call of the CREATE TYPE /
// CREATE DOMAIN paths and of RenameTypeInternal (typecmds.c, pg_type.c): an
// autogenerated array type that holds name in ns is renamed out of the way.
// The type's own rows (exempt) never count. A non-array type of that name is
// left to the caller's own duplicate check.
func moveArrayHoldingName(ctx *Context, name string, ns uint32, exempt ...uint32) error {
	old, ok := pgTypeByName(ctx, name, ns)
	if !ok || !old.defined {
		return nil
	}
	for _, e := range exempt {
		if old.oid == e {
			return nil
		}
	}
	_, err := moveArrayTypeName(ctx, old, name, ns)
	return err
}

// userTypeArrayName is the name a user type's array row is written under: its
// stored name while the type keeps its name (prevBase/prevArray are the
// stored names before this write, "" for a new type), else
// makeArrayTypeName's first free name (RenameTypeInternal renames the array
// with the type). M0149-0001h1a36.
func userTypeArrayName(ctx *Context, baseName string, ns, arrayOID uint32, prevBase, prevArray string) string {
	if prevArray != "" && prevBase == baseName {
		if r, taken := pgTypeByName(ctx, prevArray, ns); !taken || r.oid == arrayOID {
			return prevArray
		}
	}
	return makeArrayTypeName(ctx, baseName, ns, arrayOID)
}

// writeUserTypeRows writes (or, with update, rewrites) a user type's pg_type
// row and its array row by the naming rules above: a type taking a new name
// first moves an autogenerated array holding it, and the array keeps its
// name unless the type was renamed. prevBase/prevArray are the stored names
// before the write ("" to read them from the heap now).
func writeUserTypeRows(ctx *Context, base, array Row, update bool, prevBase, prevArray string) error {
	baseOID, arrayOID := uint32(base[0].Int), uint32(array[0].Int)
	name, ns := base[1].StringValue(), uint32(base[2].Int)
	if update && prevBase == "" && prevArray == "" {
		prevBase, prevArray = pgTypeStoredName(ctx, baseOID), pgTypeStoredName(ctx, arrayOID)
	}
	if prevBase != name {
		if err := moveArrayHoldingName(ctx, name, ns, baseOID, arrayOID); err != nil {
			return err
		}
	}
	write := writeTypeHeapRowWithIndexes
	if update {
		write = updateTypeHeapRowWithIndexes
	}
	if err := write(ctx, base); err != nil {
		return err
	}
	array[1] = NewStringDatum(userTypeArrayName(ctx, name, ns, arrayOID, prevBase, prevArray))
	return write(ctx, array)
}

// checkRenamedTypeName refuses a name for a new or renamed type that another type of
// its schema has (DefineEnum, DefineDomain, RenameTypeInternal): the types of one kind only are in one
// registry. An autogenerated array type makes room when the rows are written.
func checkRenamedTypeName(ctx *Context, ns uint32, name string) error {
	if !catalogHeapSyncAvailable(ctx) {
		return nil
	}
	old, ok := pgTypeByName(ctx, name, typeNamespace(ns))
	if !ok {
		return nil
	}
	if old.elem != 0 {
		elems := livePgTypeRows(ctx, func(r pgTypeHeapRow) bool { return r.oid == old.elem })
		if len(elems) > 0 && elems[0].array == old.oid {
			return nil
		}
	}
	return &ExecError{Code: "42710", Message: fmt.Sprintf("type \"%s\" already exists", name)}
}

// checkRangeTypeNames ports DefineRange's type-name checks (typecmds.c),
// made before the range is registered: an autogenerated array holding the
// range's name is moved out of the way; a multirange_type_name given in the
// statement may also displace such an array; an automatically derived
// multirange name that is taken is 42710 (makeMultirangeTypeName, pg_type.c).
// M0149-0001h1a36.
func (o *ddlOp) checkRangeTypeNames(s *parser.CreateTypeStmt, ns, multirangeNs uint32) error {
	ctx := o.ctx
	if !catalogHeapSyncAvailable(ctx) {
		return nil
	}
	// A defined type of the name is moved when it is an autogenerated
	// array, else 42710 (DefineRange's two checks).
	takeName := func(n string, ns uint32) error {
		old, ok := pgTypeByName(ctx, n, ns)
		if !ok || !old.defined {
			return nil
		}
		moved, err := moveArrayTypeName(ctx, old, n, ns)
		if err != nil || moved {
			return err
		}
		return &ExecError{Code: "42710", Message: fmt.Sprintf("type %q already exists", n)}
	}
	name := s.Name
	if err := takeName(name, ns); err != nil {
		return err
	}
	if mr := s.RangeMultirangeName; mr != "" && s.RangeMultirangeQuoted {
		// A quoted name is a name, not a keyword type (M0150-0122).
		return takeName(mr, multirangeNs)
	} else if mr != "" {
		// The words of the grammar are types of pg_catalog.
		switch mr {
		case "numeric", "varchar", "bit", "varbit", "time", "timestamp", "interval":
			return &ExecError{Code: "42710", Message: fmt.Sprintf("type %q already exists", mr)}
		}
		if oid := catalog.TypeNameToOID(mr); oid != catalog.OIDText && !parsefunc.IsBuiltinType(mr) {
			return &ExecError{Code: "42710", Message: fmt.Sprintf("type %q already exists", functionCatalog(ctx).GoopgTypeName(oid))}
		}
		return takeName(mr, multirangeNs)
	}
	mr := name + "_multirange"
	if i := strings.Index(name, "range"); i >= 0 {
		mr = name[:i] + "multi" + name[i:]
	}
	if _, taken := pgTypeByName(ctx, mr, ns); taken {
		return &ExecError{Code: "42710", Message: fmt.Sprintf("type %q already exists", mr),
			Detail: fmt.Sprintf("Failed while creating a multirange type for type %q.", s.Name),
			Hint:   `You can manually specify a multirange type name using the "multirange_type_name" attribute.`}
	}
	return nil
}

// makeObjectName clips the longer of the two names until all fits
// (indexcmds.c).
func makeObjectName(name1, name2, label string) string {
	avail := 64 - 1 - len(label) - 1
	if name2 != "" {
		avail--
	}
	n1, n2 := len(name1), len(name2)
	for n1+n2 > avail {
		if n1 > n2 {
			n1--
		} else {
			n2--
		}
	}
	out := clipToBytes(name1, n1)
	if name2 != "" {
		out += "_" + clipToBytes(name2, n2)
	}
	return out + "_" + label
}
