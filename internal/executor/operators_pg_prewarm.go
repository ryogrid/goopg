package executor

// pg_prewarm(regclass, mode text DEFAULT 'buffer', fork text DEFAULT 'main',
// first_block int8 DEFAULT NULL, last_block int8 DEFAULT NULL) → int8: the
// contrib/pg_prewarm SQL function (pg_prewarm.c). It loads a fork's blocks
// and returns how many it processed — 'buffer' reads them into shared
// buffers (ReadBufferExtended over a read stream), 'read' reads them from
// storage without keeping them, 'prefetch' asks for them asynchronously.
// 032_relfilenode_reuse uses it to fill a 1MB shared_buffers so the pages of
// a dropped database are evicted (M0149-0029).

import (
	"fmt"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage"
)

func init() {
	RegisterCFunction("pg_prewarm", "pg_prewarm", CFunction{Scalar: pgPrewarm})
}

func pgPrewarm(ctx *Context, args []Datum) (Datum, error) {
	invalid := func(msg, hint string) error {
		return &ExecError{Code: "22023", Message: msg, Hint: hint}
	}
	relArg, modeArg, forkArg, firstArg, lastArg := args[0], args[1], args[2], args[3], args[4]
	if relArg.IsNull() {
		return NullDatum, invalid("relation cannot be null", "")
	}
	if modeArg.IsNull() {
		return NullDatum, invalid("prewarm type cannot be null", "")
	}
	mode := modeArg.StringValue()
	switch mode {
	case "prefetch", "read", "buffer":
	default:
		return NullDatum, invalid("invalid prewarm type", `Valid prewarm types are "prefetch", "read", and "buffer".`)
	}
	if forkArg.IsNull() {
		return NullDatum, invalid("relation fork cannot be null", "")
	}
	forkName := forkArg.StringValue()
	fork, ok := parseForkName(forkName)
	if !ok {
		// forkname_to_number
		return NullDatum, invalid("invalid fork name", `Valid fork names are "main", "fsm", "vm", and "init".`)
	}

	oid := uint32(relArg.Int)
	cat, isMem := ctx.Catalog.(*catalog.InMemory)
	if !isMem || ctx.Pool == nil {
		return NullDatum, &ExecError{Code: "42P01",
			Message: fmt.Sprintf("could not open relation with OID %d", oid)}
	}
	rel, ok := relationStorageForOID(cat, oid, ctx.CurrentDatabaseOid)
	if !ok {
		if rel, ok = seedRelationStorage(ctx, oid); !ok {
			// RELKIND_HAS_STORAGE fails for views, composite types,
			// partitioned tables and foreign tables.
			return NullDatum, &ExecError{Code: "42809",
				Message: fmt.Sprintf("relation \"%s\" does not have storage", prewarmRelName(cat, oid, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)))}
		}
	}
	rel.Fork = fork
	// smgrexists before RelationGetNumberOfBlocksInFork: NBlocks would
	// create a missing fork.
	if !ctx.Pool.Exists(rel) {
		return NullDatum, invalid(fmt.Sprintf("fork \"%s\" does not exist for this relation", forkName), "")
	}
	nb, err := ctx.Pool.NBlocks(rel)
	if err != nil {
		return NullDatum, err
	}
	nblocks := int64(nb)
	first, last := int64(0), nblocks-1
	if !firstArg.IsNull() {
		first = firstArg.Int
		if first < 0 || first >= nblocks {
			return NullDatum, invalid(fmt.Sprintf("starting block number must be between 0 and %d", nblocks-1), "")
		}
	}
	if !lastArg.IsNull() {
		last = lastArg.Int
		if last < 0 || last >= nblocks {
			return NullDatum, invalid(fmt.Sprintf("ending block number must be between 0 and %d", nblocks-1), "")
		}
	}
	var done int64
	for blk := first; blk <= last; blk++ {
		if mode == "buffer" || mode == "read" {
			// 'read' (smgrread into a private buffer) goes through the pool
			// too: goopg has no storage read that bypasses it, and the
			// block's contents are the same.
			s, err := ctx.Pool.Pin(storage.BufferTag{Rel: rel, Block: storage.BlockNumber(blk)})
			if err != nil {
				return NullDatum, err
			}
			ctx.Pool.Unpin(s)
		}
		done++
	}
	return Datum{Kind: KindInt, Int: done}, nil
}

func prewarmRelName(cat *catalog.InMemory, oid, dbOid uint32) string {
	if t, ok := cat.LookupTableByOID(oid, dbOid); ok {
		return t.Name
	}
	return fmt.Sprint(oid)
}
