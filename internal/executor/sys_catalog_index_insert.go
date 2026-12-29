package executor

// Runtime IndexTuple insertion into the PG18-canonical system btrees touched
// by user CREATE TABLE. M0106-0010 batched-36 loop 9 (a.k.a. batched-38).
//
// Background: M0106-0010 batched-36 loop 8 made `syncTableToCatalogHeap` /
// `syncIndexToCatalogHeap` emit PG18-canonical 34-column pg_class rows and
// 25-column pg_attribute rows, but only into the *heap* relations. PG18's
// `SearchSysCache2(RELNAMENSP)` (parse-analyze for `SELECT count(*) FROM
// public.bench_log`) probes `pg_class_relname_nsp_index` (OID 2663),
// `pg_class_oid_index` (OID 2662), and `pg_attribute_relid_attnum_index`
// (OID 2659) — and finds nothing, so `parse_analyze` raises 42P01 even
// though the heap rows are byte-correct.
//
// This file adds the three IndexTuple builders + a generic
// `insertCanonicalSysBtreeLeaf` helper that finds the sorted insert position
// on the leaf-root page (block 1), shifts line pointers, calls
// `PageInsertItemRawAt`, and emits a canonical `XLOG_BTREE_INSERT_LEAF` WAL
// record with the updated page as full-page image. The three wrappers
// `insertPgClassOidIndexEntry`, `insertPgClassRelnameNspIndexEntry`,
// `insertPgAttributeRelidAttnumIndexEntry` are called from
// `syncTableToCatalogHeap` / `syncIndexToCatalogHeap` after each heap row
// write, with the heap TID returned by `writeHeapRowCanonical`.
//
// The IndexTuple builders mirror `internal/initdb/btree_index_bootstrap.go`
// — duplicated here because executor cannot import initdb (initdb depends on
// executor). The duplication is intentional and minimal (3 builders, ~60
// lines).

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage"
)

// OIDs of the PG18-canonical system btrees touched on user CREATE TABLE.
const (
	pgClassOidIndexOID             uint32 = 2662
	pgClassRelnameNspIndexOID      uint32 = 2663
	pgAttributeRelidAttnumIndexOID uint32 = 2659
	pgAttributeRelidAttnamIndexOID uint32 = 2658 // M0149-0001g
	pgAttrdefAdrelidAdnumIndexOID  uint32 = 2656
	pgAttrdefOidIndexOID           uint32 = 2657
	pgIndexIndrelidIndexOID        uint32 = 2678
	pgIndexIndexrelidIndexOID      uint32 = 2679
)

// All bootstrap btrees write their root-leaf at block 1 (block 0 is the
// metapage). Runtime inserts append/sort-insert into the same leaf-root
// until a future split is needed; the in-flight CREATE TABLE entries do not
// cause the bootstrap-sized leaf-root to overflow.
const sysBtreeRootBlock storage.BlockNumber = 1

// IndexTuple data offset for the no-nulls / no-varlena case:
// MAXALIGN(sizeof(IndexTupleData)) == 8.
const sysIndexTupleHoff = 8

// indexSizeMask is the lower-13-bits mask of IndexTupleData.t_info used to
// recover the tuple size (mirrors INDEX_SIZE_MASK in PG's itup.h).
const sysIndexSizeMask uint16 = 0x1FFF

// buildIndexTupleOidKey builds a 16-byte IndexTuple keyed by a single
// uint32 OID column (e.g. pg_class_oid_index entries).
func buildIndexTupleOidKey(heapBlk uint32, heapOff uint16, oid uint32) []byte {
	const (
		hoff     = sysIndexTupleHoff
		dataSize = 4
		size     = 16 // MAXALIGN(hoff + dataSize)
	)
	out := make([]byte, size)
	le := binary.LittleEndian
	le.PutUint16(out[0:2], uint16(heapBlk>>16))
	le.PutUint16(out[2:4], uint16(heapBlk&0xFFFF))
	le.PutUint16(out[4:6], heapOff)
	le.PutUint16(out[6:8], uint16(size)&sysIndexSizeMask)
	le.PutUint32(out[hoff:hoff+dataSize], oid)
	return out
}

// buildIndexTupleNameOidKey builds an 80-byte IndexTuple keyed by a 64-byte
// NameData (NUL-padded) followed by a uint32 OID (e.g.
// pg_class_relname_nsp_index entries).
func buildIndexTupleNameOidKey(heapBlk uint32, heapOff uint16, name string, oid uint32) []byte {
	const (
		nameDataLen = 64
		hoff        = sysIndexTupleHoff
		size        = 80 // MAXALIGN(hoff + nameDataLen + 4)
	)
	out := make([]byte, size)
	le := binary.LittleEndian
	le.PutUint16(out[0:2], uint16(heapBlk>>16))
	le.PutUint16(out[2:4], uint16(heapBlk&0xFFFF))
	le.PutUint16(out[4:6], heapOff)
	le.PutUint16(out[6:8], uint16(size)&sysIndexSizeMask)
	n := len(name)
	if n > nameDataLen {
		n = nameDataLen
	}
	copy(out[hoff:hoff+n], name[:n])
	le.PutUint32(out[hoff+nameDataLen:hoff+nameDataLen+4], oid)
	return out
}

// buildIndexTupleOidInt2Key builds a 16-byte IndexTuple keyed by a uint32
// OID followed by an int16 attnum (e.g. pg_attribute_relid_attnum_index
// entries).
func buildIndexTupleOidInt2Key(heapBlk uint32, heapOff uint16, attrelid uint32, attnum int16) []byte {
	const (
		hoff = sysIndexTupleHoff
		size = 16 // MAXALIGN(hoff + 4 + 2) = MAXALIGN(14) = 16
	)
	out := make([]byte, size)
	le := binary.LittleEndian
	le.PutUint16(out[0:2], uint16(heapBlk>>16))
	le.PutUint16(out[2:4], uint16(heapBlk&0xFFFF))
	le.PutUint16(out[4:6], heapOff)
	le.PutUint16(out[6:8], uint16(size)&sysIndexSizeMask)
	le.PutUint32(out[hoff:hoff+4], attrelid)
	le.PutUint16(out[hoff+4:hoff+6], uint16(attnum))
	return out
}

// keyCompareFn compares two IndexTuple key payloads (i.e. the bytes
// starting at sysIndexTupleHoff). Returns <0 / 0 / >0 in standard cmp
// convention.
type keyCompareFn func(a, b []byte) int

// cmpKeyUint32 compares the first 4 bytes of each key as little-endian
// uint32 (e.g. pg_class_oid_index, pg_attribute_relid_attnum_index leading
// column).
func cmpKeyUint32(a, b []byte) int {
	av := binary.LittleEndian.Uint32(a[:4])
	bv := binary.LittleEndian.Uint32(b[:4])
	switch {
	case av < bv:
		return -1
	case av > bv:
		return 1
	default:
		return 0
	}
}

// cmpKeyOidInt2 compares (uint32, int16) prefix keys lexicographically
// (e.g. pg_attribute_relid_attnum_index: attrelid then attnum).
func cmpKeyOidInt2(a, b []byte) int {
	if c := cmpKeyUint32(a, b); c != 0 {
		return c
	}
	av := int16(binary.LittleEndian.Uint16(a[4:6]))
	bv := int16(binary.LittleEndian.Uint16(b[4:6]))
	switch {
	case av < bv:
		return -1
	case av > bv:
		return 1
	default:
		return 0
	}
}

// cmpKeyNameOid compares (NameData[64], uint32) prefix keys. The NameData
// is NUL-padded so a plain byte-compare matches PG's `name_cmp` semantics
// (memcmp with NUL padding).
func cmpKeyNameOid(a, b []byte) int {
	if c := bytes.Compare(a[:64], b[:64]); c != 0 {
		return c
	}
	return cmpKeyUint32(a[64:], b[64:])
}

// cmpKeyName compares single-NameData[64] keys (e.g. pg_namespace_nspname_index).
func cmpKeyName(a, b []byte) int {
	return bytes.Compare(a[:64], b[:64])
}

// buildIndexTupleNameKey builds a 72-byte IndexTuple keyed by a single
// 64-byte NameData (NUL-padded) — matches initdb's
// bootstrapPgNamespaceNspnameIndex tuples. B1.1.
func buildIndexTupleNameKey(heapBlk uint32, heapOff uint16, name string) []byte {
	const (
		nameDataLen = 64
		hoff        = sysIndexTupleHoff
		size        = 72 // MAXALIGN(hoff + nameDataLen)
	)
	out := make([]byte, size)
	le := binary.LittleEndian
	le.PutUint16(out[0:2], uint16(heapBlk>>16))
	le.PutUint16(out[2:4], uint16(heapBlk&0xFFFF))
	le.PutUint16(out[4:6], heapOff)
	le.PutUint16(out[6:8], uint16(size)&sysIndexSizeMask)
	n := len(name)
	if n > nameDataLen {
		n = nameDataLen
	}
	copy(out[hoff:hoff+n], name[:n])
	return out
}

// pg_namespace index OIDs (postgres/src/include/catalog/pg_namespace.h).
const (
	pgNamespaceNspnameIndexOID = 2684
	pgNamespaceOidIndexOID     = 2685
)

// pg_proc index OIDs (postgres/src/include/catalog/pg_proc.h). B2-prep.
const (
	pgProcOidIndexOID            = 2690
	pgProcPronameArgsNspIndexOID = 2691
)

// pg_rewrite index OIDs (postgres/src/include/catalog/pg_rewrite.h:56-57).
// M0131-S5. Note 2620 — named in three deferral-ledger rows as "the pg_rewrite
// index" — is actually pg_trigger (pg_trigger.h:34); the pg_rewrite pair is
// 2692/2693 on heap 2618.
const (
	pgRewriteOidIndexOID         uint32 = 2692
	pgRewriteRelRulenameIndexOID uint32 = 2693
)

// The (oid, NameData) key shape 2693 needs — the COLUMN-REVERSED sibling of
// buildIndexTupleNameOidKey — already exists as buildIndexTupleOidNameKey /
// cmpKeyOidName (sys_pg_enum.go, added for pg_enum_typid_label_index 3503).
// Both are byte-identical to initdb's pgBuildIndexTupleOidNameKey, which is
// what bootstrapPgRewriteRelRulenameIndex writes, so runtime entries sort
// correctly beside the bootstrap ones in the same leaf.

// insertPgRewriteRelRulenameIndexEntry inserts an entry into
// pg_rewrite_rel_rulename_index (2693, RewriteRelRulenameIndexId) for
// ((ev_class, rulename) → heap TID). This index is LOAD-BEARING for a real PG
// hosted on a goopg catalog: RelationBuildRuleLock
// (postgres/src/backend/utils/cache/relcache.c:785-806) scans pg_rewrite with
// indexOK=true — a hard constant, so systable_beginscan
// (access/index/genam.c:397-401) has no seq-scan fallback. An empty 2693 leaves
// rd_rules == NULL, the view keeps rd_tableam == NULL, and the planner raises
// 42809 at optimizer/util/plancat.c:139-147. M0131-S5.
func insertPgRewriteRelRulenameIndexEntry(ctx *Context, evClass uint32, ruleName string, tid storage.ItemPointer) error {
	tup := buildIndexTupleOidNameKey(uint32(tid.Block), tid.Offset, evClass, ruleName)
	return insertCanonicalSysBtreeLeaf(ctx, pgRewriteRelRulenameIndexOID, tup, cmpKeyOidName)
}

// insertPgRewriteOidIndexEntry inserts an entry into pg_rewrite_oid_index
// (2692, RewriteOidIndexId) for (rule oid → heap TID). Used by PG's RULEOID
// syscache and the dependency machinery (RemoveRewriteRuleById). M0131-S5.
func insertPgRewriteOidIndexEntry(ctx *Context, oid uint32, tid storage.ItemPointer) error {
	tup := buildIndexTupleOidKey(uint32(tid.Block), tid.Offset, oid)
	return insertCanonicalSysBtreeLeaf(ctx, pgRewriteOidIndexOID, tup, cmpKeyUint32)
}

// pg_type index OIDs (postgres/src/include/catalog/pg_type.h). B2.1a.
const (
	pgTypeOidIndexOID        = 2703
	pgTypeTypnameNspIndexOID = 2704
)

// insertPgTypeOidIndexEntry inserts an entry into pg_type_oid_index (2703)
// for (oid → heap TID). B2.1a: the bootstrap tree is a populated leaf-root
// (bootstrapPgTypeOidIndex) that splits/descends via the B2-prep machinery.
func insertPgTypeOidIndexEntry(ctx *Context, oid uint32, tid storage.ItemPointer) error {
	tup := buildIndexTupleOidKey(uint32(tid.Block), tid.Offset, oid)
	return insertCanonicalSysBtreeLeaf(ctx, pgTypeOidIndexOID, tup, cmpKeyUint32)
}

// insertPgTypeTypnameNspIndexEntry inserts an entry into
// pg_type_typname_nsp_index (2704) for ((typname, typnamespace) → heap TID).
// Same 80-byte name+oid key shape as pg_class_relname_nsp_index. The
// bootstrap file is an EMPTY metapage-only placeholder (makeBtreeRootPage,
// btm_root=P_NONE) — the first runtime insert lazily allocates the leaf-root
// (PG's _bt_getroot write-path analog, see insertCanonicalSysBtreeLeaf).
func insertPgTypeTypnameNspIndexEntry(ctx *Context, typname string, typnamespace uint32, tid storage.ItemPointer) error {
	tup := buildIndexTupleNameOidKey(uint32(tid.Block), tid.Offset, typname, typnamespace)
	return insertCanonicalSysBtreeLeaf(ctx, pgTypeTypnameNspIndexOID, tup, cmpKeyNameOid)
}

// sysIndexVarMask is INDEX_VAR_MASK (postgres/src/include/access/itup.h:74):
// set on every IndexTuple whose data contains a varlena attribute
// (pg_proc_proname_args_nsp_index carries proargtypes = oidvector).
const sysIndexVarMask uint16 = 0x4000

// buildIndexTupleProcNameArgsNsp builds the variable-length IndexTuple for
// pg_proc_proname_args_nsp_index (2691): NameData proname (64 B, NUL-padded),
// oidvector proargtypes (24+4n B, via pgProcOidVectorBytes — the same encoder
// the pg_proc heap row uses), oid pronamespace (4 B), MAXALIGN'd. Twin of
// initdb's pgBuildIndexTupleProcKey
// (pg_proc_proname_args_nsp_index_bootstrap.go) — the two must agree
// byte-for-byte because runtime entries land beside bootstrap entries.
func buildIndexTupleProcNameArgsNsp(heapBlk uint32, heapOff uint16, proname string, argTypeOIDs []uint32, pronamespace uint32) []byte {
	const (
		hoff        = sysIndexTupleHoff
		nameDataLen = 64
	)
	oidVec := pgProcOidVectorBytes(argTypeOIDs)
	rawSize := hoff + nameDataLen + len(oidVec) + 4
	aligned := (rawSize + 7) &^ 7
	out := make([]byte, aligned)
	le := binary.LittleEndian
	le.PutUint16(out[0:2], uint16(heapBlk>>16))
	le.PutUint16(out[2:4], uint16(heapBlk&0xFFFF))
	le.PutUint16(out[4:6], heapOff)
	le.PutUint16(out[6:8], (uint16(aligned)&sysIndexSizeMask)|sysIndexVarMask)
	n := len(proname)
	if n > nameDataLen {
		n = nameDataLen
	}
	copy(out[hoff:hoff+n], proname[:n])
	off := hoff + nameDataLen
	copy(out[off:off+len(oidVec)], oidVec)
	off += len(oidVec)
	le.PutUint32(out[off:off+4], pronamespace)
	return out
}

// cmpKeyProcNameArgsNsp compares (NameData[64], oidvector, oid) keys with
// PG's semantics: proname byte-compare (name_cmp), then oidvector by length
// then elementwise (btoidvectorcmp, postgres/src/backend/utils/adt/oid.c),
// then pronamespace. The oidvector's dim1 sits 16 bytes into its 24-byte
// array header; elements follow the header.
func cmpKeyProcNameArgsNsp(a, b []byte) int {
	const (
		nameDataLen = 64
		vecDimOff   = nameDataLen + 16
		vecElemsOff = nameDataLen + 24
	)
	if c := bytes.Compare(a[:nameDataLen], b[:nameDataLen]); c != 0 {
		return c
	}
	le := binary.LittleEndian
	la := le.Uint32(a[vecDimOff : vecDimOff+4])
	lb := le.Uint32(b[vecDimOff : vecDimOff+4])
	if la != lb {
		if la < lb {
			return -1
		}
		return 1
	}
	for k := uint32(0); k < la; k++ {
		ea := le.Uint32(a[vecElemsOff+4*k:])
		eb := le.Uint32(b[vecElemsOff+4*k:])
		if ea != eb {
			if ea < eb {
				return -1
			}
			return 1
		}
	}
	na := le.Uint32(a[vecElemsOff+4*la:])
	nb := le.Uint32(b[vecElemsOff+4*lb:])
	if na != nb {
		if na < nb {
			return -1
		}
		return 1
	}
	return 0
}

// insertPgProcOidIndexEntry inserts an entry into pg_proc_oid_index (2690)
// for (oid → heap TID). B2-prep: the bootstrap tree is multi-level (3397
// builtin rows), so this always rides the descent path.
func insertPgProcOidIndexEntry(ctx *Context, oid uint32, tid storage.ItemPointer) error {
	tup := buildIndexTupleOidKey(uint32(tid.Block), tid.Offset, oid)
	return insertCanonicalSysBtreeLeaf(ctx, pgProcOidIndexOID, tup, cmpKeyUint32)
}

// insertPgProcPronameArgsNspIndexEntry inserts an entry into
// pg_proc_proname_args_nsp_index (2691) for ((proname, proargtypes,
// pronamespace) → heap TID).
func insertPgProcPronameArgsNspIndexEntry(ctx *Context, proname string, argTypeOIDs []uint32, pronamespace uint32, tid storage.ItemPointer) error {
	tup := buildIndexTupleProcNameArgsNsp(uint32(tid.Block), tid.Offset, proname, argTypeOIDs, pronamespace)
	return insertCanonicalSysBtreeLeaf(ctx, pgProcPronameArgsNspIndexOID, tup, cmpKeyProcNameArgsNsp)
}

// insertPgNamespaceNspnameIndexEntry inserts an entry into
// pg_namespace_nspname_index (2684) for (nspname → heap TID). B1.1.
func insertPgNamespaceNspnameIndexEntry(ctx *Context, nspname string, tid storage.ItemPointer) error {
	tup := buildIndexTupleNameKey(uint32(tid.Block), tid.Offset, nspname)
	return insertCanonicalSysBtreeLeaf(ctx, pgNamespaceNspnameIndexOID, tup, cmpKeyName)
}

// insertPgNamespaceOidIndexEntry inserts an entry into
// pg_namespace_oid_index (2685) for (oid → heap TID). B1.1.
func insertPgNamespaceOidIndexEntry(ctx *Context, oid uint32, tid storage.ItemPointer) error {
	tup := buildIndexTupleOidKey(uint32(tid.Block), tid.Offset, oid)
	return insertCanonicalSysBtreeLeaf(ctx, pgNamespaceOidIndexOID, tup, cmpKeyUint32)
}

// insertPgIndexIndrelidIndexEntry inserts an entry into
// pg_index_indrelid_index (OID 2678, IndexIndrelidIndexId) for
// (indrelid → pg_index heap TID). NON-unique: one entry per index of the
// relation.
//
// This is the index PG's `RelationGetIndexList` (relcache.c) scans to learn
// which indexes a relation has; a pg_index heap row that is not present here
// is invisible to a PG 18.3 instance reading a goopg cluster, which then
// performs NO index maintenance for that index (its own INSERTs emit zero
// RM_BTREE records). AI-20260810-011258-003 blocker #8.
func insertPgIndexIndrelidIndexEntry(ctx *Context, indrelid uint32, tid storage.ItemPointer) error {
	tup := buildIndexTupleOidKey(uint32(tid.Block), tid.Offset, indrelid)
	return insertCanonicalSysBtreeLeaf(ctx, pgIndexIndrelidIndexOID, tup, cmpKeyUint32)
}

// insertPgIndexIndexrelidIndexEntry inserts an entry into
// pg_index_indexrelid_index (OID 2679, IndexRelidIndexId) for
// (indexrelid → pg_index heap TID). PG resolves every Form_pg_index through
// the INDEXRELID syscache, which falls back to a sysscan on THIS index; once
// 2678 makes an index discoverable, its 2679 entry must exist too or the
// relcache build FATALs with "cache lookup failed for index <oid>".
func insertPgIndexIndexrelidIndexEntry(ctx *Context, indexrelid uint32, tid storage.ItemPointer) error {
	tup := buildIndexTupleOidKey(uint32(tid.Block), tid.Offset, indexrelid)
	return insertCanonicalSysBtreeLeaf(ctx, pgIndexIndexrelidIndexOID, tup, cmpKeyUint32)
}

// insertCanonicalSysBtreeLeaf inserts indexTuple into the leaf-root page of
// the system btree at sysBtreeRootBlock. Existing entries are compared via
// cmp on the key bytes (offset sysIndexTupleHoff..) to find the sorted
// insert position.
//
// Pre-condition: the index file exists and has at least
// sysBtreeRootBlock+1 blocks (true for initdb-bootstrapped clusters; tests
// must pre-populate via the helpers in sys_catalog_index_insert_test.go).
func insertCanonicalSysBtreeLeaf(ctx *Context, indexOID uint32, indexTuple []byte, cmp keyCompareFn) error {
	// B0.3: route to the SAME database's index files as the catalog heap
	// write (tableCatalogHeapDBOid) — a distinct-dbOid database now has its
	// own bootstrapped catalog btrees (copyBootstrapCatalogImage), so its
	// entries land beside its heap rows instead of being skipped.
	return insertCanonicalSysBtreeLeafInDB(ctx, tableCatalogHeapDBOid(ctx), indexOID, indexTuple, cmp)
}

// sysBtreeWriters has a *sync.Mutex for each btree of a system catalog, by its file.
var sysBtreeWriters sync.Map

// lockSysBtreeForWrite lets one session at a time insert into the btree rel. A split
// reads pages, builds them anew and writes them back without the latch in between, so
// what another session inserted meanwhile would be lost (sys_catalog_btree_insert_split.go).
func lockSysBtreeForWrite(rel storage.RelFileNode) (unlock func()) {
	mu, _ := sysBtreeWriters.LoadOrStore(rel, new(sync.Mutex))
	mu.(*sync.Mutex).Lock()
	return mu.(*sync.Mutex).Unlock
}

// insertCanonicalSysBtreeLeafInDB is insertCanonicalSysBtreeLeaf with an
// explicit heap DBOid. A SHARED catalog index (pg_tablespace 2697/2698,
// pg_shdepend 1232/1233, …) passes dbOid=0 so the leaf lands in global/<idx>
// beside its shared heap, instead of the per-DB tableCatalogHeapDBOid. B4.1b.
func insertCanonicalSysBtreeLeafInDB(ctx *Context, dbOid, indexOID uint32, indexTuple []byte, cmp keyCompareFn) error {
	rel := storage.RelFileNode{
		DBOid:  dbOid,
		RelOid: catalogRelFileOID(ctx, dbOid, indexOID),
		Fork:   storage.MainFork,
	}
	// Skip when the index file has not been initialised (e.g. catalog
	// in-memory test fixture that did not run initdb). Production paths
	// always have block 1 populated; missing block 1 means the bootstrap
	// step never ran and there is nothing for us to update.
	if ctx.Pool == nil {
		return nil
	}
	nBlocks, err := ctx.Pool.NBlocks(rel)
	if err != nil {
		return fmt.Errorf("nblocks sys btree %d: %w", indexOID, err)
	}
	if nBlocks == 0 {
		// No file at all — bootstrap never ran (in-memory test fixture).
		return nil
	}
	unlock := lockSysBtreeForWrite(rel)
	defer unlock()
	if nBlocks, err = ctx.Pool.NBlocks(rel); err != nil {
		return fmt.Errorf("nblocks sys btree %d: %w", indexOID, err)
	}
	if nBlocks == sysBtreeRootBlock {
		// Metapage-only empty placeholder (initdb's makeBtreeRootPage,
		// btm_root=P_NONE — e.g. pg_type_typname_nsp_index 2704): lazily
		// allocate the leaf-root on first insert, mirroring PG's
		// _bt_getroot write path. B2.1a.
		if err := allocateEmptySysBtreeLeafRoot(ctx, indexOID, rel); err != nil {
			return fmt.Errorf("lazy root sys btree %d: %w", indexOID, err)
		}
	}

	// Read metapage to learn whether the index is a single leaf-root
	// (level==0, root at sysBtreeRootBlock) or a multi-level tree
	// (level>=1, must descend to the target leaf). M0106-0010 batched-41.
	rootBlk, level, err := readSysBtreeMeta(ctx, rel)
	if err != nil {
		return fmt.Errorf("read meta sys btree %d: %w", indexOID, err)
	}

	// A PG-built index stores name keys as cstrings (name_ops opckeytype):
	// write the new tuple in that layout and compare through NameData.
	// M0149-0016e. pg_proc_proname_args_nsp_index included: it was held out
	// while CREATE OR REPLACE FUNCTION on a node promoted from a PG primary
	// added a second pg_proc row for a PG-created function; routine
	// signatures now key builtin type aliases alike, so the replace finds
	// it (M0149-0015f, AI-20261209-094030-005).
	var conv sysKeyConv
	lay, ok := sysBtreeAttrLayouts(indexOID)
	if ok && layoutHasName(lay) {
		// An error must not read as "goopg's layout": the tuple would go into
		// PostgreSQL's index in the wrong form.
		cstr, err := sysBtreeUsesCstringKeys(ctx, rel, lay, rootBlk, level)
		if err != nil {
			return fmt.Errorf("key layout of sys btree %d: %w", indexOID, err)
		}
		if cstr {
			if cs, ok := nameDataTupleToCstring(lay, indexTuple); ok {
				indexTuple = cs
				conv = cstringKeyConv(lay)
			}
		}
	}

	if level == 0 {
		// Single leaf-root path: keep the lightweight in-place insert +
		// `splitLeafRootAndInsert` fallback that batched-39 introduced.
		if conv != nil {
			cmp = wrapCstringCmp(cmp, conv, len(lay))
		}
		return insertIntoSingleLeafRoot(ctx, indexOID, rel, indexTuple, cmp)
	}

	// Multi-level path: descend to the target leaf and insert, splitting
	// the leaf (and its ancestors) in place when it is full, as _bt_split /
	// _bt_insert_parent do (sys_catalog_btree_insert_split.go). The former
	// whole-index rebuild made every insert into a full leaf rewrite the
	// entire index (M-NIGHTLY-catalog-btree-split).
	if err := insertSysBtreeMultiLevel(ctx, indexOID, rel, rootBlk, level, indexTuple, cmp, conv); err != nil {
		return fmt.Errorf("insert sys btree %d: %w", indexOID, err)
	}
	return nil
}

// allocateEmptySysBtreeLeafRoot extends a metapage-only empty btree with an
// empty BTP_LEAF|BTP_ROOT page at block 1 and points the metapage at it
// (btm_root=1, btm_level=0). Only called when NBlocks==1; if the metapage
// already names a root the file is inconsistent and the insert is aborted.
func allocateEmptySysBtreeLeafRoot(ctx *Context, indexOID uint32, rel storage.RelFileNode) error {
	metaSlot, err := ctx.Pool.Pin(storage.BufferTag{Rel: rel, Block: 0})
	if err != nil {
		return fmt.Errorf("pin metapage: %w", err)
	}
	metaSlot.Lock()
	le := binary.LittleEndian
	base := storage.SizeOfPageHeaderData
	if rootBlk := le.Uint32(metaSlot.Page()[base+8 : base+12]); rootBlk != 0 {
		metaSlot.Unlock()
		ctx.Pool.Unpin(metaSlot)
		return fmt.Errorf("metapage names root %d but relation has no block %d", rootBlk, rootBlk)
	}
	leafSlot, leafBlk, err := ctx.Pool.PinNew(rel)
	if err != nil {
		metaSlot.Unlock()
		ctx.Pool.Unpin(metaSlot)
		return fmt.Errorf("extend leaf-root: %w", err)
	}
	if leafBlk != sysBtreeRootBlock {
		ctx.Pool.Unpin(leafSlot)
		metaSlot.Unlock()
		ctx.Pool.Unpin(metaSlot)
		return fmt.Errorf("extend produced block %d, want %d", leafBlk, sysBtreeRootBlock)
	}
	leafSlot.Lock()
	emptyLeaf, err := buildSysBtreeLeafPage(nil, nil, pNoneBlock, pNoneBlock, true)
	if err != nil {
		leafSlot.Unlock()
		ctx.Pool.Unpin(leafSlot)
		metaSlot.Unlock()
		ctx.Pool.Unpin(metaSlot)
		return fmt.Errorf("build empty leaf-root: %w", err)
	}
	copy(leafSlot.Page(), emptyLeaf)
	ctx.Pool.MarkDirtyForceFPI(leafSlot)
	leafSlot.Unlock()
	ctx.Pool.Unpin(leafSlot)

	if err := writeSysBtreeMetapageInPlace(metaSlot.Page(), uint32(sysBtreeRootBlock), 0); err != nil {
		metaSlot.Unlock()
		ctx.Pool.Unpin(metaSlot)
		return fmt.Errorf("write metapage: %w", err)
	}
	ctx.Pool.MarkDirtyForceFPI(metaSlot)
	metaSlot.Unlock()
	ctx.Pool.Unpin(metaSlot)
	_ = indexOID
	return nil
}

// insertIntoSingleLeafRoot handles the single-leaf-root case (btm_level==0,
// root at sysBtreeRootBlock=1): in-place sorted insert, with
// `splitLeafRootAndInsert` (sys_catalog_btree_split.go) as the overflow
// fallback. This is the unchanged batched-39 path, factored out so the
// multi-level dispatch in `insertCanonicalSysBtreeLeaf` reads cleanly.
func insertIntoSingleLeafRoot(ctx *Context, indexOID uint32, rel storage.RelFileNode, indexTuple []byte, cmp keyCompareFn) error {
	slot, err := ctx.Pool.Pin(storage.BufferTag{Rel: rel, Block: sysBtreeRootBlock})
	if err != nil {
		return fmt.Errorf("pin sys btree %d block %d: %w", indexOID, sysBtreeRootBlock, err)
	}
	slot.Lock()
	page := slot.Page()

	count, err := storage.PageLinePointerCount(page)
	if err != nil {
		slot.Unlock()
		ctx.Pool.Unpin(slot)
		return fmt.Errorf("line pointer count sys btree %d: %w", indexOID, err)
	}
	insertSlot := uint16(count + 1)
	for i := 1; i <= count; i++ {
		raw, err := storage.PageGetItemRawAllowDeadNoCopy(page, uint16(i))
		if err != nil {
			slot.Unlock()
			ctx.Pool.Unpin(slot)
			return fmt.Errorf("read existing item sys btree %d slot %d: %w", indexOID, i, err)
		}
		if len(raw) <= sysIndexTupleHoff {
			continue
		}
		if cmpSysBtreeLeaf(indexTuple, raw, cmp) < 0 {
			insertSlot = uint16(i)
			break
		}
	}

	if err := insertSysTupleAt(page, 1, insertSlot, indexTuple, cmp); err != nil {
		if errors.Is(err, storage.ErrNoSpaceInPage) {
			// Bootstrap leaf-root is packed near full (notably 2663). Split
			// the leaf-root into two leaves + a new internal root in place.
			// `splitLeafRootAndInsert` keeps slot pinned+locked on entry.
			if splitErr := splitLeafRootAndInsert(ctx, indexOID, rel, slot, indexTuple, cmp); splitErr != nil {
				slot.Unlock()
				ctx.Pool.Unpin(slot)
				if meta, ok := keyMetaForSysBtree(indexOID); ok && errors.Is(splitErr, errPGBuiltLeaf) {
					return splitSysBtreeLeafAndInsert(ctx, rel, uint32(sysBtreeRootBlock), nil, 0, indexTuple, cmp, meta.nkeyatts)
				}
				return fmt.Errorf("split sys btree %d: %w", indexOID, splitErr)
			}
			slot.Unlock()
			ctx.Pool.Unpin(slot)
			return nil
		}
		slot.Unlock()
		ctx.Pool.Unpin(slot)
		return fmt.Errorf("insert sys btree %d slot %d: %w", indexOID, insertSlot, err)
	}

	ctx.Pool.MarkDirtyForceFPI(slot)

	slot.Unlock()
	ctx.Pool.Unpin(slot)
	return nil
}

// insertPgClassOidIndexEntry inserts an entry into pg_class_oid_index (OID
// 2662) for (oid → heap TID).
func insertPgClassOidIndexEntry(ctx *Context, oid uint32, tid storage.ItemPointer) error {
	tup := buildIndexTupleOidKey(uint32(tid.Block), tid.Offset, oid)
	return insertCanonicalSysBtreeLeaf(ctx, pgClassOidIndexOID, tup, cmpKeyUint32)
}

// insertPgClassRelnameNspIndexEntry inserts an entry into
// pg_class_relname_nsp_index (OID 2663) for ((relname, relnamespace) → heap TID).
func insertPgClassRelnameNspIndexEntry(ctx *Context, relname string, relnamespace uint32, tid storage.ItemPointer) error {
	tup := buildIndexTupleNameOidKey(uint32(tid.Block), tid.Offset, relname, relnamespace)
	return insertCanonicalSysBtreeLeaf(ctx, pgClassRelnameNspIndexOID, tup, cmpKeyNameOid)
}

// insertPgAttributeRelidAttnumIndexEntry inserts an entry into
// pg_attribute_relid_attnum_index (OID 2659) for ((attrelid, attnum) → heap TID).
func insertPgAttributeRelidAttnumIndexEntry(ctx *Context, attrelid uint32, attnum int16, tid storage.ItemPointer) error {
	tup := buildIndexTupleOidInt2Key(uint32(tid.Block), tid.Offset, attrelid, attnum)
	return insertCanonicalSysBtreeLeaf(ctx, pgAttributeRelidAttnumIndexOID, tup, cmpKeyOidInt2)
}

// insertPgAttributeRelidAttnamIndexEntry inserts an entry into
// pg_attribute_relid_attnam_index (OID 2658, AttributeRelidNameIndexId) for
// ((attrelid, attname) → heap TID). M0149-0001g: goopg never maintained this
// index, so once a PG 18.3 node trusted it (relhasindex, the ATTNAME syscache)
// every goopg-created column was invisible to lookups by name.
func insertPgAttributeRelidAttnamIndexEntry(ctx *Context, attrelid uint32, attname string, tid storage.ItemPointer) error {
	tup := buildIndexTupleOidNameKey(uint32(tid.Block), tid.Offset, attrelid, attname)
	return insertCanonicalSysBtreeLeaf(ctx, pgAttributeRelidAttnamIndexOID, tup, cmpKeyOidName)
}

// insertPgAttributeIndexEntries maintains both pg_attribute indexes for one
// new row, as CatalogTupleInsert does in PG — by attnum (2659) and by attname
// (2658). Every pg_attribute heap writer goes through it so the two cannot
// diverge again.
func insertPgAttributeIndexEntries(ctx *Context, attrelid uint32, attnum int16, attname string, tid storage.ItemPointer) error {
	if err := insertPgAttributeRelidAttnumIndexEntry(ctx, attrelid, attnum, tid); err != nil {
		return err
	}
	if err := insertPgAttributeRelidAttnamIndexEntry(ctx, attrelid, attname, tid); err != nil {
		return fmt.Errorf("pg_attribute_relid_attnam_index: %w", err)
	}
	return nil
}

// insertPgAttrdefAdrelidAdnumIndexEntry inserts an entry into
// pg_attrdef_adrelid_adnum_index (OID 2656, AttrDefaultIndexId) for
// ((adrelid, adnum) → heap TID). PG's AttrDefaultFetch (relcache.c) reads
// every column default through THIS index, never by seq-scan, so a
// pg_attrdef heap row that is not indexed is invisible to a PG standby even
// though the heap insert replayed byte-correctly. Key shape is identical to
// pg_attribute_relid_attnum_index (oid, int2). AI-20260810-011258-003.
func insertPgAttrdefAdrelidAdnumIndexEntry(ctx *Context, adrelid uint32, adnum int16, tid storage.ItemPointer) error {
	tup := buildIndexTupleOidInt2Key(uint32(tid.Block), tid.Offset, adrelid, adnum)
	return insertCanonicalSysBtreeLeaf(ctx, pgAttrdefAdrelidAdnumIndexOID, tup, cmpKeyOidInt2)
}

// insertPgAttrdefOidIndexEntry inserts an entry into pg_attrdef_oid_index
// (OID 2657, AttrDefaultOidIndexId) for (oid → heap TID). Used by PG's
// GetAttrDefaultColumnAddress / RemoveAttrDefaultById dependency paths.
func insertPgAttrdefOidIndexEntry(ctx *Context, oid uint32, tid storage.ItemPointer) error {
	tup := buildIndexTupleOidKey(uint32(tid.Block), tid.Offset, oid)
	return insertCanonicalSysBtreeLeaf(ctx, pgAttrdefOidIndexOID, tup, cmpKeyUint32)
}

// catalogRelFileOID is the file a catalog relation's pages live in, in the
// catalog heap database dbOid (0 = shared): its own OID unless REINDEX gave
// it a new relfilenode (catalog.InMemory.CatalogRelFileNode). M0095-0004n2e1.
func catalogRelFileOID(ctx *Context, dbOid, relOID uint32) uint32 {
	if im, ok := ctx.Catalog.(*catalog.InMemory); ok {
		return im.CatalogRelFileNode(dbOid, relOID)
	}
	return relOID
}
