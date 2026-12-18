package executor

// M0149-0029e: CREATE EXTENSION writes the extension script's C-language
// functions as real pg_proc rows (plus the pg_depend 'e' membership row), as
// PG does when it runs the script (commands/extension.c execute_extension_script
// → CREATE FUNCTION → ProcedureCreate). goopg implements the functions
// natively, so its own resolution never reads these rows; they exist so that
// a PostgreSQL 18.3 standby replaying goopg's WAL — and anything reading the
// catalog heap — finds the function, its argument defaults and the shared
// library that implements it (probin '$libdir/<ext>').

import (
	"encoding/binary"
	"fmt"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/nodes"
	"github.com/goopg/goopg/internal/storage"
)

// extensionCFunction is one `CREATE FUNCTION ... LANGUAGE C` of an extension
// script at the extension's default version.
type extensionCFunction struct {
	name     string
	argTypes []uint32 // proargtypes
	argNames []string // proargnames ("" for an unnamed argument); nil = none
	defaults []nodes.Node
	retType  uint32
	prosrc   string // the C symbol ('MODULE_PATHNAME', '<symbol>')
	parallel string // proparallel
	strict   bool
}

// extensionCFunctions maps an extension to its script's C functions.
// pg_prewarm 1.2 = pg_prewarm--1.1.sql (pg_prewarm, PARALLEL SAFE) +
// pg_prewarm--1.1--1.2.sql (the autoprewarm functions, which goopg does not
// implement — ledgered, M0149-0029e).
var extensionCFunctions = map[string][]extensionCFunction{
	"pg_prewarm": {{
		name:     "pg_prewarm",
		argTypes: []uint32{catalog.OIDRegclass, catalog.OIDText, catalog.OIDText, catalog.OIDInt8, catalog.OIDInt8},
		argNames: []string{"", "mode", "fork", "first_block", "last_block"},
		// mode text default 'buffer', fork text default 'main',
		// first_block / last_block int8 default null — transformed and
		// coerced to the parameter types, as interpret_function_parameter_list
		// stores them.
		defaults: []nodes.Node{nodes.NewTextConst("buffer"), nodes.NewTextConst("main"), nullInt8Const(), nullInt8Const()},
		retType:  catalog.OIDInt8,
		prosrc:   "pg_prewarm",
		parallel: "s",
	}},
}

func nullInt8Const() nodes.Node {
	c := nodes.NewInt8Const(0)
	c.ConstIsNull = true
	c.Datum = nil
	return c
}

// extensionProbin is the probin MODULE_PATHNAME expands to for an extension
// whose control file sets module_pathname = '$libdir/<name>'.
func extensionProbin(ext string) string { return "$libdir/" + ext }

// buildExtensionCFunctionProcRow is the pg_proc row ProcedureCreate writes for
// f (PGProcColumnsPG18 order).
func buildExtensionCFunctionProcRow(oid, nsOID uint32, ext string, f extensionCFunction) Row {
	argNames := NullDatum
	if f.argNames != nil {
		argNames = NewBytesDatum(pgTextArrayBytes(f.argNames))
	}
	argDefaults := NullDatum
	if len(f.defaults) > 0 {
		argDefaults = NewStringDatum(nodes.OutList(f.defaults))
	}
	return Row{
		NewIntDatum(int64(oid)),                         // 1  oid
		NewStringDatum(f.name),                          // 2  proname
		NewIntDatum(int64(nsOID)),                       // 3  pronamespace
		NewIntDatum(10),                                 // 4  proowner (bootstrap superuser, as extowner)
		NewIntDatum(13),                                 // 5  prolang = c
		NewIntDatum(1),                                  // 6  procost (C default)
		NewIntDatum(0),                                  // 7  prorows
		NewIntDatum(0),                                  // 8  provariadic
		NewIntDatum(0),                                  // 9  prosupport
		NewStringDatum("f"),                             // 10 prokind
		NewBoolDatum(false),                             // 11 prosecdef
		NewBoolDatum(false),                             // 12 proleakproof
		NewBoolDatum(f.strict),                          // 13 proisstrict
		NewBoolDatum(false),                             // 14 proretset
		NewStringDatum("v"),                             // 15 provolatile
		NewStringDatum(f.parallel),                      // 16 proparallel
		NewIntDatum(int64(len(f.argTypes))),             // 17 pronargs
		NewIntDatum(int64(len(f.defaults))),             // 18 pronargdefaults
		NewIntDatum(int64(f.retType)),                   // 19 prorettype
		NewBytesDatum(pgProcOidVectorBytes(f.argTypes)), // 20 proargtypes
		NullDatum,                                       // 21 proallargtypes
		NullDatum,                                       // 22 proargmodes
		argNames,                                        // 23 proargnames
		argDefaults,                                     // 24 proargdefaults (pg_node_tree List)
		NullDatum,                                       // 25 protrftypes
		NewStringDatum(f.prosrc),                        // 26 prosrc
		NewStringDatum(extensionProbin(ext)),            // 27 probin
		NullDatum,                                       // 28 prosqlbody
		NullDatum,                                       // 29 proconfig
		NullDatum,                                       // 30 proacl
	}
}

// writeExtensionMemberProcs journals the extension's C functions as pg_proc
// rows (with both pg_proc index entries) and each one's pg_depend
// membership row (pg_proc, oid, 0) → (pg_extension, extOID, 0) deptype 'e'
// (recordDependencyOnCurrentExtension).
func writeExtensionMemberProcs(ctx *Context, im *catalog.InMemory, ext string, extOID, nsOID uint32) error {
	funcs := extensionCFunctions[ext]
	if len(funcs) == 0 || !catalogHeapSyncAvailable(ctx) {
		return nil
	}
	if err := ctx.MaterializeWriterXID(); err != nil {
		return err
	}
	for _, f := range funcs {
		oid := im.AllocOID()
		tid, err := writeHeapRowCanonical(ctx, pgProcRel(ctx), PGProcColumnsPG18(),
			buildExtensionCFunctionProcRow(oid, nsOID, ext, f))
		if err != nil {
			return fmt.Errorf("pg_proc (extension %s): %w", ext, err)
		}
		if err := insertPgProcOidIndexEntry(ctx, oid, tid); err != nil {
			return fmt.Errorf("pg_proc_oid_index: %w", err)
		}
		if err := insertPgProcPronameArgsNspIndexEntry(ctx, f.name, f.argTypes, nsOID, tid); err != nil {
			return fmt.Errorf("pg_proc_proname_args_nsp_index: %w", err)
		}
		dep := Row{
			NewIntDatum(pgProcRelOID),      // classid = pg_proc
			NewIntDatum(int64(oid)),        // objid
			NewIntDatum(0),                 // objsubid
			NewIntDatum(pgExtensionRelOID), // refclassid = pg_extension
			NewIntDatum(int64(extOID)),     // refobjid
			NewIntDatum(0),                 // refobjsubid
			NewStringDatum("e"),            // deptype DEPENDENCY_EXTENSION
		}
		if _, err := writeHeapRowCanonical(ctx, pgDependRel(ctx), PGDependColumnsPG18(), dep); err != nil {
			return fmt.Errorf("pg_depend (extension %s): %w", ext, err)
		}
	}
	mirrorDependCatalogFiles(ctx)
	return mirrorProcCatalogFiles(ctx)
}

// deleteExtensionMemberProcs is DROP EXTENSION's removal of the member
// functions (findDependentObjects over the 'e' rows): it stamps xmax on the
// pg_proc rows the extension's library implements and on their pg_depend
// membership rows, in the heap that holds the extension.
func deleteExtensionMemberProcs(ctx *Context, ext string, extOID, heapDBOid uint32) {
	if len(extensionCFunctions[ext]) == 0 || !catalogHeapSyncAvailable(ctx) {
		return
	}
	if err := ctx.MaterializeWriterXID(); err != nil {
		return
	}
	probin := extensionProbin(ext)
	cols := PGProcColumnsPG18()
	procRel := storage.RelFileNode{DBOid: heapDBOid, RelOid: pgProcRelOID, Fork: storage.MainFork}
	stampCatalogRowsTuple(ctx, procRel, ctx.Tx.XID, func(ht storage.HeapTuple) bool {
		natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
		d := make(Row, len(cols))
		if err := DecodeRowIntoMctxPGTuple(d, cols, ht.Data, ht.Bitmap, natts, nil); err != nil {
			return false
		}
		return uint32(d[0].Int) >= catalog.FirstUserOID && !d[26].IsNull() && d[26].StringValue() == probin
	})
	depRel := storage.RelFileNode{DBOid: heapDBOid, RelOid: pgDependRelOID, Fork: storage.MainFork}
	stampCatalogRows(ctx, depRel, ctx.Tx.XID, func(data []byte) bool {
		if len(data) < 21 {
			return false
		}
		// classid 0, objid 4, objsubid 8, refclassid 12, refobjid 16, refobjsubid 20, deptype 24.
		return binary.LittleEndian.Uint32(data[0:4]) == pgProcRelOID &&
			binary.LittleEndian.Uint32(data[12:16]) == pgExtensionRelOID &&
			binary.LittleEndian.Uint32(data[16:20]) == extOID
	})
	mirrorDependCatalogFiles(ctx)
	_ = mirrorProcCatalogFiles(ctx)
}
