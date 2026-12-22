package executor

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/utils/adt/array"
)

// alterBuiltinFunctionOwner is ALTER FUNCTION … OWNER TO on a built-in
// function (LookupFuncWithArgs over pg_catalog, then
// AlterObjectOwner_internal on its pg_proc row; alter.c). handled is false
// when the name is not a built-in function, so the caller reports 42883 as
// before. 002_pg_dump runs `ALTER FUNCTION pg_stat_reset OWNER TO …`.
// M0110-0001b.
func (o *ddlOp) alterBuiltinFunctionOwner(s *parser.AlterFunctionStmt, argTypes []catalog.Type) (handled bool, err error) {
	im, ok := o.ctx.Catalog.(*catalog.InMemory)
	if !ok {
		return false, nil
	}
	procOID, found, err := builtinFunctionOID(s.Name, argTypes, s.Args != nil, s.Pos())
	if err != nil || !found {
		return err != nil, err
	}
	// The current owner is initdb's bootstrap superuser (or a role an earlier
	// OWNER TO chose); only a superuser may re-own a built-in here.
	if !o.currentRoleIsSuperuser() {
		return true, &ExecError{Code: "42501", Pos: s.Pos(),
			Message: fmt.Sprintf("must be owner of function %s", s.Name.Name)}
	}
	ownerOID := o.currentDDLOwnerOID()
	if !strings.EqualFold(s.NewOwner, "current_user") {
		oid, found := im.RoleOID(s.NewOwner)
		if !found {
			return true, &ExecError{Code: "42704", Pos: s.Pos(), Message: fmt.Sprintf("role %q does not exist", s.NewOwner)}
		}
		ownerOID = oid
	}
	im.SetBuiltinProcOwner(catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid), procOID, ownerOID)
	return true, nil
}

// builtinFunctionOID is LookupFuncWithArgs over pg_catalog.
func builtinFunctionOID(fn parser.ObjectName, argTypes []catalog.Type, hasArgs bool, pos int) (uint32, bool, error) {
	if fn.Schema != "" && !strings.EqualFold(fn.Schema, "pg_catalog") {
		return 0, false, nil
	}
	name := strings.ToLower(fn.Name)
	if !hasArgs {
		oids := catalog.BuiltinProcOIDsByName(name)
		switch len(oids) {
		case 0:
			return 0, false, nil
		case 1:
			return oids[0], true, nil
		}
		// LookupFuncName without an argument list (parse_func.c).
		return 0, false, &ExecError{Code: "42725", Pos: pos,
			Message: fmt.Sprintf("function name %q is not unique", fn.Name),
			Hint:    "Specify the argument list to select the function unambiguously."}
	}
	want := make([]uint32, len(argTypes))
	for i, t := range argTypes {
		oid, ok := catalog.BuiltinTypnameOID(t.Name)
		if !ok {
			oid, ok = catalog.BuiltinTypeOIDByFormatName(t.Name)
		}
		if !ok {
			return 0, false, nil
		}
		want[i] = oid
	}
	oid, ok := builtinProcByArgs(name, want)
	return oid, ok, nil
}

// procACLText is a function's proacl. A built-in function that nobody has
// granted or revoked has the one of initdb; "" is NULL.
func procACLText(im *catalog.InMemory, oid uint32, owner string) string {
	if text := im.ProcACLText(oid, owner); text != "" {
		return text
	}
	return catalog.BuiltinProcInitACL(oid, aclPutid(im.RoleNameForOID(catalog.BootstrapSuperuserOID)))
}

// syncBuiltinProcACL writes a built-in function's ACL to its pg_proc row. The
// ACL store is keyed by OID and built-in functions have the same one in every
// database, so the ACL is cluster-wide here, as that of schema public: every
// database's queries see it, and the default database's row is read back.
func syncBuiltinProcACL(ctx *Context, im *catalog.InMemory, oid uint32) error {
	saved := ctx.CurrentDatabaseOid
	defer func() { ctx.CurrentDatabaseOid = saved }()
	acl := aclDatum(im, procACLText(im, oid, ""))
	for _, db := range []uint32{catalog.NamespaceDBOid(saved), catalog.DefaultDBOid} {
		ctx.CurrentDatabaseOid = db
		if err := writeBuiltinProcACL(ctx, oid, acl); err != nil {
			return err
		}
		if db == catalog.DefaultDBOid {
			break
		}
	}
	return nil
}

// writeBuiltinProcACL replaces proacl, the last column, and keeps the stored
// form of the others, which are not all values that EncodeRowPG takes back.
func writeBuiltinProcACL(ctx *Context, oid uint32, acl Datum) error {
	if err := ctx.MaterializeWriterXID(); err != nil {
		return err
	}
	rel, cols := pgProcRel(ctx), PGProcColumnsPG18()
	old, tid, err := findCatalogTupleByOID(ctx, rel, oid)
	if err != nil {
		return err
	}
	if old == nil {
		return &ExecError{Code: "XX000", Message: fmt.Sprintf("cache lookup failed for function %d", oid)}
	}
	last := len(cols) - 1
	row := make(Row, len(cols))
	end, err := DecodeRowRangeIntoMctxPGTupleStyled(row, cols, old.Data, old.Bitmap,
		int(old.Header.Infomask2&storage.HeapNattsMask), nil, array.DefaultOutputStyle(), 0, last, 0)
	if err != nil {
		return err
	}
	value, err := EncodeRowPG(cols[last:], Row{acl})
	if err != nil {
		return err
	}
	data := bytes.Clone(old.Data[:end])
	if value[0]&1 == 0 { // a 4-byte varlena header: aclitem[] has double alignment
		data = append(data, make([]byte, -len(data)&7)...)
	}
	data = append(data, value...)
	row[last] = acl
	tuple := storage.NewHeapTuple(effectiveWriterXID(ctx), storage.InvalidTransactionID, data)
	if bitmap := NullBitmapPG(row); len(bitmap) > 0 {
		tuple = storage.NewHeapTupleWithNulls(effectiveWriterXID(ctx), storage.InvalidTransactionID, bitmap, data)
	}
	tuple.Header.SetNatts(len(cols))
	tuple.Header.Infomask |= storage.HeapXmaxInvalid | storage.HeapHasVarWidth
	tuple.Header.SetCmin(ctx.GetCurrentCommandId(true))
	tupleBytes, err := tuple.MarshalBinary()
	if err != nil {
		return err
	}
	newTID, err := updateCatalogTuple(ctx, rel, tid, tuple, tupleBytes)
	if err != nil {
		return fmt.Errorf("pg_proc update: %w", err)
	}
	if err := insertPgProcOidIndexEntry(ctx, oid, newTID); err != nil {
		return fmt.Errorf("pg_proc_oid_index: %w", err)
	}
	_, name, args, _ := catalog.RegprocedureNameParts(oid, nil)
	argOIDs := make([]uint32, len(args))
	for i, a := range args {
		argOIDs[i], _ = catalog.BuiltinTypnameOID(a.Name)
	}
	if err := insertPgProcPronameArgsNspIndexEntry(ctx, name, argOIDs, uint32(row[2].Int), newTID); err != nil {
		return fmt.Errorf("pg_proc_proname_args_nsp_index: %w", err)
	}
	return mirrorProcCatalogFiles(ctx)
}

// findCatalogTupleByOID returns the live tuple whose first column is oid, or nil.
func findCatalogTupleByOID(ctx *Context, rel storage.RelFileNode, oid uint32) (*storage.HeapTuple, storage.ItemPointer, error) {
	nBlocks, err := ctx.Pool.NBlocks(rel)
	if err != nil {
		return nil, storage.ItemPointer{}, err
	}
	for blk := storage.BlockNumber(0); blk < nBlocks; blk++ {
		ht, tid, err := findCatalogTupleOnPage(ctx, rel, blk, oid)
		if ht != nil || err != nil {
			return ht, tid, err
		}
	}
	return nil, storage.ItemPointer{}, nil
}

func findCatalogTupleOnPage(ctx *Context, rel storage.RelFileNode, blk storage.BlockNumber, oid uint32) (*storage.HeapTuple, storage.ItemPointer, error) {
	tid := storage.ItemPointer{Block: blk}
	buf, err := ctx.Pool.Pin(storage.BufferTag{Rel: rel, Block: blk})
	if err != nil {
		return nil, tid, err
	}
	defer ctx.Pool.Unpin(buf)
	buf.RLock()
	defer buf.RUnlock()
	count, err := storage.PageLinePointerCount(buf.Page())
	if err != nil {
		return nil, tid, err
	}
	for tid.Offset = 1; int(tid.Offset) <= int(count); tid.Offset++ {
		ht, err := storage.PageGetHeapTuple(buf.Page(), tid.Offset)
		if err != nil || len(ht.Data) < 4 || binary.LittleEndian.Uint32(ht.Data) != oid || !catalogTupleLive(ctx, ht.Header) {
			continue
		}
		ht.Data, ht.Bitmap = bytes.Clone(ht.Data), bytes.Clone(ht.Bitmap)
		return &ht, tid, nil
	}
	return nil, tid, nil
}
