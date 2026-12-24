package executor

// B1.2 (docs/design/wal-pg-identical-stream/02c §2): pg_proc heap journaling.
// Function/procedure DDL writes real pg_proc heap rows — the WAL stream
// carries ordinary XLOG_HEAP_* records like PostgreSQL — replacing the seven
// bespoke function RecordKinds (61-64, 121-123). The routines registry stays
// the write-through cache and carries each routine's live heap TID.
//
// Index maintenance for pg_proc_oid_index(2690) / pg_proc_proname_args_nsp_
// index(2691) runs at every heap write (B2-prep): both bootstrap trees are
// multi-level (3397 entries), so entries ride the descent path in
// sys_catalog_btree_multilevel.go; 2691 is the first variable-length key
// (proargtypes oidvector). Non-HOT updates insert fresh entries at the new
// TID — old entries point at dead heap versions, exactly PG's convention
// (reaped by vacuum, never updated in place).

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser/parsefunc"
	"github.com/goopg/goopg/internal/storage"
)

// pgProcRelOID is pg_proc's relation OID (catalog.ProcedureRelationId).
const pgProcRelOID = 1255

// PGProcColumnsPG18 mirrors initdb's pgProcColDefs (FormData_pg_proc,
// postgres/src/include/catalog/pg_proc.h): the 30-column PG18 layout.
// Exported for the initdb reload descriptor.
func PGProcColumnsPG18() []catalog.Column {
	return []catalog.Column{
		{Name: "oid", Type: catalog.Type{Name: "oid"}},
		{Name: "proname", Type: catalog.Type{Name: "name"}},
		{Name: "pronamespace", Type: catalog.Type{Name: "oid"}},
		{Name: "proowner", Type: catalog.Type{Name: "oid"}},
		{Name: "prolang", Type: catalog.Type{Name: "oid"}},
		{Name: "procost", Type: catalog.Type{Name: "float4"}},
		{Name: "prorows", Type: catalog.Type{Name: "float4"}},
		{Name: "provariadic", Type: catalog.Type{Name: "oid"}},
		{Name: "prosupport", Type: catalog.Type{Name: "regproc"}},
		{Name: "prokind", Type: catalog.Type{Name: "char"}},
		{Name: "prosecdef", Type: catalog.Type{Name: "bool"}},
		{Name: "proleakproof", Type: catalog.Type{Name: "bool"}},
		{Name: "proisstrict", Type: catalog.Type{Name: "bool"}},
		{Name: "proretset", Type: catalog.Type{Name: "bool"}},
		{Name: "provolatile", Type: catalog.Type{Name: "char"}},
		{Name: "proparallel", Type: catalog.Type{Name: "char"}},
		{Name: "pronargs", Type: catalog.Type{Name: "int2"}},
		{Name: "pronargdefaults", Type: catalog.Type{Name: "int2"}},
		{Name: "prorettype", Type: catalog.Type{Name: "oid"}},
		{Name: "proargtypes", Type: catalog.Type{Name: "oidvector"}},
		{Name: "proallargtypes", Type: catalog.Type{Name: "oid[]"}},
		{Name: "proargmodes", Type: catalog.Type{Name: "char[]"}},
		{Name: "proargnames", Type: catalog.Type{Name: "text[]"}},
		{Name: "proargdefaults", Type: catalog.Type{Name: "pg_node_tree"}},
		{Name: "protrftypes", Type: catalog.Type{Name: "oid[]"}},
		{Name: "prosrc", Type: catalog.Type{Name: "text"}},
		{Name: "probin", Type: catalog.Type{Name: "text"}},
		{Name: "prosqlbody", Type: catalog.Type{Name: "pg_node_tree"}},
		{Name: "proconfig", Type: catalog.Type{Name: "text[]"}},
		{Name: "proacl", Type: catalog.Type{Name: "aclitem[]"}},
	}
}

// pgProcOidVectorBytes is the executor twin of initdb's oidVectorBytes
// (initdb.go:2428): a 24-byte 1-D no-null ArrayType header (elemtype
// OID=26), vl_len_ = total<<2, then n uint32 elements. Twins must agree
// byte-for-byte — the reload decodes with the shared PG-tuple decoder.
func pgProcOidVectorBytes(oids []uint32) []byte {
	const headerSize = 24
	total := headerSize + 4*len(oids)
	buf := make([]byte, total)
	binary.LittleEndian.PutUint32(buf[0:4], uint32(total)<<2)
	binary.LittleEndian.PutUint32(buf[4:8], 1)
	binary.LittleEndian.PutUint32(buf[8:12], 0)
	binary.LittleEndian.PutUint32(buf[12:16], 26)
	binary.LittleEndian.PutUint32(buf[16:20], uint32(len(oids)))
	binary.LittleEndian.PutUint32(buf[20:24], 0)
	for i, o := range oids {
		binary.LittleEndian.PutUint32(buf[24+i*4:28+i*4], o)
	}
	return buf
}

// pgProcArgOIDs returns the pg_type OID of every parameter of r, in
// declaration order. Deferral row 1351: the CREATE-time resolved OID wins for
// a `char` parameter (ArgTypeOIDs is char-only non-zero), so a quoted
// `"char"` is CHAROID(18) rather than TypeNameToOID's unconditional
// BPCHAROID(1042). The i<len guard is OOB-safe for pre-change routines.
func pgProcArgOIDs(cat catalog.Catalog, r *catalog.Routine) []uint32 {
	argOIDs := make([]uint32, len(r.ArgTypes))
	for i, t := range r.ArgTypes {
		if i < len(r.ArgTypeOIDs) && r.ArgTypeOIDs[i] != 0 {
			argOIDs[i] = r.ArgTypeOIDs[i]
		} else {
			argOIDs[i] = PGProcTypeOID(cat, t.Name, r.DBOid)
		}
	}
	return argOIDs
}

// PGProcTypeOID resolves a routine parameter or result type spelling to the
// pg_type OID that pg_proc's proargtypes / proallargtypes / prorettype carry.
// A built-in name goes through catalog.TypeNameToOID; a user enum, domain,
// composite or range type (or `t[]`, its array type) resolves through the
// catalog registry of the routine's database. PG stores the OID that
// LookupTypeName found at CREATE FUNCTION (interpret_function_parameter_list,
// ProcedureCreate); goopg resolved only built-in names and wrote 0 for every
// user type, so pg_proc rows of functions over a composite, enum or domain
// had an invalid type OID (M0148-0001j4 item 2).
//
// routineDB is the routine's DBOid — the namespace key (NamespaceDBOid),
// which folds the postgres database (PostgresDBOid) into DefaultDBOid —
// while user types are keyed by the connection's raw database OID, so for
// the default database every raw OID that folds into it is tried.
//
// TypeNameToOID maps every name it does not know to text (25), so a user
// type used to be written as text in the heap row (and as 0 by the virtual
// view). A non-text answer is a built-in and wins; a text answer for a name
// other than `text` is TypeNameToOID's fallback, so the user registries are
// consulted first and the text fallback is kept only when they know nothing
// either.
func PGProcTypeOID(cat catalog.Catalog, spelling string, routineDB uint32) uint32 {
	if oid, ok := pgProcPseudoTypeOIDs[strings.ToLower(strings.TrimSpace(spelling))]; ok {
		return oid
	}
	builtin := catalog.TypeNameToOID(spelling)
	base, isArray := depTypeRef(spelling)
	if builtin != catalog.OIDText || base == "text" || base == "" {
		return builtin
	}
	if oid := RoutineTypeOID(cat, spelling); oid != 0 && oid < catalog.FirstUserOID { // TypeNameToOID does not know all, as bit[]
		return oid
	}
	if oid := userTypeOID(cat, base, isArray, routineDB); oid != 0 {
		return oid
	}
	return builtin
}

// pgProcPseudoTypeOIDs are PG's pseudo-types (typtype 'p', pg_type.dat) a
// routine's signature can name. TypeNameToOID knows none of them and falls
// back to text, so a `RETURNS void` function was written with prorettype 25;
// a PG standby then saw a text-returning function and CREATE OR REPLACE
// failed with "cannot change return type of existing function".
// M0149-0015e.
var pgProcPseudoTypeOIDs = map[string]uint32{
	"void": 2278, "trigger": 2279, "event_trigger": 3838, "record": 2249,
	"cstring": 2275, "\"any\"": 2276, "any": 2276, "anyarray": 2277,
	"anyelement": 2283, "anynonarray": 2776, "anyenum": 3500, "anyrange": 3831,
	"anymultirange": 4537, "anycompatible": 5077, "anycompatiblearray": 5078,
	"anycompatiblenonarray": 5079, "anycompatiblerange": 5080,
	"anycompatiblemultirange": 4538, "language_handler": 2280, "fdw_handler": 3115,
	"table_am_handler": 269, "index_am_handler": 325, "tsm_handler": 3310,
	"pg_ddl_command": 32, "internal": 2281,
}

// userTypeOID is PGProcTypeOID's user-registry arm: the OID (or, for isArray,
// the array type's OID) of user type base in the routine's database, else 0.
func userTypeOID(cat catalog.Catalog, base string, isArray bool, routineDB uint32) uint32 {
	var im *catalog.InMemory
	switch c := cat.(type) {
	case *catalog.InMemory:
		im = c
	case *catalog.SearchPathCatalog:
		im, _ = c.Catalog.(*catalog.InMemory)
	}
	if im == nil {
		return 0
	}
	dbs := []uint32{routineDB}
	if routineDB == 0 || routineDB == catalog.DefaultDBOid {
		// Every raw connection OID that NamespaceDBOid folds into the
		// default namespace: postgres (5), the default key itself, and 0
		// (a session-less context).
		dbs = []uint32{catalog.PostgresDBOid, catalog.DefaultDBOid, 0}
	}
	pick := func(oid, arrayOID uint32) uint32 {
		if isArray {
			return arrayOID
		}
		return oid
	}
	for _, db := range dbs {
		if et, ok := im.LookupEnum(base, db); ok && et != nil {
			return pick(et.OID, et.ArrayOID)
		}
		if d, ok := im.LookupDomain(base, db); ok && d != nil {
			return pick(d.OID, d.ArrayOID)
		}
		if ct := im.LookupCompositeType(base, db); ct != nil {
			return pick(ct.OID, ct.ArrayOID)
		}
		if rt, ok := im.LookupRangeType(base, db); ok && rt != nil {
			return pick(rt.OID, rt.ArrayOID)
		}
		if rt, ok := im.LookupRangeTypeByMultirangeName(base, db); ok {
			return pick(rt.MultirangeOID, rt.MultirangeArrayOID)
		}
	}
	return 0
}

// pgProcInputArgOIDs is proargtypes: the input parameters only (IN, INOUT,
// VARIADIC). OUT parameters and RETURNS TABLE columns are results and are
// listed only in proallargtypes (M0146-0165). The heap row and the
// (proname, proargtypes, pronamespace) index key both use it.
func pgProcInputArgOIDs(cat catalog.Catalog, r *catalog.Routine) []uint32 {
	all := pgProcArgOIDs(cat, r)
	in := make([]uint32, 0, len(all))
	for i, o := range all {
		if i < len(r.ArgModes) && r.ArgModes[i] == "o" {
			continue
		}
		in = append(in, o)
	}
	return in
}

// pgProcNonDefaultModes returns proargmodes when some parameter is not a
// plain IN one, and false when every parameter is IN (proargmodes NULL).
func pgProcNonDefaultModes(r *catalog.Routine) ([]byte, bool) {
	nonDefault := false
	modes := make([]byte, len(r.ArgTypes))
	for i := range r.ArgTypes {
		modes[i] = 'i'
		if i < len(r.ArgModes) && r.ArgModes[i] != "" {
			modes[i] = r.ArgModes[i][0]
		}
		if modes[i] != 'i' {
			nonDefault = true
		}
	}
	return modes, nonDefault
}

// pgOidArrayBytes builds an oid[] (elemtype OID=26) ArrayType blob: the
// oidvector layout with PG's array lower bound 1.
func pgOidArrayBytes(oids []uint32) []byte {
	buf := pgProcOidVectorBytes(oids)
	binary.LittleEndian.PutUint32(buf[20:24], 1)
	return buf
}

// pgProcLangOID maps a routine's language name to pg_language's OID:
// internal=12, c=13, sql=14, plpgsql=13627 (stock PG 18.3 initdb value,
// matching goopg's pg_language virtual row — see pg_proc_view.go).
func pgProcLangOID(lang string) int64 {
	switch lang {
	case "internal":
		return 12
	case "c":
		return 13
	case "plpgsql":
		return 13627
	default: // "sql" and anything unregistered renders as SQL
		return 14
	}
}

// buildPGProcRow builds the 30-column PG18-physical pg_proc row for a user
// routine. Value semantics mirror the pg_proc virtual view (pg_proc_view.go)
// and upstream CREATE FUNCTION defaults.
func buildPGProcRow(cat catalog.Catalog, r *catalog.Routine, dbOid ...uint32) Row {
	kind := r.KindChar
	if kind == "" {
		if r.IsProcedure {
			kind = "p"
		} else if r.IsWindow {
			kind = "w"
		} else {
			kind = "f"
		}
	}
	vol := r.Volatile
	if vol == "" {
		vol = "v"
	}
	par := r.Parallel
	if par == "" {
		par = "u" // PG CREATE FUNCTION default: PARALLEL UNSAFE
	}
	cost := int64(100)
	if r.Language == "internal" || r.Language == "c" {
		cost = 1
	}
	if r.Cost != "" {
		if v, err := strconv.ParseFloat(r.Cost, 64); err == nil {
			cost = int64(v)
		}
	}
	rows := int64(0)
	if r.ReturnsSet {
		rows = 1000
	}
	if r.Rows != "" {
		if v, err := strconv.ParseFloat(r.Rows, 64); err == nil {
			rows = int64(v)
		}
	}
	argOIDs := pgProcArgOIDs(cat, r)
	inArgOIDs := pgProcInputArgOIDs(cat, r)
	// proallargtypes / proargmodes list every parameter, and are non-NULL only
	// when some parameter is not a plain IN one (interpret_function_parameter_list).
	allArgTypes, argModes := NullDatum, NullDatum
	if modes, ok := pgProcNonDefaultModes(r); ok {
		allArgTypes = NewBytesDatum(pgOidArrayBytes(argOIDs))
		argModes = NewBytesDatum(pgCharArrayBytes(modes))
	}
	// Deferral row 1361: prefer the CREATE-time resolved RETURN-type OID
	// (ReturnTypeOID is char-only non-zero), so a `RETURNS "char"` writes
	// CHAROID(18) into prorettype instead of TypeNameToOID's unconditional
	// BPCHAROID(1042) — sibling of the proargtypes handling above.
	retTypeOID := PGProcTypeOID(cat, r.ReturnType.Name, r.DBOid)
	if r.ReturnTypeOID != 0 {
		retTypeOID = r.ReturnTypeOID
	}
	nargDefaults := 0
	for _, d := range r.ArgDefaults {
		if d != "" {
			nargDefaults++
		}
	}
	// Absent nullable columns are genuinely NULL (pg_class builder
	// convention, pg18_user_catalog_rows.go): PG branches on attisnull for
	// these — a non-NULL empty text varlena in prosqlbody would send every
	// SQL-function call on a real PG standby into stringToNode(""), and an
	// empty non-array value in proargnames/proallargtypes would corrupt
	// array deconstruction in FuncnameGetCandidates.
	argNames := NullDatum
	if len(r.ArgNames) > 0 {
		hasName := false
		for _, n := range r.ArgNames {
			if n != "" {
				hasName = true
				break
			}
		}
		if hasName {
			argNames = NewBytesDatum(pgTextArrayBytes(r.ArgNames))
		}
	}
	probin := NullDatum
	if r.Probin != "" {
		probin = NewStringDatum(r.Probin)
	}
	proconfig := NullDatum
	if len(r.Config) > 0 {
		proconfig = NewBytesDatum(pgTextArrayBytes(r.Config))
	}
	return Row{
		NewIntDatum(int64(r.OID)), // 1  oid
		NewStringDatum(r.Name),    // 2  proname
		NewIntDatum(int64(namespaceOIDForSchema(cat, r.Schema, dbOid...))), // 3  pronamespace
		NewIntDatum(int64(r.OwnerOrDefault())),                             // 4  proowner
		NewIntDatum(pgProcLangOID(r.Language)),                             // 5  prolang
		NewIntDatum(cost),                                                  // 6  procost
		NewIntDatum(rows),                                                  // 7  prorows
		NewIntDatum(int64(RoutineVariadicOID(cat, r))),                     // 8  provariadic
		NewIntDatum(0),                                                     // 9  prosupport
		NewStringDatum(kind),                                               // 10 prokind
		NewBoolDatum(r.SecurityDefiner),                                    // 11 prosecdef
		NewBoolDatum(r.Leakproof),                                          // 12 proleakproof
		NewBoolDatum(r.Strict),                                             // 13 proisstrict
		NewBoolDatum(r.ReturnsSet),                                         // 14 proretset
		NewStringDatum(vol),                                                // 15 provolatile
		NewStringDatum(par),                                                // 16 proparallel
		NewIntDatum(int64(len(inArgOIDs))),                                 // 17 pronargs
		NewIntDatum(int64(nargDefaults)),                                   // 18 pronargdefaults
		NewIntDatum(int64(retTypeOID)),                                     // 19 prorettype
		NewBytesDatum(pgProcOidVectorBytes(inArgOIDs)),                     // 20 proargtypes
		allArgTypes,                                                        // 21 proallargtypes
		argModes,                                                           // 22 proargmodes
		argNames,                                                           // 23 proargnames
		argDefaultsDatum(cat, r),                                                // 24 proargdefaults (see pgProcArgMetaJSON)
		NullDatum,                                                          // 25 protrftypes
		NewStringDatum(r.Body),                                             // 26 prosrc
		probin,                                                             // 27 probin
		NullDatum,                                                          // 28 prosqlbody (NULL ⇒ PG executes prosrc)
		proconfig,                                                          // 29 proconfig
		procACLDatum(cat, r),                                           // 30 proacl (NULL ⇒ owner + PUBLIC EXECUTE default)
	}
}

// RoutineVariadicOID is pg_proc.provariadic.
func RoutineVariadicOID(cat catalog.Catalog, r *catalog.Routine) uint32 {
	for i, m := range r.ArgModes {
		if m != "v" || i >= len(r.ArgTypeOIDs) {
			continue
		}
		switch t := r.ArgTypeOIDs[i]; t {
		case parsefunc.AnyArrayOID:
			return parsefunc.AnyElementOID
		case parsefunc.AnyCompatibleArrayOID:
			return parsefunc.AnyCompatibleOID
		case parsefunc.AnyOID:
			return parsefunc.AnyOID
		default:
			if at := parsefunc.NewCatalog(cat).Type(t); at != nil {
				return at.Elem
			}
		}
	}
	return 0
}

// procACLDatum is pg_proc.proacl for a user routine. M0146-0161.
func procACLDatum(cat catalog.Catalog, r *catalog.Routine) Datum {
	im, ok := underlyingInMemory(cat)
	if !ok {
		return NullDatum
	}
	return storedACLDatum(im, catalog.ObjectACLKey(r.DBOid, r.OID))
}

// pgProcArgMetaJSON serializes the Routine metadata the 30 physical columns
// cannot carry faithfully (arg names/modes/defaults as raw SQL, RETURNS
// TABLE shape, BEGIN ATOMIC/RETURN forms, dependency tracking) so the
// startup reload reconstructs the routine with today's WAL-payload fidelity.
// Stored in proargdefaults (pg_node_tree): PostgreSQL reads that column ONLY
// when pronargdefaults > 0 (functions that HAVE defaults were already a
// deviation surface); goopg's reload always reads it. Body is excluded —
// prosrc carries it.
func pgProcArgMetaJSON(r *catalog.Routine) []byte {
	clone := *r
	clone.Body, clone.Probin = "", ""
	b, err := json.Marshal(&clone)
	if err != nil {
		return nil
	}
	return b
}

// argMetaDatum wraps the JSON blob as a text-varlena datum for the
// pg_node_tree column ("" only if marshaling failed).
func argMetaDatum(r *catalog.Routine) Datum {
	b := pgProcArgMetaJSON(r)
	if len(b) == 0 {
		return NewStringDatum("")
	}
	return NewStringDatum(string(b))
}

// DecodePGProcArgMeta reconstructs the Routine from the proargdefaults JSON
// blob + the physical prosrc. Exported for the initdb reload.
func DecodePGProcArgMeta(meta string, body string) (*catalog.Routine, error) {
	var r catalog.Routine
	if err := json.Unmarshal([]byte(meta), &r); err != nil {
		return nil, err
	}
	r.Body = body
	return &r, nil
}

// pgProcRel returns the pg_proc heap relfile for this connection's
// catalog-write database.
func pgProcRel(ctx *Context) storage.RelFileNode {
	return storage.RelFileNode{
		DBOid:  tableCatalogHeapDBOid(ctx),
		RelOid: pgProcRelOID,
		Fork:   storage.MainFork,
	}
}

// mirrorProcCatalogFiles propagates the pg_proc heap file to the postgres
// DB's copy (doc 02a §2.2 review BLOCKER-3 — reload reads base/5).
func mirrorProcCatalogFiles(ctx *Context) error {
	if tableCatalogHeapDBOid(ctx) != catalog.DefaultDBOid {
		return nil
	}
	return mirrorTouchedCatalogsToPostgresDB(ctx)
}

// syncRoutineToCatalogHeap journals CREATE [OR REPLACE] FUNCTION/PROCEDURE:
// a heap INSERT for a new routine, or a non-HOT heap UPDATE of the existing
// row when OR REPLACE preserved the OID and a live row exists.
func syncRoutineToCatalogHeap(ctx *Context, r *catalog.Routine) error {
	rs := routineRegistry(ctx)
	if rs == nil || ctx.Pool == nil || isTempSchemaName(r.Schema) {
		return nil
	}
	row := buildPGProcRow(ctx.Catalog, r, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid))
	if tid, ok := rs.HeapTID(r.OID); ok {
		// After a rollback the version at tid is live again.
		recordCatalogUndo(ctx, func() { rs.SetHeapTID(r.OID, tid) })
		oldTID := storage.ItemPointer{Block: storage.BlockNumber(tid.Block), Offset: tid.Offset}
		newTID, err := updateHeapRowCanonicalPG(ctx, pgProcRel(ctx), PGProcColumnsPG18(), oldTID, row)
		if err != nil {
			return fmt.Errorf("pg_proc update: %w", err)
		}
		rs.SetHeapTID(r.OID, catalog.SchemaHeapTID{Block: uint32(newTID.Block), Offset: newTID.Offset})
		if err := insertPgProcIndexEntries(ctx, r, newTID); err != nil {
			return err
		}
		return mirrorProcCatalogFiles(ctx)
	}
	tid, err := writeHeapRowCanonical(ctx, pgProcRel(ctx), PGProcColumnsPG18(), row)
	if err != nil {
		return fmt.Errorf("pg_proc: %w", err)
	}
	rs.SetHeapTID(r.OID, catalog.SchemaHeapTID{Block: uint32(tid.Block), Offset: tid.Offset})
	if err := insertPgProcIndexEntries(ctx, r, tid); err != nil {
		return err
	}
	return mirrorProcCatalogFiles(ctx)
}

// insertPgProcIndexEntries adds the (oid) and (proname, proargtypes,
// pronamespace) entries for a freshly written pg_proc heap row version.
// Key derivation mirrors buildPGProcRow so index keys and heap columns
// always agree.
func insertPgProcIndexEntries(ctx *Context, r *catalog.Routine, tid storage.ItemPointer) error {
	if err := insertPgProcOidIndexEntry(ctx, r.OID, tid); err != nil {
		return fmt.Errorf("pg_proc_oid_index: %w", err)
	}
	argOIDs := pgProcInputArgOIDs(ctx.Catalog, r)
	nsp := namespaceOIDForSchema(ctx.Catalog, r.Schema, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid))
	if err := insertPgProcPronameArgsNspIndexEntry(ctx, r.Name, argOIDs, nsp, tid); err != nil {
		return fmt.Errorf("pg_proc_proname_args_nsp_index: %w", err)
	}
	return nil
}

// updateRoutineCatalogHeapRow journals every ALTER FUNCTION variant
// (rename/owner/set-schema/flags/config): the registry has already been
// mutated, so rebuild the row from the live Routine and heap-UPDATE it.
// A missing TID (pre-conversion dir) falls back to a fresh INSERT.
func updateRoutineCatalogHeapRow(ctx *Context, r *catalog.Routine) error {
	return syncRoutineToCatalogHeap(ctx, r)
}

// deleteRoutineCatalogHeapRow journals DROP FUNCTION/PROCEDURE: a heap
// DELETE (xl_heap_delete) of the routine's row. Missing TID is a no-op.
func deleteRoutineCatalogHeapRow(ctx *Context, oid uint32) error {
	rs := routineRegistry(ctx)
	if rs == nil || ctx.Pool == nil {
		return nil
	}
	tid, ok := rs.HeapTID(oid)
	if !ok {
		return nil
	}
	if err := ctx.MaterializeWriterXID(); err != nil {
		return err
	}
	rel := pgProcRel(ctx)
	slot, err := ctx.Pool.Pin(storage.BufferTag{Rel: rel, Block: storage.BlockNumber(tid.Block)})
	if err != nil {
		return err
	}
	slot.Lock()
	ht, err := storage.PageGetHeapTuple(slot.Page(), tid.Offset)
	if err != nil || catalogTupleDeleted(ctx, ht.Header) {
		slot.Unlock()
		ctx.Pool.Unpin(slot)
		rs.DeleteHeapTID(oid)
		return nil
	}
	oldTuple, err := ht.MarshalBinary()
	if err != nil {
		slot.Unlock()
		ctx.Pool.Unpin(slot)
		return err
	}
	xmax := effectiveWriterXID(ctx)
	if err := setTupleDeleted(ctx, slot.Page(), tid.Offset, ht.Header, xmax); err != nil {
		slot.Unlock()
		ctx.Pool.Unpin(slot)
		return err
	}
	derr := markHeapDeleteDirtyAndClearVM(ctx, slot, rel, storage.BlockNumber(tid.Block), tid.Offset, xmax, oldTuple)
	slot.Unlock()
	ctx.Pool.Unpin(slot)
	if derr != nil {
		return derr
	}
	rs.DeleteHeapTID(oid)
	return mirrorProcCatalogFiles(ctx)
}
