// Package btree implements goopg's v0 B-tree index access method.
//
// Scope and growth path are documented in docs/design/0009-btree.md.
// v0 supports single-column int4 keys, descend/insert/search/range-scan,
// recursive splits up to a new root. WAL records for inserts/splits and
// page deletion (VACUUM merge) are deferred — see the doc for the bridge.
package nbtree

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/big"
	"sort"
	"sync"
	"sync/atomic"

	"github.com/goopg/goopg/internal/storage"
)

// SizeOfBTPageOpaque is the on-disk size of the per-page B-tree opaque area.
// Since M0130-S11.2b it is upstream's MAXALIGN(sizeof(BTPageOpaqueData)) — the
// exact 16 bytes `_bt_checkpage` demands — and the layout is pgformat.go's
// (btpo_prev, btpo_next, btpo_level, btpo_flags, btpo_cycleid). It is retained
// as an alias rather than deleted because out-of-package callers size the
// per-page payload budget from it.
//
// It used to be 272: goopg carried the page's high key INSIDE the opaque as a
// length-prefixed byte string (v3 grew the area to 48 bytes for NUMERIC keys,
// v4 to 272 for text/varchar keys). The high key now lives where upstream puts
// it — a normal item at P_HIKEY, offset 1 — so nothing but the five upstream
// fields remains in the special area. See pgpage.go and
// docs/design/0130-0011-nbtree-pg-on-disk-format.md.
const SizeOfBTPageOpaque = SizeOfBTPageOpaquePG

// (MaxHighKeyLen — goopg's 256-byte separator ceiling — was deleted by
// M0130-S11.4 slice 3b-3d. It was never upstream's rule: nbtree bounds an ITEM,
// not a high key, at a third of a page (BTMaxItemSize, _bt_check_third_page),
// and lets the separator be whatever suffix truncation leaves. CheckPGBTThirdPage
// is now that gate, run where upstream runs it — the leaf insert path and both
// bulk-loader levels.)

// btSpecialOffset is where the opaque area starts on every B-tree page.
const btSpecialOffset = pgSpecialOffset

// PageFlag values for btpo_flags — goopg's IN-MEMORY flag set, which is not
// the on-disk one. readOpaque/writeOpaque translate between these and the
// upstream BTP_* bits in pgformat.go (pgFlags/legacyFlags); only BTLeaf,
// BTRoot, BTDeleted and BTHasGarbage happen to share upstream's numbering.
//
// There is deliberately no BTHasHighKey bit. Upstream has none either: 0x0008
// is BTP_META, and P_FIRSTDATAKEY derives high-key presence from P_RIGHTMOST
// (the sibling link) alone. HasHighKey() is therefore computed, not stored.
const (
	BTLeaf    uint16 = 0x0001
	BTRoot    uint16 = 0x0002
	BTDeleted uint16 = 0x0004
	// BTIncompleteSplit (M0055-0004 Phase C) marks a page as the
	// LEFT half of a freshly-completed split whose parent
	// downlink has not yet been inserted. Writers descending to
	// such a page MUST run `(*BTree).finishSplit` before
	// inserting further. Cleared by finishSplit after the parent
	// downlink lands.
	BTIncompleteSplit uint16 = 0x0010
	// BTHalfDead (M0055-0005-followup-two-phase-del) marks a
	// page as the target of a two-phase deletion whose Phase 1
	// (mark + WAL) has completed but whose Phase 2 (unlink +
	// recycle) has not. Vacuum and writer paths that encounter
	// a half-dead page MUST run `(*BTree).completeDeletion` to
	// finish Phase 2 before treating the page as live or
	// recycled. Crash-replay restores the half-dead state from
	// the Phase 1 WAL record.
	BTHalfDead uint16 = 0x0020
	// BTHasGarbage (C3, PG BTP_HAS_GARBAGE) hints that the page carries at
	// least one ItemIDDead line pointer set by the on-access kill pass.
	// Purely advisory: stale-set is harmless (the purge scan finds no Dead
	// items and clears it); cleared by the pre-split purge and by VACUUM.
	BTHasGarbage uint16 = 0x0040
)

// MetaBlock is always block 0 — the metapage. RootStart is the first
// block holding actual key data; on a freshly created tree it is also
// block 1 (root + leaf).
const (
	MetaBlock storage.BlockNumber = 0
	rootStart storage.BlockNumber = 1

	// BTreeMagic and BTreeVersion expose the on-disk metapage magic and
	// version for out-of-package readers that validate a metapage without
	// opening the tree — notably the amcheck verify engine
	// (internal/amcheck). They are upstream's BTREE_MAGIC / BTREE_VERSION,
	// declared once in pgformat.go.
	//
	// BTreeVersion must STAY 4: a real PG rejects anything else in
	// _bt_getmeta. It is therefore not available as a break marker for
	// goopg's own format changes — M0130-S11.2b moved the high key onto the
	// page and M0130-S11.3 flipped the metapage to BTMetaPageData, neither
	// with a version bump, so an index written before those commits is
	// unreadable and must be REINDEXed. (Historically the value did double
	// duty: v3 = variable-length HighKey in a 48-byte opaque, v4 = 256-byte
	// HighKey field in a 272-byte opaque.)
	BTreeMagic   = BTreeMagicPG
	BTreeVersion = BTreeVersionPG
)

// The metapage payload type is PGBTMetaPage (pgformat.go) — upstream's
// 48-byte BTMetaPageData, written by WritePGMetaPage at PageGetContents of a
// PG-shaped block 0. goopg's private 24-byte `BTreeMeta` payload on a page
// with a zero-length special area was retired by M0130-S11.3; it was the
// reason a real PG's _bt_checkpage failed on the very first page it read
// ("contains corrupted page at block 0").

// BTPageOpaque is the engine's typed view over the special area at the end of
// each B-tree page. It is NOT the on-disk struct: since M0130-S11.2b the bytes
// are upstream's BTPageOpaqueData (pgformat.go) and readOpaque/writeOpaque
// translate. Two things stay in goopg spelling in memory, because converting
// them is orthogonal to on-disk fidelity and touching all ~65 sites in the same
// commit would multiply the flip's blast radius (deferral ledger, S11.2b):
//
//   - "no sibling" is storage.InvalidBlockNumber here and P_NONE (0) on disk;
//   - Flags carries the legacy BT* bits, translated to/from BTP_* on the way
//     in and out.
//
// The high key is gone from this struct entirely — it is an item at P_HIKEY on
// the page, reached through PGHighKeyRaw/pgSetHighKeyRaw.
type BTPageOpaque struct {
	Prev  storage.BlockNumber
	Next  storage.BlockNumber
	Level uint32
	Flags uint16
}

// IsLeaf reports whether the page carries leaf items.
func (o BTPageOpaque) IsLeaf() bool { return o.Flags&BTLeaf != 0 }

// HasIncompleteSplit reports whether this page is the left half
// of a split that has not yet propagated its parent downlink.
// (M0055-0004 Phase C.)
func (o BTPageOpaque) HasIncompleteSplit() bool { return o.Flags&BTIncompleteSplit != 0 }

// IsHalfDead reports whether this page is mid-deletion — Phase 1
// has marked it but Phase 2 has not unlinked it yet.
// (M0055-0005-followup-two-phase-del.)
func (o BTPageOpaque) IsHalfDead() bool { return o.Flags&BTHalfDead != 0 }

// IsRoot reports whether the page is the current root.
func (o BTPageOpaque) IsRoot() bool { return o.Flags&BTRoot != 0 }

// IsDeleted reports whether this page has been fully deleted (unlinked from
// the tree, awaiting recycle). Deleted pages carry no items and may type-pun
// fields such as the level, so structural validators must exempt them.
func (o BTPageOpaque) IsDeleted() bool { return o.Flags&BTDeleted != 0 }

// isUnlinked reports a page whose deletion finished: unlinkEmptyLeaf removed
// its downlink, handed its key range to its right sibling, and rewrote it as a
// BTDeletedPageData tombstone (ReplayUnlinkTargetPage: BTP_DELETED without
// BTP_HALF_DEAD). No descent takes latches hand over hand, so a reader or
// writer that picked the block before the unlink still lands on it, and must
// step right as _bt_moveright does for P_IGNORE (nbtsearch.c): reading it as
// an ordinary page parses the safexid bytes as line pointers. goopg's phase-1
// marking (BTDeleted|BTHalfDead, parent untouched) is NOT this: that page
// still owns its range, and unlinkEmptyLeaf reverts the mark when an insert
// repopulates it, so writers keep inserting into it (M-NIGHTLY
// AI-20261020-013101-001).
func (o BTPageOpaque) isUnlinked() bool { return o.IsDeleted() && !o.IsHalfDead() }

// errFellOffEnd is _bt_moveright's "fell off the end of index" (nbtsearch.c):
// a deleted page with no right sibling, which the deletion rules never leave.
var errFellOffEnd = errors.New("btree: fell off the end of index at a deleted page")

// HasHighKey reports whether this page advertises a high-key boundary. It is
// upstream's !P_RIGHTMOST, not a stored bit: a page has a high key exactly
// when it has a right sibling. Pages without one are rightmost on their level
// (or freshly created) and cover all remaining keys.
func (o BTPageOpaque) HasHighKey() bool { return o.Next != storage.InvalidBlockNumber }

// HasGarbage reports the BTHasGarbage hint (C3: at least one ItemIDDead
// line pointer may be present).
func (o BTPageOpaque) HasGarbage() bool { return o.Flags&BTHasGarbage != 0 }

// ParseOpaque exposes the page-bytes → BTPageOpaque decode for out-of-package
// readers (notably the amcheck verify engine, internal/amcheck) so they share
// this package's single definition of the opaque layout rather than
// re-implementing it — the opaque format has changed across versions (v3 grew
// it for variable-length HighKeys, v4 widened that field), and a duplicated
// decoder would silently drift on the next bump.
func ParseOpaque(p storage.Page) BTPageOpaque { return readOpaque(p) }

// readOpaque returns the parsed opaque from page bytes, translating the
// on-disk upstream form (16-byte BTPageOpaqueData, P_NONE siblings, BTP_* flag
// bits) into the engine's in-memory spelling. See BTPageOpaque.
func readOpaque(p storage.Page) BTPageOpaque {
	pg := ReadPGOpaque(p)
	return BTPageOpaque{
		Prev:  legacySibling(pg.Prev),
		Next:  legacySibling(pg.Next),
		Level: pg.Level,
		Flags: legacyFlags(pg.Flags),
	}
}

// writeOpaque persists the opaque into page bytes in the upstream on-disk
// form. btpo_cycleid is written as 0: goopg has no vacuum cycle ID (upstream
// uses it only to detect a concurrent split during a vacuum scan), and 0 is
// upstream's own "not in a cycle" value.
func writeOpaque(p storage.Page, o BTPageOpaque) {
	WritePGOpaque(p, PGBTPageOpaque{
		Prev:  pgSibling(o.Prev),
		Next:  pgSibling(o.Next),
		Level: o.Level,
		Flags: pgFlags(o.Flags),
	})
}

// pageHighKey returns the page's separator key, or ok=false when the page is
// rightmost. The high key is stored as an ordinary item at P_HIKEY whose key
// bytes are the separator; its pointer half is unused (S11.4 turns it into a
// real pivot tuple whose t_tid carries the downlink).
func (f indexFormat) pageHighKey(p storage.Page) (key []byte, ok bool, err error) {
	raw, ok, err := pgHighKeyRawNoCopy(p)
	if err != nil || !ok {
		return nil, false, err
	}
	it, perr := f.parse(raw)
	if perr != nil {
		maybeDumpPageOnParseErr(p, "pageHighKey: parseItem")
		return nil, false, perr
	}
	return it.key, true, nil
}

// pageHighKeyNoCopy is pageHighKey without the copy: the key ALIASES the
// page, so it is valid only while the caller holds p pinned and unmodified.
// The move-right tests below compare it and drop it; copying it twice there
// (the raw item, then the key) was two allocations per tree level on every
// descent — every probe of a nested-loop index join (M0122-0012 slice 54).
func (f indexFormat) pageHighKeyNoCopy(p storage.Page) (key []byte, ok bool, err error) {
	raw, ok, err := pgHighKeyRawNoCopy(p)
	if err != nil || !ok {
		return nil, false, err
	}
	it, perr := f.parseNoCopy(raw)
	if perr != nil {
		maybeDumpPageOnParseErr(p, "pageHighKey: parseItem")
		return nil, false, perr
	}
	return it.key, true, nil
}

// PageHighKey exposes pageHighKey to out-of-package structural validators
// (internal/amcheck), for the same single-decoder reason as ParseOpaque and
// PageItemKeys: the high key's on-page representation is a format detail that
// has already moved once (opaque field -> P_HIKEY item) and a second decoder
// would silently drift on the next move.
// Since 3b-2c-ii-B2-b the caller says which format the page is in (the zero
// IndexFormat is the blob format, which is what every index resolves to until
// the writers flip); see IndexFormat in pgitemcodec.go.
func (fm IndexFormat) PageHighKey(p storage.Page) (key []byte, ok bool, err error) {
	return fm.f.pageHighKey(p)
}

// highKeyItem builds the P_HIKEY item that carries `key` as the page's
// separator. Since M0130-S11.4 slice 3a it is a real nbtree PIVOT tuple
// (`_bt_truncate`'s output), not a plain item — see PGBTPivotRaw.
func highKeyItem(key []byte) item {
	return item{key: append([]byte(nil), key...), pivot: true}
}

// keyExceedsHighKey reports whether `key` is strictly greater than the page's
// high key — i.e., the search has overshot this page and must follow btpo_next
// under right-link recovery. A rightmost page (or an unreadable high key, which
// the structural validators report separately) never overshoots.
func keyExceedsHighKey(f indexFormat, p storage.Page, key []byte) bool {
	hk, ok, err := f.pageHighKeyNoCopy(p)
	if err != nil || !ok {
		return false
	}
	return f.compare(key, hk) > 0
}

// keyAtOrPastHighKey is keyExceedsHighKey for an EXCLUSIVE lower bound
// (_bt_moveright with nextkey, nbtsearch.c): every entry of the page orders at
// or below its high key, so when the high key is itself at or below the bound
// — with a bound naming a key prefix read as plus infinity beyond it, the
// compareHigh rule — no entry of the page can be past the bound, and the scan
// belongs on a page further right.
func keyAtOrPastHighKey(f indexFormat, p storage.Page, key []byte) bool {
	hk, ok, err := f.pageHighKeyNoCopy(p)
	if err != nil || !ok {
		return false
	}
	return f.compareHigh(hk, key) <= 0
}

// lowerBoundPastPage is the scan's "this leaf holds nothing at or past lo"
// test: keyExceedsHighKey for an inclusive bound, keyAtOrPastHighKey for an
// exclusive one (M0122-0012 slice 41).
func lowerBoundPastPage(f indexFormat, p storage.Page, lo []byte, loExclusive bool) bool {
	if len(lo) == 0 && !loExclusive {
		// Minus infinity is past no page (keyExceedsHighKey's compare would
		// say so after building an error; see findChildBlockDirect).
		return false
	}
	if loExclusive {
		return keyAtOrPastHighKey(f, p, lo)
	}
	return keyExceedsHighKey(f, p, lo)
}

// itemOvershootsHighKey reports whether a new item keyed `key` belongs
// strictly to the right of the page described by `op` rather than on it —
// the Lehman-Yao "move right" test applied to a structural INSERT rather
// than a search descent. It differs from keyExceedsHighKey in the
// boundary case: a search key equal to HighKey may legitimately stay on
// this page (HighKey is inclusive for routing), but a stored ITEM equal
// to HighKey is only valid on a leaf (leaf: key<=HighKey); on an internal
// page it must move right (internal: key<HighKey), matching amcheck's
// stored-item invariant in VerifyBtreeItemOrder (verify_nbtree.go) —
// HighKey is itself the separator that was pushed up when this page last
// split, so a downlink equal to it belongs to the right sibling.
func itemOvershootsHighKey(f indexFormat, p storage.Page, op BTPageOpaque, key []byte) bool {
	hk, ok, err := f.pageHighKeyNoCopy(p)
	if err != nil || !ok {
		return false
	}
	res := f.compare(key, hk)
	if op.IsLeaf() {
		return res > 0
	}
	return res >= 0
}

// initPage prepares a freshly extended block as a B-tree page with the given
// opaque content. The page starts empty (no items) — including no high key,
// so `o` must describe a rightmost page unless the caller installs one (via
// pgSetHighKeyRaw) before any data item is added: the data-slot wrappers read
// the rightmost bit back off the page, so a non-rightmost page with no P_HIKEY
// item mis-numbers every subsequent access.
func initPage(p storage.Page, o BTPageOpaque) {
	if err := InitPGBTPage(p); err != nil {
		panic(err)
	}
	writeOpaque(p, o)
}

// item is one B-tree item: a key plus the heap or child pointer.
//
// On internal pages the pointer's Block is the child page; on leaf
// pages the pointer is the heap row (block, line-pointer-slot).
type item struct {
	ptr storage.ItemPointer
	key []byte
	// pivot marks the item as an nbtree PIVOT tuple — every internal-page
	// downlink and every P_HIKEY separator (M0130-S11.4 slice 3a). It is an
	// IN-MEMORY flag only: on disk the fact lives in INDEX_ALT_TID_MASK plus
	// t_tid's offset half (BTreeTupleIsPivot), and parseItemBody reads it back
	// off the tuple. It exists because several paths parse an item and
	// re-marshal it (the vacuum/LP_DEAD page rewrites, split redistribution);
	// without carrying the flag through, a round trip would silently demote a
	// pivot to a plain tuple and hand a real PG nbtree status bits as a heap
	// TID.
	pivot bool
}

// MaxItemsPerPage is the goopg analogue of upstream's MaxIndexTuplesPerPage
// (postgres/src/include/access/itup.h): an upper bound on how many line-pointer
// items can physically fit on one B-tree page. amcheck's page-structural check
// (amcheck.VerifyBtreePage) flags any page whose line-pointer count exceeds this
// bound, mirroring palloc_btree_page's `maxoffset > MaxIndexTuplesPerPage` test
// (postgres/contrib/amcheck/verify_nbtree.c:3397).
//
// The divisor is the minimum per-item footprint: a 4-byte line pointer (the
// itemIDSize that pageHasSpaceFor reserves) plus the smallest possible item
// body. The smallest body is a bare IndexTupleData header with a zero-length
// key — an internal page's negative-infinity downlink, 8 bytes, which is
// already MAXALIGNed. Upstream's divisor is MAXALIGN(sizeof(IndexTupleData)+1)
// = 16 because it assumes at least one key byte; goopg keeps 8, which makes
// this bound LOOSER than upstream's and therefore still free of the false
// positives that would turn a legal zero-key page into a corruption report.
// Like upstream the bound is deliberately conservative: it ignores the per-page
// special (opaque) area, so the true maximum is a little lower — that headroom is
// exactly what keeps the corruption check free of false positives.
const MaxItemsPerPage = (storage.BlockSize - storage.SizeOfPageHeaderData) / (4 + SizeOfIndexTupleData)

// marshal encodes the item as an upstream `IndexTupleData`
// (postgres/src/include/access/itup.h), which since M0130-S11.4 slice 2 is
// goopg's ONLY on-page index-tuple representation:
//
//	[0:6]  t_tid   — ItemPointerData: the heap TID on a leaf page, the child
//	                 block number on an internal page (upstream's
//	                 BTreeTupleSetDownLink, which writes exactly this field).
//	[6:8]  t_info  — flags | size. Size is the WHOLE tuple length, which is how
//	                 a reader recovers the key length; goopg keys carry no NULLs
//	                 and no varlena header of their own, so INDEX_NULL_MASK /
//	                 INDEX_VAR_MASK / INDEX_ALT_TID_MASK are all clear.
//	[8:]   key     — the opaque order-preserving key encoding.
//
// The key bytes are still ONE opaque blob rather than per-attribute PG binary
// datums: slice 3 replaces them (and with them `CompareKeys`) with a real
// index tuple descriptor. Until then a real PG can walk goopg's line pointers,
// sizes, downlinks and heap TIDs — everything `_bt_checkpage` and the page
// structure need — but cannot yet `index_deform_tuple` the key itself.
//
// Of the two MAXALIGNs slice 2 deferred, 3b-3a restored the second and only
// the second. PageAddItemExtended's MAXALIGNed PLACEMENT is now reproduced
// (storage.PageAddItemRaw and friends) — it was always safe here, because the
// alignment lands in pd_upper and the padding BETWEEN items while lp_len keeps
// the exact size, so a blob key's length is still size - SizeOfIndexTupleData.
// index_form_tuple's MAXALIGNed tuple SIZE stays deferred for exactly the
// reason slice 2 gave: it would round t_info's size field, and for a blob key
// that field IS the key length. It becomes safe per-index once every index is
// descriptor-bearing (the key length then comes from the descriptor, not from
// arithmetic on the size) — see the ledger row.
//
// The 13-bit INDEX_SIZE_MASK cannot overflow here: a body must fit in a page,
// and BlockSize (8192) minus the page header already leaves less than 8191.
// Since M0130-S11.4 slice 3b-2c-ii-B1 this is the BLOB format's encoder
// specifically, reached through `indexFormat.marshal` (pgitemcodec.go) — a
// descriptor-bearing index's key is already a whole tuple and needs no header
// synthesised around it. Call sites go through the format, never here.
func (it item) marshal() []byte {
	if it.pivot {
		return PGBTPivotRaw(it.key, it.ptr.Block)
	}
	return PGBTItemRaw(it.key, it.ptr)
}

// PGBTItemRaw is the exported form of `(item).marshal` — the ONE encoder for a
// plain on-page nbtree item. Exported so out-of-package structural validators
// and their fixtures (internal/amcheck) build pages through the engine's own
// encoder instead of a second hand-rolled one, which is how the pre-S11.4
// layout came to have four independent transcriptions.
func PGBTItemRaw(key []byte, tid storage.ItemPointer) []byte {
	out := make([]byte, SizeOfIndexTupleData+len(key))
	PutPGItemPointer(out, tid)
	binary.LittleEndian.PutUint16(out[6:8], uint16(len(out)))
	copy(out[SizeOfIndexTupleData:], key)
	return out
}

// PGBTPivotRaw is the ONE encoder for an nbtree PIVOT tuple — an internal-page
// downlink or a P_HIKEY separator. It is upstream's `_bt_truncate` output for
// goopg's current key shape: `index_truncate_tuple` copies the key attributes
// that must be kept, `BTreeTupleSetDownLink` puts the child block in t_tid's
// block half, and `BTreeTupleSetNAtts` stamps the kept-attribute count into
// t_tid's offset half together with INDEX_ALT_TID_MASK.
//
// natts is 1 for a keyed pivot and 0 for the negative-infinity downlink (the
// first item of every internal page, which upstream also stores as a
// zero-attribute pivot). goopg's key is still ONE opaque blob, so 1 is the only
// non-zero count expressible: a composite index's separator is one blob to this
// layer, and true suffix truncation to a prefix of the key attributes needs the
// per-attribute datums of slice 3b. Ledger row.
//
// The tiebreaker-heap-TID pivot representation (`_bt_truncate`'s `keepnatts >
// nkeyatts` branch, taken when the split point falls between two equal keys) is
// likewise deferred: goopg's descent treats the separator as inclusive rather
// than as a strict lower bound, so adopting the tiebreaker would change routing,
// not just the tuple's bytes. Ledger row.
//
// A high key's t_tid block half is written P_NONE (0). Upstream leaves whatever
// block `firstright` carried there, because its pivot starts life as a copy of
// that tuple; the field is only read as BTreeTupleGetTopParent, and only on a
// half-dead page, so a deterministic 0 is both safe and easier to assert on.
func PGBTPivotRaw(key []byte, child storage.BlockNumber) []byte {
	out := make([]byte, SizeOfIndexTupleData+len(key))
	binary.LittleEndian.PutUint16(out[6:8], uint16(len(out)))
	copy(out[SizeOfIndexTupleData:], key)
	BTreeTupleSetDownLink(out, child)
	natts := uint16(1)
	if len(key) == 0 {
		natts = 0 // negative infinity: no key attributes survive truncation
	}
	if err := BTreeTupleSetNAtts(out, natts, false); err != nil {
		// Unreachable: natts is 0 or 1 and heapTID is false.
		panic(err)
	}
	return out
}

// downlinkItem builds an internal-page pivot tuple whose t_tid addresses
// `child` (upstream's `BTreeTupleSetDownLink`).
func downlinkItem(key []byte, child storage.BlockNumber) item {
	return item{ptr: storage.ItemPointer{Block: child}, key: key, pivot: true}
}

// parseItemBody validates the IndexTupleData header shared by parseItem and
// parseItemNoCopy and returns the tuple's data area plus whether it is a pivot.
//
// Since M0130-S11.4 slice 3a a PIVOT tuple decodes here rather than being
// rejected — internal-page downlinks and P_HIKEY separators are pivots, and
// every generic page reader (pageItems, PageItemKeys, readPageItem, …) walks
// internal pages too. The two halves of t_tid mean different things for a
// pivot, so they are translated here, once: the block half is the downlink and
// the offset half is nbtree status data (natts | BT_PIVOT), never a line
// pointer, so it is dropped rather than handed on as part of a heap TID.
//
// A POSTING tuple still errors out: it has its own decoder in posting.go, and
// its t_tid halves mean a third thing again (TID count and array offset).
// probeTupleOK reports whether parseItemBody would accept raw. A binary-search
// probe in the tuple format compares raw itself — parseAliasing's key IS raw —
// so it needs only parseItemBody's rejections, not the downlink, body slice and
// item it builds (M0122-0012 C28): PG's _bt_binsrch hands the line pointer's
// tuple to _bt_compare in place. Keep the conditions in step with
// parseItemBody's error returns.
func probeTupleOK(raw []byte) bool {
	if len(raw) < SizeOfIndexTupleData || PGIndexTupleSize(raw) != len(raw) {
		return false
	}
	if !PGIndexTupleIsAltTID(raw) {
		return true
	}
	if BTreeTupleIsPosting(raw) {
		return false
	}
	return PGIndexTupleTID(raw).Offset&BTPivotHeapTIDAttr == 0 ||
		len(raw)-SizeOfIndexTupleData >= SizeOfItemPointerData
}

func parseItemBody(raw []byte) (storage.ItemPointer, []byte, bool, error) {
	if len(raw) < SizeOfIndexTupleData {
		return storage.ItemPointer{}, nil, false, fmt.Errorf("btree: item too short (%d bytes)", len(raw))
	}
	size := PGIndexTupleSize(raw)
	if size != len(raw) {
		return storage.ItemPointer{}, nil, false, fmt.Errorf("btree: item length mismatch t_info size=%d total=%d", size, len(raw))
	}
	if !PGIndexTupleIsAltTID(raw) {
		return PGIndexTupleTID(raw), raw[SizeOfIndexTupleData:], false, nil
	}
	if BTreeTupleIsPosting(raw) {
		return storage.ItemPointer{}, nil, false,
			fmt.Errorf("btree: item is a posting-list tuple (t_info=%#x)", pgTInfo(raw))
	}
	body := raw[SizeOfIndexTupleData:]
	// Defensive: goopg never writes the tiebreaker representation yet (see
	// PGBTPivotRaw), but a pivot that carries one keeps a trailing
	// ItemPointerData that is NOT part of the key.
	if PGIndexTupleTID(raw).Offset&BTPivotHeapTIDAttr != 0 {
		if len(body) < SizeOfItemPointerData {
			return storage.ItemPointer{}, nil, false,
				fmt.Errorf("btree: heap-TID pivot too short (%d bytes)", len(raw))
		}
		body = body[:len(body)-SizeOfItemPointerData]
	}
	return storage.ItemPointer{Block: BTreeTupleGetDownLink(raw)}, body, true, nil
}

func parseItem(raw []byte) (item, error) {
	ptr, key, pivot, err := parseItemBody(raw)
	if err != nil {
		return item{}, err
	}
	return item{ptr: ptr, key: append([]byte(nil), key...), pivot: pivot}, nil
}

// parseItemNoCopy returns an `item` whose `key` field ALIASES `raw`
// (no allocation). The caller MUST NOT retain key beyond the
// lifetime of raw. Used by RangeScan (M0091-0002) — its CAT-1
// callers don't retain key, so we can skip the per-slot
// allocation that the regular `parseItem` does.
func parseItemNoCopy(raw []byte) (item, error) {
	ptr, key, pivot, err := parseItemBody(raw)
	if err != nil {
		return item{}, err
	}
	return item{ptr: ptr, key: key, pivot: pivot}, nil // key aliases raw — caller must not retain
}

// EncodeInt4 is the canonical key encoding for v0 (4-byte big-endian int32).
// Big-endian preserves numeric order as bytewise lexicographic order.
func EncodeInt4(key int32) []byte {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], uint32(key)^0x80000000)
	return b[:]
}

// DecodeInt4 inverts EncodeInt4.
func DecodeInt4(b []byte) (int32, error) {
	if len(b) != 4 {
		return 0, fmt.Errorf("btree: int4 key must be 4 bytes, got %d", len(b))
	}
	return int32(binary.BigEndian.Uint32(b) ^ 0x80000000), nil
}

// EncodeInt8 encodes an int64 into a sortable byte representation.
// Uses big-endian with the sign bit flipped so that negative values
// sort before positive values, matching the same approach as EncodeInt4.
func EncodeInt8(key int64) []byte {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], uint64(key)^0x8000000000000000)
	return b[:]
}

// EncodeInt128 encodes a signed 128-bit value, given as its two's-complement
// (high int64, low uint64) halves, into a sortable 16-byte representation: the
// same sign-bit flip EncodeInt4/EncodeInt8 use, applied to the HIGH half only.
// Flipping just the high half is sufficient and necessary — the low half is a
// pure magnitude continuation whose unsigned big-endian order is already the
// correct tiebreak once the high halves are equal.
//
// The only user is the `interval` index key (M0119-0006): upstream's
// interval_cmp_value (postgres/src/backend/utils/adt/timestamp.c) reduces an
// interval to an INT128 span because month*30 days scaled to microseconds
// overflows int64.
func EncodeInt128(hi int64, lo uint64) []byte {
	var b [16]byte
	binary.BigEndian.PutUint64(b[0:8], uint64(hi)^0x8000000000000000)
	binary.BigEndian.PutUint64(b[8:16], lo)
	return b[:]
}

// DecodeInt8 inverts EncodeInt8.
func DecodeInt8(b []byte) (int64, error) {
	if len(b) != 8 {
		return 0, fmt.Errorf("btree: int8 key must be 8 bytes, got %d", len(b))
	}
	return int64(binary.BigEndian.Uint64(b) ^ 0x8000000000000000), nil
}

// bigTen is the divisor EncodeNumericKey strips trailing zeros with. It is a
// package-level constant value so the per-call allocation disappears; big.Int
// values are never mutated by Quo/QuoRem operands, so sharing it is safe.
var bigTen = big.NewInt(10)

// EncodeNumericKey encodes a NUMERIC value (mantissa * 10^(-scale)) into
// a sortable byte string such that bytewise comparison matches numeric
// order. The encoding is scale-invariant: numerically equal inputs
// (e.g. (10,1) and (100,2), both representing 1.0) produce identical
// bytes — required for UNIQUE/PRIMARY KEY equality on NUMERIC.
//
// Layout, semantics, and worked examples are documented in
// docs/design/0011-0001-btree-numeric-key-ordering.md. Briefly:
//
//	zero          -> [0x01]
//	non-zero      -> sign(1) || biased exp(4 BE) || digits || terminator(1)
//	positive sign -> 0x02; exp = E + 0x80000000;       digits = '0'+d;       term = 0x00
//	negative sign -> 0x00; exp = 0x7FFFFFFF - E;       digits = '0'+(9-d);   term = 0xFF
//
// Where d_1.d_2…d_n × 10^E is the value's scientific normalisation
// after stripping trailing zeros from the mantissa.
//
// The B-tree itself never inverts this encoding — index probes always
// re-encode from the live datum. DecodeNumericKey exists for the callers
// that must read a stored key back (amcheck's operator-class comparator
// dispatch, index-only-scan key projection); see M0119-0006.
//
// M0041-0004 widens the mantissa parameter from int64 to *big.Int so
// arbitrary-precision NUMERIC values (e.g. results of TPC-H Q8's
// `1.00000000000000000000` produced by upstream-compatible division)
// can be indexed without overflow. The on-page byte layout is
// unchanged — sort order is preserved by the variable-length
// digit-rebase trick, and any value that fits in int64 produces the
// same bytes as before the widening.
func EncodeNumericKey(mantissa *big.Int, scale int16) []byte {
	if mantissa.Sign() == 0 {
		return []byte{0x01}
	}
	negative := mantissa.Sign() < 0
	abs := new(big.Int).Abs(mantissa)
	// Strip trailing zeros so numerically-equal values normalise to
	// the same digit string.
	//
	// review/260831 NB-11: the loop used to allocate a fresh big.Int per digit
	// stripped — one for the quotient QuoRem writes and throws away, plus the
	// 10 and the 0 it compared against — and then divide a SECOND time to keep
	// the quotient it had just computed. It now reuses two scratch values and
	// swaps the quotient in.
	s := int32(scale)
	rem := new(big.Int)
	quo := new(big.Int)
	for {
		quo.QuoRem(abs, bigTen, rem)
		if rem.Sign() != 0 {
			break
		}
		abs, quo = quo, abs
		s--
		if abs.Sign() == 0 {
			break
		}
	}
	digits := abs.Text(10)
	ndig := int32(len(digits))
	E := ndig - 1 - s

	out := make([]byte, 0, 6+int(ndig))
	var b [4]byte
	if negative {
		out = append(out, 0x00)
		// Inverted bias so a larger E (more negative value) sorts smaller.
		binary.BigEndian.PutUint32(b[:], uint32(int32(0x7FFFFFFF)-E))
		out = append(out, b[:]...)
		for i := 0; i < int(ndig); i++ {
			d := digits[i] - '0'
			out = append(out, '0'+(9-d))
		}
		out = append(out, 0xFF) // greater than any digit byte; longer sorts first
	} else {
		out = append(out, 0x02)
		// Standard bias so a larger E sorts larger.
		binary.BigEndian.PutUint32(b[:], uint32(E)+0x80000000)
		out = append(out, b[:]...)
		for i := 0; i < int(ndig); i++ {
			out = append(out, digits[i])
		}
		out = append(out, 0x00) // less than any digit byte; shorter sorts first
	}
	return out
}

// DecodeNumericKey inverts EncodeNumericKey over the head of b, returning the
// value as mantissa * 10^(-scale) plus the number of bytes the key occupied.
// The encoding is self-delimiting (a fixed 6-byte frame plus a digit run ended
// by a terminator that can never be a digit byte), so a composite key can be
// walked column by column through it — that is what the amcheck operator-class
// comparator does (M0119-0006).
//
// Because EncodeNumericKey strips trailing mantissa zeros, the returned pair is
// the *normalised* representation: (1.50 :: numeric) round-trips as (15, 1),
// not (150, 2). The two denote the same value, which is the property callers
// (key comparison, IOS projection) rely on. The returned scale is never
// negative — a value like 100 normalises to E=2 with one digit, and rather than
// hand back scale -2 the mantissa is expanded to 100 with scale 0, so every
// caller can treat Scale as an unsigned digit count exactly as the codec does.
func DecodeNumericKey(b []byte) (mantissa *big.Int, scale int16, n int, err error) {
	if len(b) == 0 {
		return nil, 0, 0, fmt.Errorf("btree: numeric key truncated (empty)")
	}
	switch b[0] {
	case 0x01:
		return big.NewInt(0), 0, 1, nil
	case 0x00, 0x02:
	default:
		return nil, 0, 0, fmt.Errorf("btree: bad numeric key sign byte 0x%02x", b[0])
	}
	negative := b[0] == 0x00
	if len(b) < 6 {
		return nil, 0, 0, fmt.Errorf("btree: numeric key truncated, got %d bytes", len(b))
	}
	biased := binary.BigEndian.Uint32(b[1:5])
	var E int32
	term := byte(0x00)
	if negative {
		E = int32(0x7FFFFFFF) - int32(biased)
		term = 0xFF
	} else {
		E = int32(biased - 0x80000000)
	}
	// Digits run until the terminator; it is 0x00 (below '0') for positive keys
	// and 0xFF (above '9') for negative ones, so it can never be mistaken for a
	// digit byte of this column.
	end := -1
	for i := 5; i < len(b); i++ {
		if b[i] == term {
			end = i
			break
		}
		if b[i] < '0' || b[i] > '9' {
			return nil, 0, 0, fmt.Errorf("btree: bad numeric key digit 0x%02x", b[i])
		}
	}
	if end < 0 {
		return nil, 0, 0, fmt.Errorf("btree: numeric key missing terminator")
	}
	digits := make([]byte, end-5)
	for i := range digits {
		d := b[5+i] - '0'
		if negative {
			d = 9 - d // undo the digit inversion that makes bigger magnitudes sort smaller
		}
		digits[i] = '0' + d
	}
	if len(digits) == 0 {
		return nil, 0, 0, fmt.Errorf("btree: numeric key has no digits")
	}
	m, ok := new(big.Int).SetString(string(digits), 10)
	if !ok {
		return nil, 0, 0, fmt.Errorf("btree: bad numeric key digits %q", digits)
	}
	// E = ndigits - 1 - scale  (see EncodeNumericKey).
	s := int32(len(digits)) - 1 - E
	if s < 0 {
		m.Mul(m, new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(-s)), nil))
		s = 0
	}
	if s > math.MaxInt16 {
		return nil, 0, 0, fmt.Errorf("btree: numeric key scale %d out of range", s)
	}
	if negative {
		m.Neg(m)
	}
	return m, int16(s), end + 1, nil
}

// EncodeVarchar encodes a variable-length string as a self-terminating
// byte sequence whose bytewise lexicographic order matches the C-locale
// (byte-wise) SQL ordering of the original strings. Suitable as a
// B-tree key component in both single-column and composite indexes.
//
// Encoding rules:
//   - 0x01 is the escape introducer.
//   - Each 0x00 byte in the payload is replaced by [0x01, 0x01].
//   - Each 0x01 byte in the payload is replaced by [0x01, 0x02].
//   - All other bytes are passed through unchanged.
//   - A single 0x00 byte is appended as the end-of-key terminator.
//
// This ensures 0x00 appears only as the terminator (never inside the
// payload after escaping), making the encoding self-terminating:
// concatenating two EncodeVarchar results in a composite key whose
// bytewise comparison correctly implements multi-column SQL ordering.
//
// Bytewise order of encoded strings matches bytewise (C-locale) order
// of the original inputs. Decoding is intentionally not provided:
// B-tree probe paths always re-encode from the live Datum.
func EncodeVarchar(payload []byte) []byte {
	out := make([]byte, 0, len(payload)+1)
	for _, b := range payload {
		switch b {
		case 0x00:
			out = append(out, 0x01, 0x01)
		case 0x01:
			out = append(out, 0x01, 0x02)
		default:
			out = append(out, b)
		}
	}
	out = append(out, 0x00)
	return out
}

// EncodeChar encodes a CHAR(N) (blank-padded character) value as a
// sortable, self-terminating byte sequence matching PostgreSQL's
// blank-padded comparison semantics.
//
// Trailing 0x20 (space) bytes are stripped before encoding, so
// 'A' and 'A         ' (any number of trailing spaces) produce
// identical bytes — required for index correctness when goopg stores
// the declared-length-padded form in the heap but the query probes
// with an unpadded literal.
//
// After trimming, the encoding is identical to EncodeVarchar.
func EncodeChar(payload []byte) []byte {
	return EncodeVarchar(bytes.TrimRight(payload, " "))
}

// EncodeTimestamp encodes a timestamp value as a sortable 8-byte
// sequence whose bytewise comparison matches chronological order.
//
// The input is the number of microseconds since the PostgreSQL epoch
// (2000-01-01 00:00:00 UTC); negative values are valid and represent
// timestamps before the epoch.
//
// The layout is identical to EncodeInt8: 8-byte big-endian with the
// sign bit flipped so negative values (pre-epoch timestamps) sort
// before positive values (post-epoch timestamps) under bytewise
// comparison.
func EncodeTimestamp(microsSince2000 int64) []byte {
	return EncodeInt8(microsSince2000)
}

// DecodeTimestamp inverts EncodeTimestamp (identical to DecodeInt8).
func DecodeTimestamp(b []byte) (int64, error) { return DecodeInt8(b) }

// EncodeFloat8 encodes a float64 into a sortable 8-byte sequence.
// IEEE 754 bit layout: flip sign bit for positives (so positives > negatives
// under unsigned comparison), flip all bits for negatives (so more-negative
// values sort smaller). NaN sorts above +Inf, which is acceptable.
func EncodeFloat8(key float64) []byte {
	if key == 0 {
		key = 0 // -0 equals 0
	}
	bits := math.Float64bits(key)
	if bits>>63 != 0 {
		bits = ^bits
	} else {
		bits ^= 0x8000000000000000
	}
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], bits)
	return b[:]
}

// DecodeFloat8 inverts EncodeFloat8.
func DecodeFloat8(b []byte) (float64, error) {
	if len(b) < 8 {
		return 0, fmt.Errorf("btree: float8 key truncated")
	}
	bits := binary.BigEndian.Uint64(b[:8])
	if bits>>63 != 0 {
		bits ^= 0x8000000000000000 // was positive float: undo sign-bit flip
	} else {
		bits = ^bits // was negative float: undo all-bits flip
	}
	return math.Float64frombits(bits), nil
}

// DecodeVarcharLen is like DecodeVarchar but also returns the number of bytes
// consumed from b (including the 0x00 terminator). Used by the multi-column
// index-only scan decoder to advance the key offset after variable-length fields.
func DecodeVarcharLen(b []byte) ([]byte, int, error) {
	// Find the unescaped 0x00 terminator.
	n := 0
	for i := 0; i < len(b); {
		if b[i] == 0x01 {
			i += 2
			continue
		}
		if b[i] == 0x00 {
			n = i + 1
			break
		}
		i++
	}
	if n == 0 {
		return nil, 0, fmt.Errorf("btree: varchar key missing 0x00 terminator")
	}
	decoded, err := DecodeVarchar(b[:n])
	return decoded, n, err
}

// DecodeVarchar inverts EncodeVarchar: strips the 0x00 terminator and
// unescapes 0x01-prefixed bytes. Used by index-only scan (M0046-0004)
// to reconstruct string values from B-tree key bytes without a heap fetch.
func DecodeVarchar(b []byte) ([]byte, error) {
	if len(b) == 0 || b[len(b)-1] != 0x00 {
		return nil, fmt.Errorf("btree: varchar key missing 0x00 terminator")
	}
	out := make([]byte, 0, len(b)-1)
	src := b[:len(b)-1] // strip terminator
	for i := 0; i < len(src); {
		c := src[i]
		if c == 0x01 {
			if i+1 >= len(src) {
				return nil, fmt.Errorf("btree: varchar key: truncated escape at byte %d", i)
			}
			switch src[i+1] {
			case 0x01:
				out = append(out, 0x00)
			case 0x02:
				out = append(out, 0x01)
			default:
				return nil, fmt.Errorf("btree: varchar key: invalid escape %02x at byte %d", src[i+1], i)
			}
			i += 2
		} else {
			out = append(out, c)
			i++
		}
	}
	return out, nil
}

// CompareKeys is straight bytewise lexicographic comparison.
//
// Since M0130-S11.4 slice 3b-2c-i the engine no longer calls this directly:
// every ordering decision goes through `indexFormat.compare` (pgkeycmp.go),
// for which this is the nil-descriptor branch. It stays exported because the
// out-of-package structural validators (internal/amcheck) and the executor's
// bt_index_check need to name goopg's default key order explicitly.
//
// For int4 keys (all 4 bytes) this matches numeric order by
// construction of EncodeInt4. For NUMERIC keys (variable length)
// it matches numeric order via the sign + biased-exponent + digits
// + terminator layout produced by EncodeNumericKey — see
// docs/design/0011-0001-btree-numeric-key-ordering.md for why
// straight lex compare (not length-first) is the right contract
// for variable-length keys.
func CompareKeys(a, b []byte) int {
	return bytes.Compare(a, b)
}

// BTree is the access-method handle for one index relation.
//
// Concurrency (Landing 2 of milestone 0002 — see
// docs/design/0002-0002-btree-concurrency.md):
//
//   - Readers (Search, RangeScan) take no tree-wide lock; they
//     synchronise through per-page Slot.RLock() latches and use
//     Lehman-Yao right-link recovery to recover from concurrent
//     splits.
//   - Inserts take one of two paths:
//   - fast path: non-splitting leaf inserts run under the target
//     page's Slot.Lock only, so writers on different pages proceed
//     in parallel.
//   - split path: page splits (and their parent/root/meta updates)
//     take no tree-wide lock (M0122-0010 gap 8); PG's lock coupling
//     orders them — child latched before parent, the parent re-found
//     by downlink, a root split done with both halves latched.
type BTree struct {
	pool     *storage.Pool
	rel      storage.RelFileNode
	logSplit LogSplitFunc
	searches *int64 // see CountSearches

	// deadTIDs, when non-nil, lets the split path reclaim index entries whose
	// heap tuple is dead to all (dead_purge.go). nil = disabled, no behaviour
	// change.
	deadTIDs DeadTIDFilter

	// keyFmt is the index's key FORMAT (M0130-S11.4 slices 3b-2c-i and
	// 3b-2c-ii-B1) — the one place every ordering AND item-layout decision in
	// this package resolves. Its zero value is the blob format: the bytewise
	// order goopg's key encodings are built for, over header-less key
	// payloads. A non-nil descriptor switches the whole tree to `_bt_compare`
	// over PG binary datums, with whole index tuples as its key operands. See
	// pgkeycmp.go and pgitemcodec.go.
	keyFmt indexFormat

	// (No structural mutex: a per-handle splitMu and then a pool-owned,
	// relation-scoped one serialised every split and page deletion until
	// M0122-0010 replaced them with PG's lock coupling — see design
	// 0055-0002 §4.2. The 2026-05 attempt to drop splitMu hit "unpin
	// underflow" panics under 32-writer stress; that was the evictVictim
	// race, fixed since.)

	// M0055-0001: write-path counters used by the baseline
	// harness and Phase A/B regression tests. Backed by per-P
	// sharded counters (M0107-0008 loop 7) so the Insert/Split
	// hot path does not contend on a single cache line; Stats
	// reads them via Counter.Sum, ResetStats via Counter.Reset.
	stats btreeStatsCounters

	// M0055-0002-followup-rightmost-cache: cached rightmost leaf
	// pointer for append-shaped workloads. Written by the insert
	// path's slow-path descent; read by the fast path to skip
	// re-descent when the next insert's key is ≥ the highest key
	// observed at the cache's leaf. atomic so concurrent readers
	// don't tear the value. Zero (BlockNumber 0) means "uncached"
	// — block 0 is the metapage so no real leaf has block 0.
	rightmostLeafBlk atomic.Uint64

	// rootCache is the metapage's root as of the last read, packed as
	// level<<32 | block (0 = uncached: block 0 is the metapage) — PG's
	// rd_amcache copy of the metapage that _bt_getroot descends from
	// instead of reading the metapage (M0122-0012 slice 61). A descent
	// trusts it only after pinning the page and finding it still the
	// live root at that level (rootCacheValid); otherwise it re-reads the
	// metapage, as _bt_getroot does when its cached root went stale.
	rootCache atomic.Uint64

	// M0055-0005 Phase D: recycled-page free list. Pages that
	// were unlinked by vacuum get pushed here; future
	// allocations (PinNew calls) check this list first before
	// extending the file. Guarded by `freeListMu` to keep the
	// pop/push atomic.
	freeListMu sync.Mutex
	freeList   []storage.BlockNumber

	// Test-only fault injection for the stranded-latch guard: fires inside
	// insertIntoBlock's leaf-write window, where insertItemSorted really
	// panicked. See latch_release.go.
	panicBeforeLeafWrite func(storage.BlockNumber) // test-only fault injection
	// beforeUnlinkPins is test-only: it runs in unlinkEmptyLeaf after the
	// unlatched emptiness recheck and before the deletion latches its pages,
	// the window an insert into the phase-1 page can fall into.
	beforeUnlinkPins func(storage.BlockNumber)

	// DebugTraceInserts (M-NIGHTLY AI-20260708-064334-001 investigation
	// aid, 5th loop): when true, every insertItemSorted call anywhere in
	// this BTree (fast-path, cached-rightmost, split-left-refill,
	// split-right-fill, dedup-recovery-rebuild) appends a record to
	// insertLog: which block the item physically landed on, at which
	// 0-based line-pointer slot, with the item's key/TID. Off by default,
	// a single bool check when unset — same zero-cost-when-off pattern as
	// storage.Pool.DebugTraceSlotEvents. Lets a caller cross-reference
	// "was this (key,TID) ever actually written, and where" against the
	// final on-disk leaf walk to localize a lost entry to an exact
	// (block, slot) instead of only knowing it vanished somewhere.
	DebugTraceInserts bool
	insertLogMu       sync.Mutex
	insertLog         []btreeInsertLogEvent
	// rewriteLog records insertIntoBlock's page-rewrite checkpoints (see
	// RewriteLogEvent); guarded by insertLogMu alongside insertLog.
	rewriteLog []RewriteLogEvent
	// DebugVerifyFastPathInserts (M-NIGHTLY AI-20260708-064334-001
	// investigation aid, 7th loop): when true, every single-item fast-path
	// insertItemSorted call (tryInsertNoSplit, insertIntoBlock's own
	// no-split branch, tryInsertOnCachedRightmost -- deliberately NOT the
	// split/dedup-rewrite path's insertItemSorted calls, which resetPageItems
	// first and are already covered by RewriteLogEvent) snapshots
	// pageItems() immediately before and after the call and verifies every
	// pre-existing (key,TID) pair is still present afterward -- a plain
	// insert only ever adds a line pointer, so any pre-existing entry that
	// vanishes is captured as a FastPathViolation with the exact call site,
	// block, and the item that was inserted alongside it. Off by default,
	// zero cost when unset -- same pattern as DebugTraceInserts.
	DebugVerifyFastPathInserts bool
	fastPathViolations         []FastPathViolation
	// DebugTraceFlushes (M-NIGHTLY AI-20260708-064334-001 investigation
	// aid, 8th loop): when true, arms RecordFlushSnapshot as the target for
	// storage.Pool.OnFlushSnapshot — every dirty-page flush of a block
	// belonging to this BTree's relation (evictVictim's wasDirty branch,
	// via flushSlot) is decoded with pageItems() and appended to flushLog,
	// sharing insertLog/rewriteLog's Seq counter. The 7th loop isolated the
	// loss window to an unpin/re-pin gap on the same block — a flush is the
	// only thing that touches a page's bytes while nobody holds a pin on
	// it, so this lets a caller directly compare "what a flush wrote to
	// disk" against the last known-good insert/rewrite/fast-path snapshot
	// for the same block. Off by default, zero cost when unset — same
	// pattern as DebugTraceInserts.
	DebugTraceFlushes bool
	flushLog          []FlushSnapshotEvent
	// DebugTraceReloads (M-NIGHTLY AI-20260708-064334-001 investigation
	// aid, 9th loop): when true, arms RecordReloadSnapshot as the target
	// for storage.Pool.OnBlockReload — every disk reload of a block
	// belonging to this BTree's relation (pinLoad's cache-miss branch,
	// right after Manager.ReadBlock, before the slot is published for Pin)
	// is decoded with pageItems() and appended to reloadLog, sharing
	// insertLog/rewriteLog/flushLog's Seq counter. The 8th loop proved the
	// dirty-flush WRITE side always faithfully writes whatever bytes are
	// in memory (18/18), narrowing the loss window to the READ side: does
	// a reload ever serve stale or wrong bytes for a block that was just
	// correctly flushed? This lets a caller compare "what a reload
	// actually read" against the immediately preceding FlushSnapshotEvent
	// for the same block. Off by default, zero cost when unset — same
	// pattern as DebugTraceFlushes.
	DebugTraceReloads bool
	reloadLog         []ReloadSnapshotEvent
	// DebugTraceContentMu (M-NIGHTLY AI-20260708-064334-001 investigation
	// aid, 11th loop): when true, arms pinW/unpinW to snapshot pageItems()
	// for the block being locked, bracketing the FULL contentMu hold (the
	// "before" snapshot is taken right after s.Lock(), the "after"
	// snapshot right before s.Unlock()) rather than any one caller's
	// fast-path/split/dedup call. pinW/unpinW is every CALLER-SIDE
	// mutation's choke point, but NOT the only code that takes
	// storage.Slot.contentMu — storage.Pool.pinLoad (bufpool.go
	// ~1561-1572) independently Lock()s/Unlock()s the same mutex around
	// its own ReadBlock call during a cache-miss reload, so a hold
	// recorded here can show a page's content valid at Unlock and already
	// different at the very next traced Lock with nothing in between at
	// THIS layer — that gap is real and lives inside pinLoad's reload
	// hold, observable via DebugTraceReloads/OnBlockReload instead (see
	// the 11th loop's writeup in
	// TestVerifyBtreeEngineSilentOnRealConcurrentContended's skip message
	// for how this was used to narrow the loss window further). Shares
	// insertLog/rewriteLog/flushLog/reloadLog's Seq counter. Off by
	// default, zero cost when unset — same pattern as DebugTraceFlushes/
	// DebugTraceReloads.
	DebugTraceContentMu bool
	contentMuLog        []ContentMuEvent
	// contentMuBefore holds, per in-flight pinW hold, the pageItems()
	// snapshot taken right after acquiring the exclusive content latch, so
	// unpinW can pair it with a post-mutation snapshot into one
	// ContentMuEvent. Keyed by block number: safe without extra
	// synchronization beyond insertLogMu because storage.Slot.contentMu is
	// itself exclusive per block, so only one goroutine can hold a pinW on
	// a given block at a time — no two concurrent holds for the same key
	// can race this map.
	contentMuBefore map[storage.BlockNumber][]InsertLogRecord
	// DebugTraceBufmap (M-NIGHTLY AI-20260708-064334-001 investigation aid,
	// 14th loop): when true, arms RecordBufmapInsert/RecordBufmapDelete as
	// the target for storage.Pool.OnBufmapInsert/OnBufmapDelete — every
	// bufmap mutation (Insert success/failure, Delete) for a block
	// belonging to this BTree's relation is appended to bufmapLog, sharing
	// insertLog/rewriteLog/flushLog/reloadLog/contentMuLog's Seq counter.
	// Unlike those other logs, the hook fires synchronously INSIDE
	// storage.Pool.bmInsert/bmDelete while bufmap's own internal mu is
	// still held, so bufmapLog's recorded order is bufmap's TRUE
	// serialization order for the tag — not subject to the Seq-vs-real-
	// completion-order drift the 11th loop found in the flush/reload hooks
	// (those stamp Seq from a later, separately-locked call). This is the
	// only way, after 13 loops of hypothesis-refinement without ever
	// directly instrumenting bufmap itself, to prove or refute whether two
	// different slots simultaneously believe they own the same tag — scan
	// bufmapLog for a tag whose Insert(slotA) has no intervening Delete
	// before a LATER Insert(slotB) for the same tag succeeds. Off by
	// default, zero cost when unset — same pattern as DebugTraceFlushes/
	// DebugTraceReloads/DebugTraceContentMu.
	DebugTraceBufmap bool
	bufmapLog        []BufmapEvent
	// logSeqNext is a single monotonic counter shared by insertLog and
	// rewriteLog (instead of each using its own len()-based sequence) so a
	// caller can compare Seq values ACROSS the two logs to establish
	// temporal ordering — e.g. "did any rewrite event on this block happen
	// after this specific insert". Guarded by insertLogMu.
	logSeqNext uint64
}

// btreeInsertLogEvent is one recorded insertItemSorted call (see
// BTree.DebugTraceInserts).
type btreeInsertLogEvent struct {
	Seq     uint64
	Block   storage.BlockNumber
	LineIdx int // 0-based line-pointer index the item was inserted at
	Key     []byte
	Ptr     storage.ItemPointer
}

// traceInsert records one insertItemSorted call when DebugTraceInserts is
// enabled; a no-op otherwise.
func (bt *BTree) traceInsert(blk storage.BlockNumber, lineIdx int, it item) {
	if !bt.DebugTraceInserts {
		return
	}
	bt.insertLogMu.Lock()
	seq := bt.logSeqNext
	bt.logSeqNext++
	bt.insertLog = append(bt.insertLog, btreeInsertLogEvent{
		Seq:     seq,
		Block:   blk,
		LineIdx: lineIdx,
		Key:     append([]byte(nil), it.key...),
		Ptr:     it.ptr,
	})
	bt.insertLogMu.Unlock()
}

// FastPathViolation records a fast-path insertItemSorted call (see
// BTree.DebugVerifyFastPathInserts) after which a (key,TID) pair that was
// present on the page immediately BEFORE the call is no longer present
// immediately after it -- despite a fast-path insert only ever adding a
// line pointer, never removing one. M-NIGHTLY AI-20260708-064334-001, 7th
// loop: localizes a lost entry to the exact fast-path call that dropped
// it, complementing RewriteLogEvent's coverage of the split/dedup-rewrite
// path (already cleared -- see the 6th loop's update in
// verify_nbtree_realtree_test.go).
type FastPathViolation struct {
	Seq       uint64
	Block     storage.BlockNumber
	Site      string // "tryInsertNoSplit" | "insertIntoBlock-nosplit" | "tryInsertOnCachedRightmost"
	Inserted  InsertLogRecord
	PreCount  int
	PostCount int
	Missing   []InsertLogRecord
}

// fastPathItemIdent identifies an item by its (key,TID) pair for the
// pre/post survivor-set comparison in insertItemSortedVerified.
type fastPathItemIdent struct {
	key string
	ptr storage.ItemPointer
}

// insertItemSortedVerified wraps insertItemSorted with the pre/post
// pageItems()-snapshot check described by FastPathViolation. A no-op
// wrapper (falls straight through to insertItemSorted) when
// DebugVerifyFastPathInserts is false.
func (bt *BTree) insertItemSortedVerified(site string, blk storage.BlockNumber, p storage.Page, it item) (insertedAt, error) {
	if !bt.DebugVerifyFastPathInserts {
		return insertItemSorted(bt.format(), p, it)
	}
	pre, err := bt.format().pageItems(p)
	if err != nil {
		panic(err)
	}
	preSnap := append([]item(nil), pre...)
	at, err := insertItemSorted(bt.format(), p, it)
	if err != nil {
		return insertedAt{}, err
	}
	post, err := bt.format().pageItems(p)
	if err != nil {
		panic(err)
	}
	bt.checkFastPathSurvivors(site, blk, it, preSnap, post)
	return at, nil
}

// checkFastPathSurvivors is the pre/post survivor-set comparison behind
// insertItemSortedVerified, split out so it can be unit-tested and read
// independently of the pinning/locking around it.
func (bt *BTree) checkFastPathSurvivors(site string, blk storage.BlockNumber, it item, pre, post []item) {
	postSet := make(map[fastPathItemIdent]int, len(post))
	for _, x := range post {
		postSet[fastPathItemIdent{string(x.key), x.ptr}]++
	}
	var missing []InsertLogRecord
	for _, x := range pre {
		id := fastPathItemIdent{string(x.key), x.ptr}
		if postSet[id] > 0 {
			postSet[id]--
			continue
		}
		missing = append(missing, InsertLogRecord{Block: blk, Key: append([]byte(nil), x.key...), Ptr: x.ptr})
	}
	if len(missing) == 0 {
		return
	}
	bt.insertLogMu.Lock()
	defer bt.insertLogMu.Unlock()
	seq := bt.logSeqNext
	bt.logSeqNext++
	bt.fastPathViolations = append(bt.fastPathViolations, FastPathViolation{
		Seq:       seq,
		Block:     blk,
		Site:      site,
		Inserted:  InsertLogRecord{Seq: seq, Block: blk, Key: append([]byte(nil), it.key...), Ptr: it.ptr},
		PreCount:  len(pre),
		PostCount: len(post),
		Missing:   missing,
	})
}

// FastPathViolations returns every recorded FastPathViolation, in recorded
// order. Test/investigation helper for DebugVerifyFastPathInserts.
func (bt *BTree) FastPathViolations() []FastPathViolation {
	bt.insertLogMu.Lock()
	defer bt.insertLogMu.Unlock()
	return append([]FastPathViolation(nil), bt.fastPathViolations...)
}

// InsertLogRecord is one recorded insertItemSorted call, exported for
// investigation tooling outside this package. See BTree.DebugTraceInserts.
type InsertLogRecord struct {
	Seq     uint64
	Block   storage.BlockNumber
	LineIdx int
	Key     []byte
	Ptr     storage.ItemPointer
}

func (r InsertLogRecord) String() string {
	return fmt.Sprintf("seq=%d blk=%d lineIdx=%d key=%x ptr=%v", r.Seq, r.Block, r.LineIdx, r.Key, r.Ptr)
}

// InsertLogRecordsForTID returns every recorded insertItemSorted call whose
// item pointer matches tid, in recorded order. Test/investigation helper for
// DebugTraceInserts.
func (bt *BTree) InsertLogRecordsForTID(tid storage.ItemPointer) []InsertLogRecord {
	bt.insertLogMu.Lock()
	defer bt.insertLogMu.Unlock()
	var out []InsertLogRecord
	for _, e := range bt.insertLog {
		if e.Ptr == tid {
			out = append(out, InsertLogRecord{e.Seq, e.Block, e.LineIdx, e.Key, e.Ptr})
		}
	}
	return out
}

// InsertLogRecordsForBlockAfter returns every recorded insertItemSorted call
// that landed on blk with Seq >= afterSeq, in recorded order. Test/
// investigation helper for DebugTraceInserts: used to see whether a target
// block was later rewritten wholesale (a resetPageItems + reinsert-everything
// burst, the signature of a split/dedup-recovery redistribution) after a
// specific insert, and whether a specific TID's item survived that rewrite.
func (bt *BTree) InsertLogRecordsForBlockAfter(blk storage.BlockNumber, afterSeq uint64) []InsertLogRecord {
	bt.insertLogMu.Lock()
	defer bt.insertLogMu.Unlock()
	var out []InsertLogRecord
	for _, e := range bt.insertLog {
		if e.Block == blk && e.Seq >= afterSeq {
			out = append(out, InsertLogRecord{e.Seq, e.Block, e.LineIdx, e.Key, e.Ptr})
		}
	}
	return out
}

// RewriteLogEvent is one recorded insertIntoBlock page-rewrite event (the
// dedup-recovery no-split rebuild, or a genuine split): the full survivor set
// captured at the two checkpoints that matter for the M-NIGHTLY
// AI-20260708-064334-001 investigation — immediately after `pageItems()`
// (what the rewrite believes is currently on the page, plus the incoming
// item) and immediately after `dedupConsolidate()` (what it's about to write
// back). Comparing a specific (key,TID)'s presence across these two
// snapshots localizes a lost entry to either "pageItems undercounted a page
// that genuinely held it" or "dedupConsolidate dropped a non-duplicate".
// Gated by DebugTraceInserts, same zero-cost-when-off contract as insertLog.
type RewriteLogEvent struct {
	Seq             uint64
	Block           storage.BlockNumber
	Phase           string // "dedup-recovery" or "split"
	PreLineCount    int    // PGDataItemCount(slot.Page()) just before pageItems()
	PostPageItems   []InsertLogRecord
	PostDedup       []InsertLogRecord
}

func (bt *BTree) traceRewrite(blk storage.BlockNumber, phase string, preLineCount int, postPageItems, postDedup []item) {
	if !bt.DebugTraceInserts {
		return
	}
	toRecords := func(items []item) []InsertLogRecord {
		out := make([]InsertLogRecord, len(items))
		for i, it := range items {
			out[i] = InsertLogRecord{Block: blk, LineIdx: i, Key: append([]byte(nil), it.key...), Ptr: it.ptr}
		}
		return out
	}
	bt.insertLogMu.Lock()
	defer bt.insertLogMu.Unlock()
	seq := bt.logSeqNext
	bt.logSeqNext++
	bt.rewriteLog = append(bt.rewriteLog, RewriteLogEvent{
		Seq:           seq,
		Block:         blk,
		Phase:         phase,
		PreLineCount:  preLineCount,
		PostPageItems: toRecords(postPageItems),
		PostDedup:     toRecords(postDedup),
	})
}

// RewriteLogRecordsForBlock returns every recorded insertIntoBlock rewrite
// event (see RewriteLogEvent) for blk, in recorded order. Test/investigation
// helper for DebugTraceInserts.
func (bt *BTree) RewriteLogRecordsForBlock(blk storage.BlockNumber) []RewriteLogEvent {
	bt.insertLogMu.Lock()
	defer bt.insertLogMu.Unlock()
	var out []RewriteLogEvent
	for _, e := range bt.rewriteLog {
		if e.Block == blk {
			out = append(out, e)
		}
	}
	return out
}

// PresentIn reports whether tid appears among a RewriteLogEvent snapshot's
// recorded (key,TID) pairs. Investigation helper — avoids callers
// hand-rolling the same linear scan at every call site.
func RewriteSnapshotHasTID(recs []InsertLogRecord, tid storage.ItemPointer) bool {
	for _, r := range recs {
		if r.Ptr == tid {
			return true
		}
	}
	return false
}

// FlushSnapshotEvent records one dirty-page flush to disk: the leaf
// entries pageItems() decodes from the exact bytes flushSlot is about to
// write, keyed to bt's shared Seq counter (see DebugTraceFlushes) so a
// caller can compare temporal order against insertLog/rewriteLog/
// fastPathViolations for the same block.
type FlushSnapshotEvent struct {
	Seq   uint64
	Block storage.BlockNumber
	Items []InsertLogRecord
}

// RecordFlushSnapshot is the storage.Pool.OnFlushSnapshot hook this BTree
// wires when DebugTraceFlushes is set (e.g. `pool.OnFlushSnapshot =
// bt.RecordFlushSnapshot`): given the exact tag and bytes a dirty-page
// flush is about to write to disk, it decodes pageItems() and appends a
// FlushSnapshotEvent. A no-op when DebugTraceFlushes is false, tag
// belongs to a different relation, or pageItems() can't decode the page
// (e.g. the meta page) — matches the signature
// storage.Pool.OnFlushSnapshot expects.
func (bt *BTree) RecordFlushSnapshot(tag storage.BufferTag, page storage.Page) {
	if !bt.DebugTraceFlushes || tag.Rel != bt.rel {
		return
	}
	items, err := bt.format().pageItems(page)
	if err != nil {
		return
	}
	recs := make([]InsertLogRecord, len(items))
	for i, it := range items {
		recs[i] = InsertLogRecord{Block: tag.Block, LineIdx: i, Key: append([]byte(nil), it.key...), Ptr: it.ptr}
	}
	bt.insertLogMu.Lock()
	seq := bt.logSeqNext
	bt.logSeqNext++
	bt.flushLog = append(bt.flushLog, FlushSnapshotEvent{Seq: seq, Block: tag.Block, Items: recs})
	bt.insertLogMu.Unlock()
}

// FlushSnapshotRecordsForBlock returns every recorded FlushSnapshotEvent
// (see DebugTraceFlushes) for blk, in recorded order. Test/investigation
// helper.
func (bt *BTree) FlushSnapshotRecordsForBlock(blk storage.BlockNumber) []FlushSnapshotEvent {
	bt.insertLogMu.Lock()
	defer bt.insertLogMu.Unlock()
	var out []FlushSnapshotEvent
	for _, e := range bt.flushLog {
		if e.Block == blk {
			out = append(out, e)
		}
	}
	return out
}

// ReloadSnapshotEvent records one disk reload of a block: the leaf
// entries pageItems() decodes from the exact bytes Manager.ReadBlock just
// served, keyed to bt's shared Seq counter (see DebugTraceReloads) so a
// caller can compare temporal order against flushLog for the same block.
type ReloadSnapshotEvent struct {
	Seq   uint64
	Block storage.BlockNumber
	Items []InsertLogRecord
}

// RecordReloadSnapshot is the storage.Pool.OnBlockReload hook this BTree
// wires when DebugTraceReloads is set (e.g. `pool.OnBlockReload =
// bt.RecordReloadSnapshot`): given the exact tag and bytes a disk reload
// just read, it decodes pageItems() and appends a ReloadSnapshotEvent. A
// no-op when DebugTraceReloads is false, tag belongs to a different
// relation, or pageItems() can't decode the page (e.g. the meta page) —
// matches the signature storage.Pool.OnBlockReload expects.
func (bt *BTree) RecordReloadSnapshot(tag storage.BufferTag, page storage.Page) {
	if !bt.DebugTraceReloads || tag.Rel != bt.rel {
		return
	}
	items, err := bt.format().pageItems(page)
	if err != nil {
		return
	}
	recs := make([]InsertLogRecord, len(items))
	for i, it := range items {
		recs[i] = InsertLogRecord{Block: tag.Block, LineIdx: i, Key: append([]byte(nil), it.key...), Ptr: it.ptr}
	}
	bt.insertLogMu.Lock()
	seq := bt.logSeqNext
	bt.logSeqNext++
	bt.reloadLog = append(bt.reloadLog, ReloadSnapshotEvent{Seq: seq, Block: tag.Block, Items: recs})
	bt.insertLogMu.Unlock()
}

// ReloadSnapshotRecordsForBlock returns every recorded ReloadSnapshotEvent
// (see DebugTraceReloads) for blk, in recorded order. Test/investigation
// helper.
func (bt *BTree) ReloadSnapshotRecordsForBlock(blk storage.BlockNumber) []ReloadSnapshotEvent {
	bt.insertLogMu.Lock()
	defer bt.insertLogMu.Unlock()
	var out []ReloadSnapshotEvent
	for _, e := range bt.reloadLog {
		if e.Block == blk {
			out = append(out, e)
		}
	}
	return out
}

// BufmapEvent records one bufmap mutation for a block belonging to this
// BTree's relation: an Insert attempt (Ok reports whether it succeeded —
// false means some other slot already owned the tag) or a Delete, keyed to
// bt's shared Seq counter (see DebugTraceBufmap). Op is "insert" or
// "delete".
type BufmapEvent struct {
	Seq     uint64
	Block   storage.BlockNumber
	Op      string
	SlotIdx int32
	Gen     uint32
	Ok      bool
}

// RecordBufmapInsert is the storage.Pool.OnBufmapInsert hook this BTree
// wires when DebugTraceBufmap is set (e.g. `pool.OnBufmapInsert =
// bt.RecordBufmapInsert`). Fires synchronously inside storage.Pool.bmInsert
// while bufmap's own internal mu is still held, so bufmapLog's recorded
// order is bufmap's TRUE mutation order for the tag (see DebugTraceBufmap's
// doc comment for why this differs from the flush/reload hooks). A no-op
// when DebugTraceBufmap is false or tag belongs to a different relation.
func (bt *BTree) RecordBufmapInsert(tag storage.BufferTag, slotIdx int32, gen uint32, ok bool) {
	if !bt.DebugTraceBufmap || tag.Rel != bt.rel {
		return
	}
	bt.insertLogMu.Lock()
	seq := bt.logSeqNext
	bt.logSeqNext++
	bt.bufmapLog = append(bt.bufmapLog, BufmapEvent{Seq: seq, Block: tag.Block, Op: "insert", SlotIdx: slotIdx, Gen: gen, Ok: ok})
	bt.insertLogMu.Unlock()
}

// RecordBufmapDelete is the storage.Pool.OnBufmapDelete hook this BTree
// wires when DebugTraceBufmap is set (e.g. `pool.OnBufmapDelete =
// bt.RecordBufmapDelete`). See RecordBufmapInsert's doc comment. A no-op
// when DebugTraceBufmap is false or tag belongs to a different relation.
func (bt *BTree) RecordBufmapDelete(tag storage.BufferTag, slotIdx int32) {
	if !bt.DebugTraceBufmap || tag.Rel != bt.rel {
		return
	}
	bt.insertLogMu.Lock()
	seq := bt.logSeqNext
	bt.logSeqNext++
	bt.bufmapLog = append(bt.bufmapLog, BufmapEvent{Seq: seq, Block: tag.Block, Op: "delete", SlotIdx: slotIdx, Ok: true})
	bt.insertLogMu.Unlock()
}

// BufmapEventsForBlock returns every recorded BufmapEvent (see
// DebugTraceBufmap) for blk, in recorded (true bufmap-lock) order.
// Test/investigation helper.
func (bt *BTree) BufmapEventsForBlock(blk storage.BlockNumber) []BufmapEvent {
	bt.insertLogMu.Lock()
	defer bt.insertLogMu.Unlock()
	var out []BufmapEvent
	for _, e := range bt.bufmapLog {
		if e.Block == blk {
			out = append(out, e)
		}
	}
	return out
}

// CheckBufmapExclusivity scans every recorded BufmapEvent (see
// DebugTraceBufmap) for blk and reports the first point at which two
// DIFFERENT slot indices both hold a live (successful-Insert,
// no-matching-Delete-yet) ownership of the same block's tag at once — a
// direct, ground-truth violation of bufmap's single-owner invariant. Returns
// ok=true (no violation found) or ok=false plus the two conflicting events.
// Test/investigation helper.
func (bt *BTree) CheckBufmapExclusivity(blk storage.BlockNumber) (ok bool, first, second BufmapEvent) {
	events := bt.BufmapEventsForBlock(blk)
	live := map[int32]bool{}
	var liveEvent map[int32]BufmapEvent = map[int32]BufmapEvent{}
	for _, e := range events {
		switch e.Op {
		case "insert":
			if !e.Ok {
				continue
			}
			for slot, isLive := range live {
				if isLive && slot != e.SlotIdx {
					return false, liveEvent[slot], e
				}
			}
			live[e.SlotIdx] = true
			liveEvent[e.SlotIdx] = e
		case "delete":
			live[e.SlotIdx] = false
		}
	}
	return true, BufmapEvent{}, BufmapEvent{}
}

// ContentMuEvent records one full pinW..unpinW hold on a block: the
// pageItems() decoded right after the exclusive content latch was
// acquired (Before) and right before it was released (After), keyed to
// bt's shared Seq counter (see DebugTraceContentMu) so a caller can find
// the exact hold where a previously-present (key,TID) pair is in Before
// but missing from After.
type ContentMuEvent struct {
	Seq    uint64
	Block  storage.BlockNumber
	Before []InsertLogRecord
	After  []InsertLogRecord
}

// recordContentMuLock is called from pinW immediately after s.Lock(),
// while DebugTraceContentMu is armed — it snapshots pageItems() for the
// page about to be mutated and stashes it in contentMuBefore, keyed by
// block, for recordContentMuUnlock to pair with the post-mutation
// snapshot. A no-op when DebugTraceContentMu is false.
func (bt *BTree) recordContentMuLock(blk storage.BlockNumber, page storage.Page) {
	if !bt.DebugTraceContentMu {
		return
	}
	recs := bt.format().snapshotPageItemsAsLog(blk, page)
	if recs == nil {
		return
	}
	bt.insertLogMu.Lock()
	if bt.contentMuBefore == nil {
		bt.contentMuBefore = make(map[storage.BlockNumber][]InsertLogRecord)
	}
	bt.contentMuBefore[blk] = recs
	bt.insertLogMu.Unlock()
}

// recordContentMuUnlock is called from unpinW immediately before
// s.Unlock(), while DebugTraceContentMu is armed — it snapshots
// pageItems() again, pairs it with the matching recordContentMuLock
// snapshot for the same block, and appends a ContentMuEvent. A no-op
// when DebugTraceContentMu is false or no matching "before" snapshot was
// recorded (e.g. pageItems() failed to decode at lock time).
func (bt *BTree) recordContentMuUnlock(blk storage.BlockNumber, page storage.Page) {
	if !bt.DebugTraceContentMu {
		return
	}
	recs := bt.format().snapshotPageItemsAsLog(blk, page)
	bt.insertLogMu.Lock()
	before, ok := bt.contentMuBefore[blk]
	if ok {
		delete(bt.contentMuBefore, blk)
		seq := bt.logSeqNext
		bt.logSeqNext++
		bt.contentMuLog = append(bt.contentMuLog, ContentMuEvent{Seq: seq, Block: blk, Before: before, After: recs})
	}
	bt.insertLogMu.Unlock()
}

// snapshotPageItemsAsLog decodes pageItems() and converts it to the
// []InsertLogRecord shape shared by insertLog/rewriteLog/flushLog/
// reloadLog/contentMuLog so RewriteSnapshotHasTID and the other existing
// diagnostic helpers work unchanged against a ContentMuEvent. Returns nil
// (not an error) on decode failure, matching RecordFlushSnapshot/
// RecordReloadSnapshot's best-effort behavior — this is debug
// instrumentation, not a correctness path.
func (f indexFormat) snapshotPageItemsAsLog(blk storage.BlockNumber, page storage.Page) []InsertLogRecord {
	items, err := f.pageItems(page)
	if err != nil {
		return nil
	}
	recs := make([]InsertLogRecord, len(items))
	for i, it := range items {
		recs[i] = InsertLogRecord{Block: blk, LineIdx: i, Key: append([]byte(nil), it.key...), Ptr: it.ptr}
	}
	return recs
}

// ContentMuRecordsForBlock returns every recorded ContentMuEvent (see
// DebugTraceContentMu) for blk, in recorded order. Test/investigation
// helper.
func (bt *BTree) ContentMuRecordsForBlock(blk storage.BlockNumber) []ContentMuEvent {
	bt.insertLogMu.Lock()
	defer bt.insertLogMu.Unlock()
	var out []ContentMuEvent
	for _, e := range bt.contentMuLog {
		if e.Block == blk {
			out = append(out, e)
		}
	}
	return out
}

// pinNewOrRecycled (M0055-0005 Phase D) returns a writable slot
// for a fresh page allocation, preferring a recycled block from
// the free list before extending the file. The page bytes are
// re-initialised so the caller sees a clean page (matching the
// post-PinNew contract).
//
// The returned slot is ALWAYS still content-locked (Lock held, not
// Unlock'd) — the caller must populate the real opaque/header and
// MarkDirty, then Unlock itself. This closes a gap found while
// investigating the recurring nightly "btree: item length mismatch
// keyLen=9 total=37" corruption: the recycled-block branch used to
// zero the page and then Unlock before the caller re-Locked to
// stamp real content, leaving a window where any other writer
// racing to pinW this same (already-tagged, already-reachable-once-
// recycled-block-numbers-get-reused) block could observe and insert
// into the transitional all-zero page, which the split path then
// unconditionally overwrites via initPage — silently discarding that
// writer's insert and leaving the tree structurally inconsistent.
// Keeping the lock held end-to-end across both branches (recycled
// and fresh-PinNew) removes the window entirely.
//
// M0130-S11.5d-3c: a block on the free list is a CANDIDATE, not a guarantee.
// Upstream's `_bt_allocbuf` re-reads each FSM-supplied block and only uses it
// when `BTPageIsRecyclable` holds; a page deleted while some snapshot could
// still be descending to it must stay a tombstone. This mirrors that: pop
// candidates until one is recyclable, put the rest back, and extend the file
// when none is.
func (bt *BTree) pinNewOrRecycled() (*storage.Slot, storage.BlockNumber, error) {
	if slot, blk, ok := bt.popRecyclableBlock(); ok {
		// Re-initialise the page bytes so the recycled slot looks
		// like a fresh PinNew result. The page must be zeroed under
		// the content lock so a concurrent reader never observes a
		// partially-zeroed page (M0118-0130: "btree: item length
		// mismatch keyLen=9 total=37"). popRecyclableBlock already
		// returns the slot content-locked (it had to read the page to
		// judge recyclability), and the lock is intentionally NOT
		// released here — see the function doc.
		page := slot.Page()
		for i := range page {
			page[i] = 0
		}
		// Caller will write opaque/header before MarkDirty + Unlock.
		return slot, blk, nil
	}
	return bt.pinNewLocked()
}

// pinNewLocked wraps storage.Pool.PinNew so its result matches
// pinNewOrRecycled's locked-return contract: Pool.PinNew itself
// returns an already-unlocked, already-publicly-pinnable slot (its
// tag is inserted into the buffer map before the caller ever sees
// it), so without this, a fresh (non-recycled) allocation would
// reopen the exact same populate-before-lock gap the recycled branch
// closes.
func (bt *BTree) pinNewLocked() (*storage.Slot, storage.BlockNumber, error) {
	slot, blk, err := bt.pool.PinNew(bt.rel)
	if err != nil {
		return nil, storage.InvalidBlockNumber, err
	}
	slot.Lock()
	return slot, blk, nil
}

// recycleBlock (M0055-0005 Phase D) marks a block as available
// for reuse by future page allocations on this tree. The block
// must have been unlinked from the tree's logical structure
// before it lands here. Safe for concurrent callers.
func (bt *BTree) recycleBlock(blk storage.BlockNumber) {
	bt.freeListMu.Lock()
	bt.freeList = append(bt.freeList, blk)
	bt.freeListMu.Unlock()
}

// popRecycledBlock (M0055-0005 Phase D) returns a recycled
// block number if one is available, or (0, false) when the free
// list is empty. The caller is responsible for re-initialising
// the block's page bytes before reuse.
func (bt *BTree) popRecycledBlock() (storage.BlockNumber, bool) {
	bt.freeListMu.Lock()
	defer bt.freeListMu.Unlock()
	if len(bt.freeList) == 0 {
		return 0, false
	}
	n := len(bt.freeList) - 1
	blk := bt.freeList[n]
	bt.freeList = bt.freeList[:n]
	return blk, true
}

// popRecyclableBlock (M0130-S11.5d-3c) returns a pinned, content-LOCKED slot
// for a free-list block whose page satisfies PGPageIsRecyclable, i.e. whose
// deletion is old enough that no in-flight scan can still hold a downlink to
// it. It is upstream's `_bt_allocbuf` loop (nbtpage.c:875-975), which likewise
// treats an FSM-supplied block as a candidate and falls through to extending
// the relation when none passes.
//
// Blocks that are not yet recyclable go BACK on the free list — they are
// tombstones, not garbage, and a later allocation (by which time the horizon
// has advanced) will take them. A block that cannot be pinned is dropped, as
// before: it is unreachable from the tree, so leaking it is the safe outcome.
func (bt *BTree) popRecyclableBlock() (*storage.Slot, storage.BlockNumber, bool) {
	oldestVisible, gated := bt.recycleHorizon()
	var keep []storage.BlockNumber
	defer func() {
		if len(keep) > 0 {
			bt.freeListMu.Lock()
			bt.freeList = append(bt.freeList, keep...)
			bt.freeListMu.Unlock()
		}
	}()
	for {
		blk, ok := bt.popRecycledBlock()
		if !ok {
			return nil, storage.InvalidBlockNumber, false
		}
		slot, err := bt.pool.Pin(storage.BufferTag{Rel: bt.rel, Block: blk})
		if err != nil {
			continue
		}
		slot.Lock()
		// Without a horizon source the pre-S11.5d-3c contract stands: the
		// free list is authoritative and the page is not consulted at all.
		// (Legacy non-WAL deletion paths stamp no safexid, and every unit
		// test that builds a bare pool lands here.)
		if !gated || PGPageIsRecyclable(slot.Page(), oldestVisible) {
			return slot, blk, true
		}
		slot.Unlock()
		bt.pool.Unpin(slot)
		keep = append(keep, blk)
	}
}

// recycleHorizon reads the GlobalVisCheckRemovableFullXid boundary from the
// pool's configured source. `gated` is false when no source is wired, in which
// case deletion stamps safexid 0 and every free-list block recycles at once.
func (bt *BTree) recycleHorizon() (oldestVisible uint64, gated bool) {
	fn := bt.pool.BtreeRecycleHorizon()
	if fn == nil {
		return 0, false
	}
	_, oldestVisible = fn()
	return oldestVisible, true
}

// nextSafeXid is upstream's `ReadNextFullTransactionId()` at the point
// `_bt_unlink_halfdead_page` stamps BTDeletedPageData.safexid (M0130-S11.5d-3c).
// Returns 0 — "recyclable immediately" — when no horizon source is wired.
func (bt *BTree) nextSafeXid() uint64 {
	fn := bt.pool.BtreeRecycleHorizon()
	if fn == nil {
		return 0
	}
	next, _ := fn()
	return next
}

// RecycledPageCount returns the number of pages currently in the
// recycle free list. Used by tests and the M0055-0007 report.
func (bt *BTree) RecycledPageCount() int {
	bt.freeListMu.Lock()
	defer bt.freeListMu.Unlock()
	return len(bt.freeList)
}

// BTreeStats are the per-tree counters surfaced by `(*BTree).Stats`
// for benchmarks and regression tests. The counters are best-effort
// (incremented from the steady-state insert/split path) and are
// cleared by `(*BTree).ResetStats`. (M0055-0001.)
type BTreeStats struct {
	Inserts uint64 // total `Insert` calls
	Splits  uint64 // total leaf+internal page splits
}

// btreeStatsCounters is the on-tree storage backing BTreeStats.
// Each counter is a per-P sharded stats.Counter so the Insert /
// split hot paths bump local shards without cross-core cache-line
// invalidation. (M0107-0008 loop 7.)
type btreeStatsCounters struct {
	// Backing storage for BTreeStats using plain atomics.
	// Per-P sharding via stats.Counter (M0107-0008 loop 7) was reverted
	// because btree.Open is called per-statement — each call allocates a
	// fresh BTree struct, so sharding provides zero cross-goroutine
	// contention benefit while growing sizeof(BTree) by 32 KiB. That
	// 32 KiB per open × thousands of opens per second exhausted WSL2's
	// virtual address space under pgbench SU workloads.
	inserts atomic.Uint64
	splits  atomic.Uint64
}

// Stats returns a snapshot of the BTree's write-path counters.
// Snapshot is best-effort — concurrent inserts may make the
// returned numbers stale by the time the caller reads them.
func (bt *BTree) Stats() BTreeStats {
	return BTreeStats{
		Inserts: bt.stats.inserts.Load(),
		Splits:  bt.stats.splits.Load(),
	}
}

// ResetStats clears the BTree's write-path counters.
func (bt *BTree) ResetStats() {
	bt.stats.inserts.Store(0)
	bt.stats.splits.Store(0)
}

// LogSplitFunc emits the atomic page-split WAL record described in
// docs/design/0002-0002-btree-concurrency.md Landing 3a and
// returns the record's end LSN. nil means "no WAL writer wired";
// the btree falls back to the per-page FPI emitted by
// Pool.MarkDirty, which is correct under the limited
// crash-consistency contract (split atomicity is best-effort
// without this hook).
//
// On a non-rightmost split the page that used to be left's right
// sibling is relinked (btpo_prev → rightBlk) under the same record;
// callers pass it as sibBlk with its post-relink image as sibPage.
// On a rightmost split sibBlk is storage.InvalidBlockNumber and
// sibPage is nil.
//
// childBlk (M0130-S11.5b-3) is upstream's backup block 3: on an INTERNAL split
// it is the page one level down whose BTIncompleteSplit flag this insertion
// finishes — cleared by the caller in the same critical section, exactly as
// _bt_split does — so the record can describe the clear too. It is
// storage.InvalidBlockNumber on a leaf split, where upstream has no cbuf.
//
// prePage and newItem (M0130-S11.5b-2) are the split page as it stood BEFORE
// the rewrite and the raw item whose insertion caused the split. They exist so
// the record can describe the left half incrementally — "the pre-split items up
// to here, with this one spliced in" — instead of shipping a page image. Both
// nil is legal and means "log the image".
type LogSplitFunc func(rel storage.RelFileNode, leftBlk, rightBlk storage.BlockNumber, prePage, leftPage, rightPage storage.Page, newItem []byte, sibBlk storage.BlockNumber, sibPage storage.Page, childBlk storage.BlockNumber, images ...storage.Page) (storage.LSN, error)

// Options carries optional dependencies for Open/Create. The zero
// value works for tests and callers that don't need WAL-backed
// split atomicity.
type Options struct {
	// LogSplit, when non-nil, is invoked on every page split to
	// emit one atomic BtreeSplit WAL record covering both pages.
	LogSplit LogSplitFunc
	// CreateXID is the creating transaction's xid, stamped onto the
	// block-0 smgr-create WAL record when the index relfile is created
	// (A9). Zero for non-transactional/bootstrap builds.
	CreateXID storage.TransactionID
	// KeyDesc is the index's key descriptor (M0130-S11.4 slice 3b-2c-i),
	// built from the catalog by internal/executor's buildPGIndexKeyDesc.
	// nil — every caller today — means goopg's opaque order-preserving key
	// encoding compared bytewise, which is what the current writers emit.
	// Supplying one switches the tree to `_bt_compare` over PG binary
	// datums and REQUIRES the tuple-shaped key operands 3b-2c-ii writes.
	KeyDesc *PGIndexKeyDesc
	// NoDedup makes an index without posting lists. Only for making one: an
	// existing index says so in its metapage.
	NoDedup bool
	// DeadTIDs, when non-nil, enables the split-path dead-entry purge
	// (dead_purge.go). The executor supplies a heap-verified filter; leaving
	// it nil keeps the pre-existing behaviour exactly.
	DeadTIDs DeadTIDFilter
	// Distinct says that the entries of a bulk build come from SortBulkEntries
	// and that no two of them have the same key.
	Distinct bool
}

// Open returns a handle to an existing B-tree on rel. Validates the
// metapage; returns ErrNotABTree if the magic doesn't match.
//
// The split-WAL hook (Landing 3a) is pulled from
// `pool.LogBtreeSplit()`. Callers that need to override (tests,
// future independent WAL streams) can use OpenWithOptions.
func Open(pool *storage.Pool, rel storage.RelFileNode) (*BTree, error) {
	return OpenWithOptions(pool, rel, Options{LogSplit: adaptPoolLogSplit(pool)})
}

// OpenWithOptions is the wired-up Open variant.
func OpenWithOptions(pool *storage.Pool, rel storage.RelFileNode, opts Options) (*BTree, error) {
	bt := &BTree{pool: pool, rel: rel, logSplit: opts.LogSplit, keyFmt: indexFormat{desc: opts.KeyDesc}, deadTIDs: opts.DeadTIDs}
	meta, err := bt.readMeta()
	if err != nil {
		return nil, err
	}
	// _bt_getmeta's acceptance test: the magic must match exactly, and the
	// version must lie in [BTREE_MIN_VERSION, BTREE_VERSION]. goopg only ever
	// writes BTREE_VERSION, but accepting the older versions the oracle
	// accepts keeps Open from rejecting an index a real PG built.
	if meta.Magic != BTreeMagicPG || meta.Version < BTreeMinVersionPG || meta.Version > BTreeVersionPG {
		return nil, ErrNotABTree
	}
	bt.keyFmt.noDedup = !meta.AllEqualImage
	return bt, nil
}

// Create initializes a new B-tree on rel. The relation must be empty.
// Allocates the metapage and the initial leaf-as-root page.
func Create(pool *storage.Pool, rel storage.RelFileNode) (*BTree, error) {
	return CreateWithOptions(pool, rel, Options{LogSplit: adaptPoolLogSplit(pool)})
}

// CreateWithXID is Create with the creating transaction's xid stamped onto the
// index relfile's smgr-create WAL record (A9). Callers in a DDL transaction
// (CREATE INDEX) pass ctx.Tx.XID.
func CreateWithXID(pool *storage.Pool, rel storage.RelFileNode, xid storage.TransactionID) (*BTree, error) {
	return CreateWithOptions(pool, rel, Options{LogSplit: adaptPoolLogSplit(pool), CreateXID: xid})
}

// PoolLogSplit returns the pool's split-WAL hook in btree's LogSplitFunc
// shape, or nil when no hook is wired. It is what Open/Create install by
// default; it is exported for callers that must assemble an Options value
// themselves and still want the standard hook — internal/executor's
// indexBTreeOptions, which adds the index key descriptor (M0130-S11.4 slice
// 3b-2c-ii-A) and would otherwise silently drop split WAL logging.
func PoolLogSplit(pool *storage.Pool) LogSplitFunc { return adaptPoolLogSplit(pool) }

// adaptPoolLogSplit returns the pool's split-WAL hook in btree's
// LogSplitFunc shape, or nil when no hook is wired (tests etc.).
func adaptPoolLogSplit(pool *storage.Pool) LogSplitFunc {
	hook := pool.LogBtreeSplit()
	if hook == nil {
		return nil
	}
	return func(rel storage.RelFileNode, leftBlk, rightBlk storage.BlockNumber, prePage, leftPage, rightPage storage.Page, newItem []byte, sibBlk storage.BlockNumber, sibPage storage.Page, childBlk storage.BlockNumber, images ...storage.Page) (storage.LSN, error) {
		return hook(rel, leftBlk, rightBlk, prePage, leftPage, rightPage, newItem, sibBlk, sibPage, childBlk, images...)
	}
}

// CreateWithOptions is the wired-up Create variant.
func CreateWithOptions(pool *storage.Pool, rel storage.RelFileNode, opts Options) (*BTree, error) {
	bt := &BTree{pool: pool, rel: rel, logSplit: opts.LogSplit, keyFmt: indexFormat{desc: opts.KeyDesc, noDedup: opts.NoDedup}, deadTIDs: opts.DeadTIDs}

	// Ensure the relation file starts at block 0 (see
	// BulkCreateWithOptions for rationale).
	mgr := pool.Manager()
	if err := mgr.TruncateRelation(rel); err != nil {
		return nil, fmt.Errorf("btree: truncate relation: %w", err)
	}
	pool.InvalidateRel(rel)

	// Block 0: metapage. A9: this creates the index relfile — pass the
	// creating xid so its smgr-create WAL record is PG-faithful.
	metaSlot, metaBlk, err := pool.PinNewWithXID(rel, opts.CreateXID)
	if err != nil {
		return nil, err
	}
	if metaBlk != MetaBlock {
		pool.Unpin(metaSlot)
		return nil, fmt.Errorf("btree: expected meta at block 0, got %d", metaBlk)
	}

	// Block 1: root, also the only leaf.
	rootSlot, rootBlk, err := pool.PinNew(rel)
	if err != nil {
		pool.Unpin(metaSlot)
		return nil, err
	}
	if rootBlk != rootStart {
		pool.Unpin(metaSlot)
		pool.Unpin(rootSlot)
		return nil, fmt.Errorf("btree: expected root at block 1, got %d", rootBlk)
	}

	// Initialise the root page as a leaf.
	rootSlot.Lock()
	initPage(rootSlot.Page(), BTPageOpaque{
		Prev:  storage.InvalidBlockNumber,
		Next:  storage.InvalidBlockNumber,
		Level: 0,
		Flags: BTLeaf | BTRoot,
	})
	if err := bt.markDirtyWithPageRecord(rootSlot, rootBlk); err != nil {
		rootSlot.Unlock()
		pool.Unpin(rootSlot)
		pool.Unpin(metaSlot)
		return nil, err
	}
	rootSlot.Unlock()

	// Initialise the metapage (_bt_initmetapage: BTP_META opaque, the
	// 48-byte BTMetaPageData at PageGetContents, pd_lower advanced past it).
	metaSlot.Lock()
	if err := bt.initMetaPage(metaSlot.Page(), rootBlk, 0); err != nil {
		metaSlot.Unlock()
		pool.Unpin(rootSlot)
		pool.Unpin(metaSlot)
		return nil, err
	}
	if err := bt.markDirtyWithPageRecord(metaSlot, MetaBlock); err != nil {
		metaSlot.Unlock()
		pool.Unpin(rootSlot)
		pool.Unpin(metaSlot)
		return nil, err
	}
	metaSlot.Unlock()

	pool.Unpin(rootSlot)
	pool.Unpin(metaSlot)

	return bt, nil
}

// Errors.
var (
	ErrNotABTree = errors.New("btree: not a B-tree relation")
)

// readMeta loads the metapage under a shared content latch so the
// read sees a torn-byte-free snapshot.
//
// The page is gated on CheckPGBTPage — the oracle's own _bt_checkpage — before
// its bytes are decoded. That turns the one failure mode of the S11.3 format
// break into a clean error: an index file written before the flip has a
// zero-length special area, and its 24-byte payload happens to share the
// magic/version offsets with BTMetaPageData, so without this check it would
// open "successfully" and then decode Root/Level from the wrong bytes.
func (bt *BTree) readMeta() (PGBTMetaPage, error) {
	slot, err := bt.pool.Pin(storage.BufferTag{Rel: bt.rel, Block: MetaBlock})
	if err != nil {
		return PGBTMetaPage{}, err
	}
	slot.RLock()
	err = CheckPGBTPage(slot.Page(), MetaBlock)
	var m PGBTMetaPage
	if err == nil {
		m = ReadPGMetaPage(slot.Page())
	}
	slot.RUnlock()
	bt.pool.Unpin(slot)
	if err != nil {
		return PGBTMetaPage{}, err
	}
	return m, nil
}

// pinR pins a buffer and acquires its shared content latch. Callers
// release it with unpinR. Used on every read of internal/leaf pages
// during descent and scans.
func (bt *BTree) pinR(blk storage.BlockNumber) (*storage.Slot, error) {
	s, err := bt.pool.Pin(storage.BufferTag{Rel: bt.rel, Block: blk})
	if err != nil {
		return nil, err
	}
	s.RLock()
	return s, nil
}

func (bt *BTree) unpinR(s *storage.Slot) {
	s.RUnlock()
	bt.pool.Unpin(s)
}

// pinW pins a buffer and acquires its exclusive content latch.
// Used at every mutation site so concurrent readers (which take
// the shared latch) see a coherent page image. NOTE: this is every
// CALLER-side choke point for this latch, but storage.Pool.pinLoad also
// independently Lock()s/Unlock()s the same per-slot contentMu around its
// own ReadBlock call during a cache-miss reload (bufpool.go
// ~1561-1572) -- see DebugTraceContentMu's doc comment for why that
// distinction mattered to the M-NIGHTLY AI-20260708-064334-001
// investigation.
func (bt *BTree) pinW(blk storage.BlockNumber) (*storage.Slot, error) {
	s, err := bt.pool.Pin(storage.BufferTag{Rel: bt.rel, Block: blk})
	if err != nil {
		return nil, err
	}
	s.Lock()
	bt.recordContentMuLock(blk, s.Page())
	return s, nil
}

func (bt *BTree) unpinW(s *storage.Slot) {
	bt.recordContentMuUnlock(s.Tag().Block, s.Page())
	s.Unlock()
	bt.pool.Unpin(s)
}

// ParseMeta exposes the metapage decode for out-of-package readers (the
// amcheck verify engine) that validate a metapage's magic/version without
// opening the tree. See ParseOpaque for the single-source-of-truth rationale.
func ParseMeta(p storage.Page) PGBTMetaPage { return ReadPGMetaPage(p) }

// initMetaPage is _bt_initmetapage. allequalimage is what _bt_allequalimage
// answered when the index was made (Options.NoDedup); later opens read it here.
func (bt *BTree) initMetaPage(p storage.Page, root storage.BlockNumber, level uint32) error {
	return InitPGMetaPage(p, root, level, !bt.keyFmt.noDedup)
}

// markDirtyWithPageRecord logs a metadata-page change (metapage, root flag,
// root creation) as an image of the page.
func (bt *BTree) markDirtyWithPageRecord(slot *storage.Slot, blk storage.BlockNumber) error {
	if logPage := bt.pool.LogPageImage(); logPage != nil {
		return bt.pool.MarkDirtyChangeRecord(slot, func() (storage.LSN, error) {
			pageCopy := make(storage.Page, storage.BlockSize)
			copy(pageCopy, slot.Page())
			return logPage(bt.rel, blk, pageCopy)
		})
	}
	bt.pool.MarkDirty(slot)
	return nil
}

// updateRootMeta rewrites the metapage root pointer + level. Callers are
// root creation with the old root latched, and vacuum resetting an empty tree.
func (bt *BTree) updateRootMeta(root storage.BlockNumber, level uint32) error {
	slot, err := bt.pinW(MetaBlock)
	if err != nil {
		return err
	}
	m := ReadPGMetaPage(slot.Page())
	m.Root = root
	m.Level = level
	m.FastRoot = root
	m.FastLevel = level
	WritePGMetaPage(slot.Page(), m)
	err = bt.markDirtyWithPageRecord(slot, MetaBlock)
	bt.unpinW(slot)
	if err != nil {
		return err
	}
	return nil
}

// pageItems lists every item on a page in slot order.
// pageItemsWithDead is pageItems WITHOUT the ItemIDDead skip: it returns
// every item (posting lists expanded) plus a parallel dead flag per
// returned element. VACUUM is the one consumer that must SEE dead-marked
// entries — skipping them there would leave a marked entry out of the
// kept-items WAL rewrite while the heap side reclaims its TID; a crash
// then replays the entry back as Normal pointing at a recycled heap slot
// (C3-S1 review MUST-FIX 1). PG's btbulkdelete likewise deletes by TID
// regardless of LP_DEAD.
func (f indexFormat) pageItemsWithDead(p storage.Page) ([]item, []bool, error) {
	count, err := PGDataItemCount(p)
	if err != nil {
		return nil, nil, err
	}
	out := make([]item, 0, count)
	dead := make([]bool, 0, count)
	for slot := uint16(1); slot <= uint16(count); slot++ {
		isDead, derr := pgItemIsDead(p, slot)
		if derr != nil {
			return nil, nil, derr
		}
		raw, err := pgGetItemRawAllowDead(p, slot)
		if err != nil {
			return nil, nil, err
		}
		if isPostingRaw(raw) {
			its, perr := f.postingItems(raw)
			if perr != nil {
				maybeDumpPageOnParseErr(p, "pageItemsWithDead: parsePostingRaw")
				return nil, nil, perr
			}
			for _, it := range its {
				out = append(out, it)
				dead = append(dead, isDead)
			}
		} else {
			it, perr := f.parse(raw)
			if perr != nil {
				maybeDumpPageOnParseErr(p, "pageItemsWithDead: parseItem")
				return nil, nil, perr
			}
			out = append(out, it)
			dead = append(dead, isDead)
		}
	}
	return out, dead, nil
}

func (f indexFormat) pageItems(p storage.Page) ([]item, error) {
	count, err := PGDataItemCount(p)
	if err != nil {
		return nil, err
	}
	out := make([]item, 0, count)
	for slot := uint16(1); slot <= uint16(count); slot++ {
		if dead, derr := pgItemIsDead(p, slot); derr == nil && dead {
			// C3-S1: ItemIDDead entries are invisible to every reader —
			// the referenced heap tuple is dead to all snapshots and the
			// entry awaits the pre-split purge / VACUUM.
			continue
		}
		raw, err := pgGetItemRaw(p, slot)
		if err != nil {
			return nil, err
		}
		// Posting-list items (M0047-0003) are expanded to individual
		// (key, TID) pairs so callers like insertItemSorted work correctly.
		if isPostingRaw(raw) {
			its, perr := f.postingItems(raw)
			if perr != nil {
				maybeDumpPageOnParseErr(p, "pageItems: parsePostingRaw")
				return nil, perr
			}
			out = append(out, its...)
		} else {
			it, perr := f.parse(raw)
			if perr != nil {
				maybeDumpPageOnParseErr(p, "pageItems: parseItem")
				return nil, perr
			}
			out = append(out, it)
		}
	}
	return out, nil
}

// PageItemKeys returns the separator/index key of every line pointer on a
// B-tree page, in physical slot order (slot 1..N). Posting-list items
// (M0047-0003), which pack many heap TIDs under a single shared key, contribute
// that one key exactly once: callers that verify on-disk key ordering (amcheck's
// item-order / high-key invariants) compare the stored separator keys, not the
// expanded (key, TID) pairs that pageItems materialises. It returns an error if
// any line pointer cannot be decoded, so a structurally damaged page surfaces
// to the caller rather than producing a misleading key sequence.
//
// This is exported so the amcheck verification engine (internal/amcheck) decodes
// keys through the canonical on-disk reader here instead of re-implementing the
// item layout — the same single-source-of-truth discipline as ParseMeta /
// ParseOpaque (the inline 2-byte-length key layout is a v3->v4 drift hazard).
func (fm IndexFormat) PageItemKeys(p storage.Page) ([][]byte, error) {
	count, err := PGDataItemCount(p)
	if err != nil {
		return nil, err
	}
	out := make([][]byte, 0, count)
	for slot := uint16(1); slot <= uint16(count); slot++ {
		if dead, derr := pgItemIsDead(p, slot); derr == nil && dead {
			// C3-S1: ItemIDDead entries are invisible to every reader —
			// the referenced heap tuple is dead to all snapshots and the
			// entry awaits the pre-split purge / VACUUM.
			continue
		}
		raw, err := pgGetItemRaw(p, slot)
		if err != nil {
			return nil, err
		}
		if isPostingRaw(raw) {
			key, _, perr := fm.f.parsePostingRaw(raw)
			if perr != nil {
				maybeDumpPageOnParseErr(p, "PageItemKeys: parsePostingRaw")
				return nil, perr
			}
			out = append(out, key)
		} else {
			it, perr := fm.f.parse(raw)
			if perr != nil {
				maybeDumpPageOnParseErr(p, "PageItemKeys: parseItem")
				return nil, perr
			}
			out = append(out, it.key)
		}
	}
	return out, nil
}

// LeafEntry is one (index key, heap TID) pair on a B-tree leaf page: the key
// and the heap location it points to. Posting-list items (M0047-0003) — which
// pack many heap TIDs under one shared key — are expanded to one LeafEntry per
// TID, so the entries returned here are the "plain" tuples upstream amcheck
// fingerprints for heapallindexed verification (verify_nbtree.c's
// bt_posting_plain_tuple expansion).
type LeafEntry struct {
	Key []byte
	TID storage.ItemPointer
}

// PageLeafEntries returns every (key, heap TID) entry on a B-tree leaf page, in
// physical slot order (slot 1..N), expanding each posting-list item to one
// entry per TID. It returns an error if any line pointer cannot be decoded, so a
// structurally damaged leaf page surfaces to the caller rather than yielding a
// misleading entry set.
//
// Exported, like PageItemKeys / PageDownlinks, so amcheck's heapallindexed
// checker (internal/amcheck.VerifyBtreeHeapAllIndexed) fingerprints the leaf
// entries through the canonical on-disk reader here instead of re-deriving the
// inline IndexTupleData item layout — the same single-source-of-truth discipline
// that guards against the v3->v4 layout drift. Unlike PageItemKeys (which
// collapses a posting item to its one separator key for the item-order tier),
// this expands posting items because heapallindexed fingerprints every heap TID
// the index references.
func (fm IndexFormat) PageLeafEntries(p storage.Page) ([]LeafEntry, error) {
	items, err := fm.PageLeafItems(p)
	if err != nil {
		return nil, err
	}
	out := make([]LeafEntry, 0, len(items))
	for _, it := range items {
		out = append(out, LeafEntry{Key: it.Key, TID: it.TID})
	}
	return out, nil
}

// LeafItem is PageLeafEntries' (key, heap TID) pair plus the on-page location
// it was read from: the line-pointer Slot and, for a posting-list item, the
// position of this TID within the posting list (PostingIndex; -1 for a plain
// item). Upstream amcheck's uniqueness tier reports exactly these coordinates
// in its errdetail — `Index tid=(blk,off) posting N and tid=(...) …`,
// verify_nbtree.c's bt_report_duplicate — which the collapsed LeafEntry shape
// cannot express. M0119-0006.
// Slot is the PHYSICAL line-pointer offset, not the data-item index: upstream
// reports the on-page offset number, and since S11.2b the two differ by one on
// a non-rightmost page (P_HIKEY occupies offset 1).
type LeafItem struct {
	Key          []byte
	TID          storage.ItemPointer
	Slot         uint16
	PostingIndex int
}

// PageLeafItems returns every (key, heap TID) entry on a B-tree leaf page in
// physical slot order, expanding posting-list items to one entry per TID and
// retaining each entry's slot / posting position (see LeafItem).
//
// PageLeafEntries is a thin projection of this reader, so the two never drift
// apart on the ItemIDDead skip or the posting-list expansion rule — the
// sibling-paths-must-agree discipline that guards the on-disk item layout.
func (fm IndexFormat) PageLeafItems(p storage.Page) ([]LeafItem, error) {
	count, err := PGDataItemCount(p)
	if err != nil {
		return nil, err
	}
	out := make([]LeafItem, 0, count)
	for slot := uint16(1); slot <= uint16(count); slot++ {
		if dead, derr := pgItemIsDead(p, slot); derr == nil && dead {
			// C3-S1: ItemIDDead entries are invisible to every reader —
			// the referenced heap tuple is dead to all snapshots and the
			// entry awaits the pre-split purge / VACUUM.
			continue
		}
		raw, err := pgGetItemRaw(p, slot)
		if err != nil {
			return nil, err
		}
		if isPostingRaw(raw) {
			its, perr := fm.f.postingItems(raw)
			if perr != nil {
				maybeDumpPageOnParseErr(p, "PageLeafItems: parsePostingRaw")
				return nil, perr
			}
			for i, it := range its {
				out = append(out, LeafItem{Key: it.key, TID: it.ptr, Slot: pgDataSlot(p, slot), PostingIndex: i})
			}
		} else {
			it, perr := fm.f.parse(raw)
			if perr != nil {
				maybeDumpPageOnParseErr(p, "PageLeafItems: parseItem")
				return nil, perr
			}
			out = append(out, LeafItem{Key: it.key, TID: it.ptr, Slot: pgDataSlot(p, slot), PostingIndex: -1})
		}
	}
	return out, nil
}

// Downlink is one (separator key, child block) entry on an internal B-tree
// page: the key routes a search to the child block it precedes. By v0
// convention the leftmost item's key is empty (negative infinity), so its
// child is the subtree that holds everything below the next separator.
type Downlink struct {
	Key   []byte
	Child storage.BlockNumber
}

// PageDownlinks returns the (separator key, child block) downlink entries of an
// internal B-tree page, in physical slot order (slot 1..N). Internal pages never
// carry posting-list items (those are leaf-only, M0047-0003), so each line
// pointer decodes to exactly one downlink whose pointer Block is the child page.
// It returns an error if any line pointer cannot be decoded, so a structurally
// damaged internal page surfaces to the caller rather than yielding misleading
// downlinks.
//
// Exported, like PageItemKeys, so amcheck's cross-level checker
// (internal/amcheck.VerifyBtreeParentDownlinks) follows each parent downlink to
// its child through the canonical on-disk reader here instead of re-deriving the
// inline IndexTupleData item layout — the same single-source-of-truth
// discipline that guards against the v3->v4 layout drift.
func (fm IndexFormat) PageDownlinks(p storage.Page) ([]Downlink, error) {
	count, err := PGDataItemCount(p)
	if err != nil {
		return nil, err
	}
	out := make([]Downlink, 0, count)
	for slot := uint16(1); slot <= uint16(count); slot++ {
		if dead, derr := pgItemIsDead(p, slot); derr == nil && dead {
			// C3-S1: ItemIDDead entries are invisible to every reader —
			// the referenced heap tuple is dead to all snapshots and the
			// entry awaits the pre-split purge / VACUUM.
			continue
		}
		raw, err := pgGetItemRaw(p, slot)
		if err != nil {
			return nil, err
		}
		it, perr := fm.f.parse(raw)
		if perr != nil {
			maybeDumpPageOnParseErr(p, "PageDownlinks: parseItem")
			return nil, perr
		}
		out = append(out, Downlink{Key: it.key, Child: it.ptr.Block})
	}
	return out, nil
}

// findChildBlock returns the block number of the child to descend into
// for `key` from the items on an internal page. Items are sorted by key;
// the entry to descend into is the rightmost item whose key ≤ search
// key. By v0 convention the leftmost internal item carries the empty
// key (lowest possible), so the search is well-defined for the first
// child too.
func findChildBlock(f indexFormat, items []item, key []byte) storage.BlockNumber {
	idx := sort.Search(len(items), func(i int) bool {
		return f.compare(items[i].key, key) > 0
	})
	if idx == 0 {
		// All items are > key; descend through the first item anyway
		// (for v0 the leftmost item has empty key, making this a
		// theoretical-only branch; we still pick items[0] so an
		// off-by-one doesn't crash).
		return items[0].ptr.Block
	}
	return items[idx-1].ptr.Block
}

// findChildBlockDirect binary-searches an internal B-tree page for the
// child block to descend into for `key`, without decoding all items
// first.  Replaces the pageItems + findChildBlock pair (which allocated
// a slice of all items on every descent).  M0027-0001.
//
// firstEqual takes the last item below key instead, for a scan that starts at
// the first of the entries equal to key. Several items can equal it: the keys of
// the blob format have no heap TID, so each page that a group of duplicates fills
// has the same separator. In the tuple format the search key's TID is below all.
func findChildBlockDirect(f indexFormat, p storage.Page, key []byte, nextKey, firstEqual bool) (storage.BlockNumber, error) {
	count, err := PGDataItemCount(p)
	if err != nil {
		return 0, err
	}
	if count == 0 {
		return 0, fmt.Errorf("btree: empty internal page")
	}
	// Binary search across line pointers (none for an empty key; below).
	n := count
	searchN := n
	if len(key) == 0 {
		searchN = 0
	}
	pp, err := newPageProbe(p)
	if err != nil {
		return 0, err
	}
	tuple := f.tupleKeys()
	idx := sort.Search(searchN, func(i int) bool {
		// C3-S1: dead items keep ordering bytes. NoCopy (M0146-0088): the
		// page is latched for the whole call and the probe only compares.
		raw, err := pp.rawAllowDead(uint16(i + 1))
		if err != nil {
			return true // will surface at the final error check
		}
		// C28: in the tuple format the probe compares raw in place.
		k := raw
		if tuple {
			if !probeTupleOK(raw) {
				return true
			}
		} else {
			it, err := f.parseNoCopy(raw)
			if err != nil {
				return true
			}
			k = it.key
		}
		if nextKey {
			// _bt_binsrch with nextkey: the first item past every key the
			// bound names (compareHigh), so an exclusive bound descends to
			// the END of its equal-prefix group, not its start.
			return f.compareHigh(k, key) > 0
		}
		if firstEqual {
			return f.compare(k, key) >= 0
		}
		return f.compare(k, key) > 0
	})
	// An empty key is minus infinity — the descent of a scan with no lower
	// bound, as PG's _bt_endpoint descends to the leftmost leaf. Every item
	// orders above it, so the search picks the first downlink — after
	// compare built and dropped an error per probe for a key too short to be
	// a tuple (M0122-0012 slice 77). Take it directly.
	if len(key) == 0 {
		idx = 0
	} else if idx >= n {
		// sort.Search returns [0, n]; idx==n means all items ≤ key.
		idx = n - 1
	} else if idx > 0 {
		// idx is the first item with key > search_key;
		// child is the preceding item (last one ≤ key).
		idx--
	}
	// idx==0 stays 0: first child.
	raw, err := pgGetItemRawAllowDeadNoCopy(p, uint16(idx+1)) // C3-S1; only the child block escapes
	if err != nil {
		return 0, err
	}
	// review/260831 NB-9: parseNoCopy, not parse. Every probe of this binary
	// search used to COPY the probed key out of the page — O(log n) key copies
	// per internal page, on every descent of every index lookup — and the copy
	// was thrown away after one comparison. The page is pinned under a shared
	// content latch for the whole call and only the child block number escapes.
	it, err := f.parseNoCopy(raw)
	if err != nil {
		maybeDumpPageOnParseErr(p, "findChildBlockDirect: parseItem")
		return 0, err
	}
	return it.ptr.Block, nil
}

// descendToLeaf walks from the current root to the leaf containing
// `key`. Each page is read under a shared content latch, and the
// classic Lehman-Yao right-link recovery handles the case where a
// concurrent writer split the page after we picked it: if the
// search key exceeds the page's high key, we follow op.Next and
// retry on the right sibling.
//
// The returned `path` is the chain of internal pages walked
// (root..parent-of-leaf), used by writers to propagate separator
// items up after a split. Readers ignore it.
func (bt *BTree) descendToLeaf(key []byte) (leafBlk storage.BlockNumber, path []storage.BlockNumber, err error) {
	return bt.descend(key, false)
}

// descendForInsert is descendToLeaf for a writer: like _bt_search with
// forupdate set, it finishes every incomplete split it meets on the way down
// (_bt_moveright), so the leaf it returns, and the pages above it, never carry
// BTIncompleteSplit — _bt_insertonpg's precondition.
func (bt *BTree) descendForInsert(key []byte) (leafBlk storage.BlockNumber, path []storage.BlockNumber, err error) {
	return bt.descend(key, true)
}

func (bt *BTree) descend(key []byte, forUpdate bool) (leafBlk storage.BlockNumber, path []storage.BlockNumber, err error) {
	return bt.descendMode(key, forUpdate, false, true, false)
}

// descendToLowerBound descends to the leaf where a scan with lower bound lo
// starts: descendToLeaf for an inclusive bound, and for an exclusive one the
// nextkey descent _bt_first uses for a `>` scan key (nbtsearch.c: nextkey =
// true), which lands after the bound's equal-prefix group. Descending to the
// group's start instead made an exclusive cursor walk — and binary-search —
// every leaf of the group only to skip all of its entries: on TPC-DS Q72 the
// skip scan's past-the-group jumps read ~30 leaves per cursor, 28M leaf
// searches for 0.93M cursors (M0122-0012 slice 41).
//
// The descent stops at the level-1 page and returns its downlink without
// visiting the leaf (stopAboveLeaf). Both callers — rangeScanPosLeaf and the
// ScanCursor — pin the returned block themselves and apply the leaf-level
// steps descendMode would: the P_IGNORE skip and the high-key move-right
// test for lo. Visiting the leaf here as well pinned it twice and ran the
// high-key test twice per descent, where PG's _bt_search hands _bt_first the
// leaf it moved right to and _bt_readpage reads that same buffer: one leaf
// visit per descent. TPC-DS Q72's skip scan pays ~0.86M descents (M0122-0012
// slice 76).
func (bt *BTree) descendToLowerBound(lo []byte, loExclusive bool) (storage.BlockNumber, error) {
	// A scan never walks the path back up, so it is not built.
	leaf, _, err := bt.descendMode(lo, false, loExclusive && lo != nil, false, true)
	return leaf, err
}

// stopAboveLeaf returns the leaf a level-1 page's downlink names without
// pinning it; the caller owns the leaf-level steps (see descendToLowerBound).
// A root that is itself a leaf is still visited and returned. Only a scan needs
// no path.
func (bt *BTree) descendMode(key []byte, forUpdate, nextKey, needPath, stopAboveLeaf bool) (leafBlk storage.BlockNumber, path []storage.BlockNumber, err error) {
	cur, rootLevel, fromCache := bt.cachedRoot()
	if !fromCache {
		if cur, err = bt.readRoot(); err != nil {
			return 0, nil, err
		}
	}
	for {
		slot, err := bt.pinR(cur)
		if err != nil {
			if fromCache {
				// The cached block is unreadable: forget it and start over
				// from the metapage.
				fromCache = false
				bt.rootCache.Store(0)
				if cur, err = bt.readRoot(); err != nil {
					return 0, nil, err
				}
				continue
			}
			return 0, nil, err
		}
		op := readOpaque(slot.Page())
		if fromCache {
			fromCache = false
			if !rootCacheValid(op, rootLevel) {
				bt.unpinR(slot)
				bt.rootCache.Store(0)
				if cur, err = bt.readRoot(); err != nil {
					return 0, nil, err
				}
				continue
			}
		}

		// A split whose parent step never ran (an error in between, or a
		// crash: redo restores the half split) is finished by the next
		// writer to reach its left page, which then re-reads the page.
		if forUpdate && op.HasIncompleteSplit() {
			bt.unpinR(slot)
			if err := bt.finishSplit(cur, path); err != nil {
				return 0, nil, err
			}
			continue
		}

		// _bt_moveright's P_IGNORE arm: the page was unlinked after the
		// level above pointed here; its key range now lives to the right.
		if op.isUnlinked() {
			next := op.Next
			bt.unpinR(slot)
			if next == storage.InvalidBlockNumber {
				return 0, nil, errFellOffEnd
			}
			cur = next
			continue
		}

		// Right-link recovery: a concurrent split may have moved
		// our target keys to the right sibling. Follow op.Next
		// until we land on a page that covers the search key.
		if lowerBoundPastPage(bt.format(), slot.Page(), key, nextKey) {
			next := op.Next
			bt.unpinR(slot)
			cur = next
			continue
		}

		if op.IsLeaf() {
			// M0055-0002-followup-rightmost-cache: if this leaf
			// has no Next pointer it IS the rightmost; refresh
			// the cache. Cheap atomic write, no allocation.
			// The rightmost page's sibling link is P_NONE on disk,
			// which readOpaque translates to InvalidBlockNumber —
			// comparing against 0 was never true, so this cache was
			// never populated and the fast path below was dead code
			// (review/260831-2 NB-4).
			if op.Next == storage.InvalidBlockNumber {
				bt.rightmostLeafBlk.Store(uint64(cur))
			}
			bt.unpinR(slot)
			return cur, path, nil
		}

		// Binary-search the internal page directly, without decoding
		// all items (avoids allocation & linear decode — M0027-0001).
		child, err := findChildBlockDirect(bt.format(), slot.Page(), key, nextKey, !needPath)
		bt.unpinR(slot)
		if err != nil {
			return 0, nil, fmt.Errorf("%w (blk=%d rel=%+v)", err, cur, bt.rel)
		}
		if needPath {
			path = append(path, cur)
		}
		if stopAboveLeaf && op.Level == 1 {
			return child, path, nil
		}
		cur = child
	}
}

// cachedRoot returns the cached root block and level (rootCache), ok=false
// when nothing is cached.
func (bt *BTree) cachedRoot() (storage.BlockNumber, uint32, bool) {
	v := bt.rootCache.Load()
	if v == 0 {
		return 0, 0, false
	}
	return storage.BlockNumber(uint32(v)), uint32(v >> 32), true
}

// readRoot reads the metapage's root and caches it (with its level) for
// later descents.
func (bt *BTree) readRoot() (storage.BlockNumber, error) {
	meta, err := bt.readMeta()
	if err != nil {
		return 0, err
	}
	if meta.Root != MetaBlock {
		bt.rootCache.Store(uint64(meta.Level)<<32 | uint64(uint32(meta.Root)))
	}
	return meta.Root, nil
}

// rootCacheValid is _bt_getroot's check of a cached root: the pinned page is
// live (neither deleted nor half-dead), at the cached level, the only page on
// its level (no left or right sibling) and flagged the root. A root that has
// since split has a right sibling and has dropped BTRoot; a page recycled
// after the root moved fails one of the tests. Requiring the TRUE root, not
// merely PG's fast root, keeps a writer's descent path complete to the top
// (getStackBuf walks it upward after a split).
func rootCacheValid(op BTPageOpaque, level uint32) bool {
	return op.IsRoot() && !op.IsDeleted() && !op.IsHalfDead() && op.Level == level &&
		op.Prev == storage.InvalidBlockNumber && op.Next == storage.InvalidBlockNumber
}

// Insert places (key, ptr) into the leaf where it belongs, splitting
// pages on the way up if needed.
func (bt *BTree) Insert(key []byte, ptr storage.ItemPointer) error {
	bt.stats.inserts.Add(1) // M0055-0001
	it := item{ptr: ptr, key: append([]byte(nil), key...)}

	// _bt_doinsert's 1/3-of-a-page restriction (M0130-S11.4 slice 3b-3d — the
	// rule that replaced goopg's 256-byte MaxHighKeyLen). Upstream checks in
	// _bt_findinsertloc, once the leaf is pinned; goopg has two leaf writers
	// below (tryInsertNoSplit and insertIntoBlock) and the answer does not
	// depend on the page, so the gate sits at the one door they share. The LEAF
	// bound is the tighter one: it leaves room for the tiebreaker heap TID
	// _bt_truncate may append to a separator derived from this row, which is
	// what makes the split path's pivot check and the bulk loader's separator
	// reserve sound.
	if err := CheckPGBTThirdPage(true, MaxAlign(bt.format().bodySize(it.key))); err != nil {
		return err
	}

	// Fast path: no split required. Writers touching different leaves
	// only contend on those page latches, not on a tree-wide mutex.
	if err := bt.tryInsertNoSplit(it); err == nil {
		return nil
	} else if !errors.Is(err, errNeedsSplit) {
		return err
	}

	// Split path: retry from a fresh descent. No tree-wide lock is taken
	// (M0122-0010 gap 8): as in _bt_doinsert, the page latches alone order
	// concurrent splits. A split keeps its left page latched through the
	// parent insert (child before parent), re-finds the parent by downlink
	// (getStackBuf), and lifts a new root with both halves latched; vacuum
	// latches in the same order and re-finds the parent the same way.
	bt.stats.splits.Add(1) // M0055-0001 — counts insert calls that take the split-path retry.

	leafBlk, path, err := bt.descendForInsert(key)
	if err != nil {
		return err
	}
	// No child completes a split here: `it` is a leaf tuple, upstream's isleaf
	// arm, which registers no cbuf (M0130-S11.5b-3).
	return bt.insertIntoBlock(leafBlk, path, it, storage.InvalidBlockNumber, nil)
}

var errNeedsSplit = errors.New("btree: insert needs split")

// testHookAbandonSplit, when set by a test, is asked after every split's
// record is written whether to stop before the parent step; a true answer
// fails the insert with errSplitAbandoned and leaves the split incomplete.
// nil in production.
var testHookAbandonSplit func(level uint32) bool

var errSplitAbandoned = errors.New("btree: split abandoned before its parent step (test hook)")

func (bt *BTree) tryInsertNoSplit(it item) error {
	// M0055-0002-followup-rightmost-cache: try the cached
	// rightmost leaf first. When the new key is ≥ the leaf's
	// highest key (which is true for monotonic / append-shaped
	// inserts), we skip the descent entirely. On a cache miss
	// (key falls before the cached leaf's max, or the leaf was
	// invalidated by a split that bumped Next), fall through to
	// the slow descent path.
	if cached := bt.rightmostLeafBlk.Load(); cached != 0 {
		if ok, err := bt.tryInsertOnCachedRightmost(storage.BlockNumber(cached), it); ok || err != nil {
			return err
		}
	}
	leafBlk, _, err := bt.descendForInsert(it.key)
	if err != nil {
		return err
	}
	slot, err := bt.pinW(leafBlk)
	if err != nil {
		return err
	}
	defer bt.unpinW(slot)

	// The slow path finishes a split left incomplete since the descent, and
	// steps right from a page unlinked since it (insertIntoBlock).
	if op := readOpaque(slot.Page()); op.isUnlinked() || op.HasIncompleteSplit() ||
		keyExceedsHighKey(bt.format(), slot.Page(), it.key) {
		return errNeedsSplit
	}
	if !bt.format().pageHasSpaceFor(slot.Page(), it) {
		return errNeedsSplit
	}

	at, err := bt.insertItemSortedVerified("tryInsertNoSplit", leafBlk, slot.Page(), it)
	if err != nil {
		return errNeedsSplit
	}
	return bt.logInsert(slot, leafBlk, at, it)
}

// logInsert marks the page changed by insertItemSorted and writes the record of
// the insertion. Without a WAL hook (test helpers) the page is only marked.
func (bt *BTree) logInsert(slot *storage.Slot, blk storage.BlockNumber, at insertedAt, it item) error {
	bt.traceInsert(blk, at.slotOfTID(), it)
	logIns := bt.pool.LogBtreeInsert()
	if logIns == nil {
		bt.pool.MarkDirty(slot)
		return nil
	}
	// The item as it was before a posting list split: redo repeats the split.
	itemBytes := bt.format().marshal(it)
	offnum := pgPhysOffnum(slot.Page(), at.lineIdx)
	return bt.pool.MarkDirtyChangeRecordImage(slot, func(image storage.Page) (storage.LSN, error) {
		return logIns(bt.rel, blk, offnum, at.postingOff, itemBytes, image)
	})
}

// insertIntoBlock inserts `it` into the page at blk. If the page
// lacks space, splits it; the resulting separator item is
// recursively inserted into the parent (or a new root is
// created).
//
// All page mutations happen under the per-page exclusive content
// latch so concurrent readers (Search/RangeScan) see either the
// pre-split or post-split state, never an in-between snapshot.
// The split sequence stamps a high key on the left page BEFORE
// dropping its latch — readers that descended to it under shared
// latch will follow the new right-link to find the moved keys.
//
// childBlk (M0130-S11.5b-3) is upstream's `cbuf`: the page one level down whose
// BTIncompleteSplit flag `it` — a separator being pushed up — finishes.
// storage.InvalidBlockNumber for a leaf tuple, which is the only other way in.
// Every internal-page insertion in goopg completes a child split, so this is
// non-Invalid exactly when the pinned page turns out to be internal; the split
// path below both clears the flag and logs the child as backup block 3.
//
// heldChild, when non-nil, is childBlk already pinned and exclusively latched
// by the caller — the left half of the split one level down, kept latched
// across the parent step as _bt_insert_parent keeps buf, so the child is
// always latched before its parent. insertIntoBlock owns it from here and
// releases it once the record that clears its flag is written, or on error.
func (bt *BTree) insertIntoBlock(blk storage.BlockNumber, path []storage.BlockNumber, it item, childBlk storage.BlockNumber, heldChild *storage.Slot) error {
	child := wlatch{bt: bt}
	child.hold(heldChild)
	defer child.release()
	// Lehman-Yao move-right: `blk` was decided by the caller (a fresh
	// descent, or the parent getStackBuf found). No tree-wide lock
	// is held, so a concurrent split — on this handle or another
	// connection's — can move the key range `it` belongs in to blk's
	// right sibling between that decision and this pin (M-NIGHTLY
	// AI-20260709-010336-082: reproduced as a "high key invariant
	// violated" internal-page finding). Detect via the same
	// leaf/internal high-key boundary amcheck enforces and step right
	// instead of inserting out of bounds.
	var slot *storage.Slot
	var op BTPageOpaque
	// held owns `slot`'s exclusive latch for this frame. Every normal exit
	// below still releases through its own held.release() call; this holder
	// exists for the path those calls cannot cover — a PANIC unwinding out of
	// the page-mutation window, which would otherwise strand the latch and
	// wedge the whole cluster (see latch_release.go). release() is idempotent,
	// so the deferred call is a no-op on every normal return.
	held := wlatch{bt: bt}
	defer held.release()
	for {
		var err error
		slot, err = bt.pinW(blk)
		if err != nil {
			return err
		}
		held.hold(slot)
		op = readOpaque(slot.Page())
		if op.isUnlinked() {
			// _bt_moveright's P_IGNORE arm (see isUnlinked).
			next := op.Next
			held.release()
			if next == storage.InvalidBlockNumber {
				return errFellOffEnd
			}
			blk = next
			continue
		}
		if op.HasIncompleteSplit() {
			// _bt_insertonpg never inserts into half of a split: finish it
			// first (_bt_stepright / _bt_moveright), then re-read the page.
			// Finishing latches only this level and above, so a held child
			// below keeps the latch order.
			held.release()
			if err := bt.finishSplit(blk, path); err != nil {
				return err
			}
			continue
		}
		if itemOvershootsHighKey(bt.format(), slot.Page(), op, it.key) {
			next := op.Next
			held.release()
			blk = next
			continue
		}
		break
	}

	// _bt_findinsertloc's "Check 1/3 of a page restriction" (M0130-S11.4 slice
	// 3b-3d — the rule that replaced MaxHighKeyLen). insertIntoBlock serves both
	// levels — a leaf tuple from Insert, a separator from _bt_insert_parent — so
	// the bound comes from the pinned page: a LEAF tuple is charged the tighter
	// BTMaxItemSize, which leaves room for the tiebreaker heap TID _bt_truncate
	// may later append to a separator derived from it, and the pivot that
	// results is charged the looser bound on the level above. Rejecting here is
	// what makes every later size argument sound (the split path's pivot check,
	// the bulk loader's separator reserve).
	if err := CheckPGBTThirdPage(op.Flags&BTLeaf != 0, MaxAlign(bt.format().bodySize(it.key))); err != nil {
		return err
	}

	// Test-only fault injection: fires exactly where insertItemSorted
	// panicked in the wedge (regress suite, 2026-08-06), i.e. with the leaf
	// latch held and the frame mid-mutation.
	if bt.panicBeforeLeafWrite != nil {
		bt.panicBeforeLeafWrite(blk)
	}

	if bt.format().pageHasSpaceFor(slot.Page(), it) {
		at, err := bt.insertItemSortedVerified("insertIntoBlock-nosplit", blk, slot.Page(), it)
		if err != nil {
			// pageHasSpaceFor and PageInsertItemRawAt disagreed
			// (root-0040), or the page has to be rewritten
			// (errPostingNeedsRewrite). Fall through to the split path instead
			// of panicking — the space budget is restated from a
			// single source (itemEncodedSize), but a residual
			// disagreement must not strand the latch.
		} else {
			if childBlk != storage.InvalidBlockNumber && !op.IsLeaf() {
				// A downlink into an internal page finishes the child's
				// split: clear its flag in the same record
				// (_bt_insertonpg, XLOG_BTREE_INSERT_UPPER).
				bt.traceInsert(blk, at.lineIdx, it)
				derr := bt.insertUpperFinishChild(slot, blk, at.lineIdx, it, childBlk, child.take())
				held.release()
				return derr
			}
			derr := bt.logInsert(slot, blk, at, it)
			held.release()
			return derr
		}
	}

	// No room: first try to make some (dedup, then the dead-entry purge),
	// and only if that fails split — pin a new right page, redistribute
	// items, stamp the high key, walk up. `op` already holds this page's
	// pre-split opaque header from the move-right loop above.
	// M-NIGHTLY investigation aid (AI-20260708-064334-001, 6th loop):
	// snapshot the two checkpoints that matter for localizing a lost
	// entry — right after pageItems()+appendSorted() (what the rewrite
	// believes is on the page, plus the incoming item) and right after
	// dedupConsolidate() (what it's about to write back). Both are DEEP
	// COPIES of the item-struct slice (not the post-dedup slice itself,
	// which reuses pageItems's backing array via `items[:0]` in-place
	// compaction — holding a live reference into it would read corrupted
	// data once dedupConsolidate runs). Zero cost when DebugTraceInserts
	// is off (traceRewrite no-ops immediately).
	preLineCount, _ := PGDataItemCount(slot.Page())

	allItems, err := bt.format().pageItems(slot.Page())
	if err != nil {
		held.release()
		return err
	}
	allItems = appendSorted(bt.format(), allItems, it)
	var postPageItemsSnap []item
	if bt.DebugTraceInserts {
		postPageItemsSnap = append([]item(nil), allItems...)
	}

	// M0055-0003 Phase B (pre-split dedup compaction): consolidate
	// adjacent same-key items into postings. For duplicate-heavy
	// workloads this reduces split frequency dramatically — the
	// page may fit comfortably in a single leaf after dedup,
	// avoiding the split entirely. We bail back to the no-split
	// path if dedup recovers enough space.
	// dedupConsolidate rewrites in place (out := items[:0]), so keep the
	// EXPANDED list for the dead-entry purge below — it must see one entry per
	// heap TID, before any run has been merged into a posting.
	var expandedItems []item
	if bt.deadTIDs != nil {
		expandedItems = append([]item(nil), allItems...)
	}
	allItems = dedupConsolidate(bt.format(), allItems)
	var postDedupSnap []item
	if bt.DebugTraceInserts {
		postDedupSnap = append([]item(nil), allItems...)
	}
	// The data budget is the whole payload area LESS the high key, which
	// resetPageItems re-installs before any data item goes back on (S11.2b:
	// the separator is a page item now, not opaque-area reserve, so it has to
	// be paid for out of the same budget).
	fits := func(items []item) bool {
		return bt.format().compactFootprint(items)+pageHighKeyFootprint(slot.Page()) <
			pageFreeBudget(slot.Page())+pageOccupied(slot.Page())
	}
	if !fits(allItems) {
		// Dedup alone did not recover the space, so we are about to split.
		// Upstream would first delete dead entries and only then split
		// (_bt_delete_or_dedup_one_page, nbtinsert.c:2683); this is that step,
		// heap-verified like _bt_simpledel_pass so it needs no LP_DEAD hints.
		//
		// It runs HERE, after dedup has already failed, so the heap I/O is paid
		// only when the alternative is a split — and it feeds its survivors
		// back through dedupConsolidate, so purging can never cost a posting
		// list. See docs/design/not_ralph/btree-index-bloat-reclaim/DESIGN.md.
		if survivors, npurged := bt.purgeDeadHeapPointers(expandedItems); npurged > 0 {
			survivors = dedupConsolidate(bt.format(), survivors)
			allItems = survivors
			if bt.DebugTraceInserts {
				postDedupSnap = append([]item(nil), allItems...)
			}
		}
	}
	if fits(allItems) {
		bt.traceRewrite(blk, "dedup-recovery", preLineCount, postPageItemsSnap, postDedupSnap)
		// Re-attempt no-split insert with the dedup'd content.
		// Reset the page and write the dedup'd items back, no
		// split needed — and no right page was allocated for it.
		resetPageItems(slot.Page())
		if err := bt.refillDeduplicated(blk, slot.Page(), allItems); err != nil {
			held.release()
			return err
		}
		// C3-S3 (S2-review blocker fix A): this rewrite SHIFTS SLOT
		// NUMBERS, so it must bump pd_lsn — the deferred kill pass
		// re-verifies leaf identity by LSN equality (D7) and a plain
		// MarkDirty leaves pd_lsn unchanged when an FPI already exists
		// this epoch, letting a stale kill mark the WRONG slot. Route
		// through the logical kept-items record (same emitter VACUUM
		// uses; also fixes the pre-existing unlogged-rewrite crash gap
		// the S1 review noted). Falls back to a page-image record for
		// harnesses without the vacuum hook.
		if opAfter := readOpaque(slot.Page()); opAfter.HasGarbage() {
			// The rewrite dropped every dead-marked item (pageItems skips
			// them) — clear the hint like VacuumIndexPages does (O-C3-5).
			opAfter.Flags &^= BTHasGarbage
			writeOpaque(slot.Page(), opAfter)
		}
		if logVac := bt.pool.LogBtreeVacuum(); logVac != nil {
			// M0130-S11.5c: this rewrite is a dedup CONSOLIDATION, not a
			// deletion — items merged into posting tuples, so no set of
			// deleted offset numbers describes it. Pass none and let the
			// encoder log the page as a full-page image.
			if err := bt.pool.MarkDirtyChangeRecordImage(slot, func(image storage.Page) (storage.LSN, error) {
				return logVac(bt.rel, blk, nil, slot.Page(), nil, nil, image)
			}); err != nil {
				held.release()
				return err
			}
		} else if err := bt.markDirtyWithPageRecord(slot, blk); err != nil {
			held.release()
			return err
		}
		held.release()
		return nil
	}
	bt.traceRewrite(blk, "split", preLineCount, postPageItemsSnap, postDedupSnap)

	// The block that is currently left's right sibling (if any).
	// After the split the new right page is spliced between them, so
	// this sibling's btpo_prev must be relinked from blk to rightBlk
	// (done below, atomically with the split). InvalidBlockNumber
	// here means a rightmost split with no sibling to relink.
	oldNext := op.Next
	// The right page is allocated only now, once dedup and the dead-entry
	// purge have failed to make room: upstream's _bt_findinsertloc runs
	// _bt_delete_or_dedup_one_page (nbtinsert.c:998) before _bt_split
	// allocates the new page (nbtinsert.c:1720). Allocating first and then
	// abandoning the split when dedup made room extended the file for a page
	// nothing linked in, and the page — live, never deleted — failed
	// popRecyclableBlock's recyclability check, so the next split extended
	// again: an insert-built index of 4-way duplicate keys came out 9 times
	// its size with 8 of every 9 leaf blocks empty (M0146-0195).
	// M0055-0005 Phase D: prefer recycled blocks before extending the file.
	rightSlot, rightBlk, err := bt.pinNewOrRecycled()
	if err != nil {
		held.release()
		return err
	}
	// rightSlot is already content-locked by pinNewOrRecycled (its
	// locked-return contract) — no separate Lock() here.

	// The right sibling inherits the original page's high key (or has none,
	// if this was the rightmost page on its level). Read it off the LEFT page
	// before anything is rewritten — after the refill below the left page
	// carries the NEW separator instead.
	inheritedHK, inheritedOK, err := PGHighKeyRaw(slot.Page())
	if err != nil {
		rightSlot.Unlock()
		bt.pool.Unpin(rightSlot)
		held.release()
		return err
	}
	// The right sibling is never the root (the root stays the original blk
	// during a split, until we lift), and it does not inherit the split page's
	// garbage hint: the refill below writes only LIVE items (pageItems skips
	// dead-marked ones), so the hint would be stale-set from birth.
	//
	// M0130-S11.5b pinned this to SplitRightPageOpaque — the header upstream's
	// split REDO builds — so the page the primary writes and the page a replay
	// of the same record builds are byte-identical, which is what lets the
	// split record log this page as content rather than as an image.
	rightOpaque := SplitRightPageOpaque(op.Level, blk, op.Next)
	initPage(rightSlot.Page(), rightOpaque)
	// The high key must land BEFORE any data item: initPage wrote btpo_next,
	// so the page already reports itself non-rightmost and the data-slot
	// wrappers are already biased past P_HIKEY.
	if inheritedOK {
		if err := pgSetHighKeyRaw(rightSlot.Page(), inheritedHK); err != nil {
			rightSlot.Unlock()
			bt.pool.Unpin(rightSlot)
			held.release()
			return err
		}
	}

	// M0055-0002-followup-byte-split: byte-aware split-loc.
	// Pick the entry whose cumulative encoded byte size lands
	// closest to half the total. For fixed-width keys this is
	// equivalent to count-midpoint; for variable-width keys it
	// produces balanced halves in bytes (the on-disk metric the
	// page fill threshold actually cares about).
	// M0134-0177: balance the halves on the COMPACT footprint — what
	// refillDeduplicated will actually write — and refuse the split outright
	// when no cut makes both halves fit, instead of discovering it mid-refill
	// with the page already reset and the latch held (that path panicked out
	// of mustInsertItemSorted). leftBudget is stated before the new separator;
	// compactSplitLoc charges that per candidate, since its size depends on
	// where the cut lands.
	rightBudget := pageDataBudget()
	if inheritedOK {
		const itemIDSize = 4 // matches storage.itemIDSize
		rightBudget -= itemIDSize + MaxAlign(len(inheritedHK))
	}
	// _bt_findsplitloc's strategy (nbtsplitloc.c): fillfactor on a rightmost
	// page, "split after new item" for a localized ascending grouping on any
	// other leaf (M0146-0213), else 50:50.
	rightmost := oldNext == storage.InvalidBlockNumber
	fillMult := splitFillFactorMult(op.IsLeaf(), rightmost)
	exactMid := -1
	if op.IsLeaf() && !rightmost {
		if newIdx := indexOfItem(allItems, it); newIdx > 0 {
			if usemult, ok := bt.format().afterNewItemOff(allItems, newIdx); ok {
				if usemult {
					fillMult = BTreeDefaultFillFactor / 100.0
				} else {
					exactMid = newIdx + 1
				}
			}
		}
	}
	var (
		mid     int
		splitOK bool
	)
	if exactMid > 0 && bt.format().compactSplitAtFits(allItems, pageDataBudget(), rightBudget, exactMid) {
		mid, splitOK = exactMid, true
	} else if op.IsLeaf() && bt.format().desc != nil {
		// _bt_findsplitloc's interval and suffix-truncation penalty choice
		// (M0146-0216). An exact cut that does not fit falls back to 50:50
		// (fillfactormult 0.50, unweighted), as upstream's defensive branch
		// does.
		useMult := fillMult > 0
		mult := fillMult
		if !useMult {
			mult = 0.50
		}
		var hikey []byte
		if inheritedOK {
			hikey = inheritedHK
		}
		mid, splitOK = bt.format().pgFindSplitLoc(allItems, indexOfItem(allItems, it), pageDataBudget(), rightBudget,
			hikey, rightmost, mult, useMult)
	} else if !op.IsLeaf() && bt.format().tupleKeys() {
		// _bt_findsplitloc's internal-page pricing (M0146-0216): no heap-TID
		// allowance on the new high key, and the right half's first item
		// shrinks to a minus-infinity pivot (below).
		mid, splitOK = bt.format().pgFindSplitLocInternal(allItems, indexOfItem(allItems, it), pageDataBudget(), rightBudget, rightmost)
	} else {
		mid, splitOK = bt.format().compactSplitLocFill(allItems, pageDataBudget(), rightBudget, fillMult)
	}
	if !splitOK {
		rightSlot.Unlock()
		bt.pool.Unpin(rightSlot)
		held.release()
		return fmt.Errorf("btree: no split point fits %d entries (%d bytes compacted) into two pages",
			len(allItems), bt.format().compactFootprint(allItems))
	}
	leftItems := allItems[:mid]
	rightItems := allItems[mid:]

	// _bt_split's separator. On a LEAF split it is `_bt_truncate(lastleft,
	// firstright)` — the shortest key that still separates the two halves,
	// with lastleft's heap TID kept as the tiebreaker when no key attribute
	// distinguishes them (M0130-S11.4 slice 3b-3c). On an INTERNAL split the
	// first right item is already a truncated pivot from the leaf split that
	// produced it, and upstream copies it verbatim; truncateSeparator says the
	// same by returning a pivot operand unchanged.
	var lastLeft item
	if len(leftItems) > 0 {
		lastLeft = leftItems[len(leftItems)-1]
	}
	sepKey := bt.format().truncateSeparator(lastLeft, rightItems[0])
	if !op.IsLeaf() && bt.format().tupleKeys() {
		// _bt_split's newfirstdataitem (_bt_pgaddtup): on an internal page
		// the right half's first item keeps its downlink and loses its key —
		// the separator above (the left page's new high key, which the
		// parent downlink also carries) already says where the page starts,
		// so the item is stored as a zero-attribute minus-infinity pivot,
		// exactly as every root's first downlink is (M0146-0216).
		rightItems = append([]item{downlinkItem(nil, rightItems[0].ptr.Block)}, rightItems[1:]...)
	}
	// _bt_check_third_page on the resulting PIVOT (3b-3d). The separator lands
	// on this page at P_HIKEY and a copy of it lands on the parent, so it is
	// charged the internal-level bound — the looser one, which exists exactly to
	// absorb the tiebreaker heap TID truncateSeparator may have just appended.
	// Unreachable unless a leaf item slipped past insertIntoBlock's own gate.
	if err := CheckPGBTThirdPage(false, MaxAlign(bt.format().bodySize(sepKey))); err != nil {
		rightSlot.Unlock()
		bt.pool.Unpin(rightSlot)
		held.release()
		return err
	}

	// Reset left page to empty, then — BEFORE any data item goes back on —
	// stamp the right-link and the new high key: left now covers keys ≤
	// sepKey, the rest live on rightBlk via the right-link (the Lehman-Yao
	// invariant readers rely on). Order is load-bearing since S11.2b: the
	// data-slot wrappers derive P_FIRSTDATAKEY from the page's own btpo_next,
	// so refilling first and relinking afterwards would write every item one
	// slot to the left of where the finished page says its data begins.
	// M0130-S11.5b-2: the split record describes the left half as a cut of the
	// PRE-SPLIT page with the new item spliced in, so the encoder needs that
	// page — this is the last moment it exists. Copied only when a record will
	// actually be emitted; the encoder falls back to a full-page image (and
	// ignores both of these) whenever the description cannot reproduce the page
	// this rewrite is about to write.
	var prePage storage.Page
	var newItemRaw []byte
	if bt.logSplit != nil {
		prePage = append(storage.Page(nil), slot.Page()...)
		newItemRaw = bt.format().marshal(it)
	}

	resetPageItems(slot.Page())
	op.Next = rightBlk
	// A split root is no longer the root: its left half drops BTRoot inside
	// the split, as _bt_split does (lopaque->btpo_flags &= ~BTP_ROOT), and the
	// new root is published by createNewRoot while both halves stay latched.
	wasRoot := op.IsRoot()
	op.Flags &^= BTRoot
	// M0055-0004-followup-finish-split: mark the LEFT page as
	// incomplete-split before releasing latches. Cleared after
	// the parent downlink insert succeeds. Crash-replay leaves
	// the flag set so a subsequent writer descending to this
	// page runs finishSplit before inserting (the protocol's
	// resume guarantee).
	op.Flags |= BTIncompleteSplit
	writeOpaque(slot.Page(), op)
	if err := pgSetHighKeyRaw(slot.Page(), bt.format().marshal(highKeyItem(sepKey))); err != nil {
		rightSlot.Unlock()
		bt.pool.Unpin(rightSlot)
		held.release()
		return err
	}

	if err := bt.refillDeduplicated(blk, slot.Page(), leftItems); err != nil {
		rightSlot.Unlock()
		bt.pool.Unpin(rightSlot)
		held.release()
		return err
	}
	if err := bt.refillDeduplicated(rightBlk, rightSlot.Page(), rightItems); err != nil {
		rightSlot.Unlock()
		bt.pool.Unpin(rightSlot)
		held.release()
		return err
	}

	// Non-rightmost split: the page that was left's right sibling
	// still has btpo_prev pointing at the left block. Relink it to
	// the new right page so the doubly-linked sibling chain stays
	// consistent — btpo_prev is load-bearing (btree_vacuum.go reads
	// op.Prev and WAL-logs RightSibNewPrev to relink siblings on
	// page deletion; a stale left-link there would relink the wrong
	// page). PostgreSQL does exactly this in _bt_split, stamping the
	// original right sibling under the same atomic split WAL record.
	// Lock order is strictly left→right (blk → rightBlk → oldNext),
	// matching _bt_split, so it cannot deadlock against a concurrent
	// split descending from the left.
	sibBlk := oldNext
	var sibSlot *storage.Slot
	if sibBlk != storage.InvalidBlockNumber {
		sibSlot, err = bt.pinW(sibBlk)
		if err != nil {
			rightSlot.Unlock()
			bt.pool.Unpin(rightSlot)
			held.release()
			return fmt.Errorf("btree: pin old right sibling %d: %w", sibBlk, err)
		}
		sibOp := readOpaque(sibSlot.Page())
		sibOp.Prev = rightBlk
		writeOpaque(sibSlot.Page(), sibOp)
	}

	// M0130-S11.5b-3: an INTERNAL split is always finishing a split one level
	// down, so upstream's `_bt_split` clears that child's BTP_INCOMPLETE_SPLIT
	// inside the same critical section and logs the child as backup block 3.
	// goopg used to leave the clear to the caller's `clearIncompleteSplit`
	// after the parent insert returned — a separate record, and none at all
	// from a real PG standby's point of view, which PANICs when
	// `btree_xlog_split`'s `_bt_clear_incomplete_split(record, 3)` finds block
	// 3 unregistered. Do it here instead; the caller's later call sees the flag
	// already clear and becomes a no-op. Pinning a lower-level page while
	// holding this level's latches is the DESCENT direction, which is why it
	// cannot deadlock against a concurrent reader; normally the caller hands
	// the child over still latched, so nothing is pinned here at all.
	var childSlot *storage.Slot
	if c := child.take(); c != nil {
		childSlot = c
	} else if childBlk != storage.InvalidBlockNumber {
		childSlot, err = bt.pinW(childBlk)
		if err != nil {
			if sibSlot != nil {
				bt.unpinW(sibSlot)
			}
			rightSlot.Unlock()
			bt.pool.Unpin(rightSlot)
			held.release()
			return fmt.Errorf("btree: pin incomplete-split child %d: %w", childBlk, err)
		}
	}
	// Both ways in — the child handed over still latched (M0122-0010 slice
	// 3) or pinned here — clear its flag under this split's record.
	if childSlot != nil {
		childOp := readOpaque(childSlot.Page())
		childOp.Flags &^= BTIncompleteSplit
		writeOpaque(childSlot.Page(), childOp)
	}

	// Atomic split WAL record (Landing 3a). When a writer is
	// available, emit ONE record covering both pages (plus the
	// relinked old right sibling on a non-rightmost split) and stamp
	// the resulting LSN onto every page header; this guarantees
	// crash recovery never observes the half-split state where
	// left's right-link points at a right block whose disk image
	// is the bare smgr.Extend init page, nor the half-relinked state
	// where the old sibling's btpo_prev still points at the left
	// block. When no writer is wired (test helpers, pre-runtime
	// callers), fall back to the per-page FPI path via MarkDirty —
	// losing split atomicity but keeping the in-memory tree correct.
	if bt.logSplit != nil {
		var sibPage storage.Page
		if sibSlot != nil {
			sibPage = sibSlot.Page()
		}
		// Redo rebuilds only the right page from the record alone. The left
		// page is described by the change, the sibling and the child by a bare
		// block reference, so on their first change since the checkpoint the
		// record carries their images (_bt_split registers them STANDARD).
		lerr := bt.pool.LogChange(func(images []storage.Page) (storage.LSN, error) {
			return bt.logSplit(bt.rel, blk, rightBlk, prePage, slot.Page(), rightSlot.Page(), newItemRaw, sibBlk, sibPage, childBlk, images...)
		}, storage.ChangeBlock{Slot: slot}, storage.ChangeBlock{Slot: rightSlot, WillInit: true},
			storage.ChangeBlock{Slot: sibSlot}, storage.ChangeBlock{Slot: childSlot})
		if lerr != nil {
			if childSlot != nil {
				bt.unpinW(childSlot)
			}
			if sibSlot != nil {
				bt.unpinW(sibSlot)
			}
			rightSlot.Unlock()
			bt.pool.Unpin(rightSlot)
			held.release()
			return fmt.Errorf("btree: log split: %w", lerr)
		}
	} else {
		bt.pool.MarkDirty(slot)
		bt.pool.MarkDirty(rightSlot)
		if sibSlot != nil {
			bt.pool.MarkDirty(sibSlot)
		}
		if childSlot != nil {
			bt.pool.MarkDirty(childSlot)
		}
	}
	if childSlot != nil {
		bt.unpinW(childSlot)
	}
	if sibSlot != nil {
		bt.unpinW(sibSlot)
	}

	// The separator going up is the one just installed as the left page's high
	// key, NOT the first right key again: upstream's `_bt_insert_parent` builds
	// the parent's new item from the left page's high key for exactly this
	// reason (nbtinsert.c). Since 3b-3c that key is truncated, and a parent
	// downlink that re-stated the untruncated key would route descents to a
	// boundary the level below no longer draws.
	sepItem := downlinkItem(append([]byte(nil), sepKey...), rightBlk)

	if hook := testHookAbandonSplit; hook != nil && hook(op.Level) {
		// Leave the split incomplete, as a crash after the split record
		// would: both halves written, the left one flagged, no downlink.
		rightSlot.Unlock()
		bt.pool.Unpin(rightSlot)
		return errSplitAbandoned
	}

	// If we just split the root, lift a new root (_bt_newroot) while both
	// halves stay latched: nobody can split either half, or find the level
	// above them missing, before the metapage names the new root.
	if wasRoot {
		err := bt.createNewRoot(held.take(), blk, rightBlk, sepItem.key, op.Level+1)
		rightSlot.Unlock()
		bt.pool.Unpin(rightSlot)
		return err
	}

	rightSlot.Unlock()
	bt.pool.Unpin(rightSlot)

	// Otherwise, insert the separator into the parent, re-found by the
	// downlink to blk rather than trusted from the descent's path
	// (_bt_getstackbuf). The left page stays latched until that insert has
	// cleared its incomplete-split flag, as _bt_insert_parent keeps buf: the
	// child is latched before its parent, and no other writer sees the half
	// split in between.
	parentBlk, parentPath, err := bt.getStackBuf(path, blk, op.Level)
	if err != nil {
		return err
	}
	if err := bt.insertIntoBlock(parentBlk, parentPath, sepItem, blk, held.take()); err != nil {
		return err
	}
	// Parent insert succeeded — clear the INCOMPLETE_SPLIT flag
	// on the left page. (M0055-0004-followup.) A cascading parent SPLIT has
	// already cleared it under its own record (S11.5b-3), in which case this
	// is a no-op; the parent's no-split path still leaves it to us.
	return bt.clearIncompleteSplit(blk)
}

// insertUpperFinishChild completes a no-split downlink insert into the
// internal page in parentSlot (already done at lineIdx, latch held): it
// clears childBlk's BTIncompleteSplit flag and logs both changes in ONE
// XLOG_BTREE_INSERT_UPPER record, as _bt_insertonpg does with the child
// buffer (cbuf) locked. Before this the parent insert went out as an
// INSERT_LEAF record and the flag was cleared by a separate page record
// afterwards, so a crash in between left a finished split flagged.
//
// childSlot is the child already latched by the caller (the split one level
// down keeps it latched, child before parent, as PG does), or nil to latch it
// here. It is released on return.
func (bt *BTree) insertUpperFinishChild(parentSlot *storage.Slot, blk storage.BlockNumber, lineIdx int, it item, childBlk storage.BlockNumber, childSlot *storage.Slot) error {
	if childSlot == nil {
		var err error
		if childSlot, err = bt.pinW(childBlk); err != nil {
			bt.pool.MarkDirty(parentSlot)
			return fmt.Errorf("btree: pin incomplete-split child %d: %w", childBlk, err)
		}
	}
	defer bt.unpinW(childSlot)
	childOp := readOpaque(childSlot.Page())
	childOp.Flags &^= BTIncompleteSplit
	writeOpaque(childSlot.Page(), childOp)
	logUpper := bt.pool.LogBtreeInsertUpper()
	if logUpper == nil {
		bt.pool.MarkDirty(parentSlot)
		bt.pool.MarkDirty(childSlot)
		return nil
	}
	err := bt.pool.LogChange(func(images []storage.Page) (storage.LSN, error) {
		return logUpper(bt.rel, blk, pgPhysOffnum(parentSlot.Page(), lineIdx), bt.format().marshal(it), childBlk, images...)
	}, storage.ChangeBlock{Slot: parentSlot}, storage.ChangeBlock{Slot: childSlot})
	if err != nil {
		return fmt.Errorf("btree: log internal insert: %w", err)
	}
	return nil
}

// getStackBuf is _bt_getstackbuf (nbtinsert.c) for a page split: it returns
// the page on the level above childLevel that holds the downlink to childBlk,
// and that page's ancestors. The descent's path is only a hint: the parent may
// have split since, moving the downlink right, and when the tree has grown a
// level above the path (another handle lifted the root) the path is empty, so
// the search starts at the leftmost page of the parent level, as
// _bt_insert_parent does via _bt_get_endpoint. It moves right along the level,
// skipping half-dead and deleted pages and finishing incomplete splits, until
// the downlink is found.
func (bt *BTree) getStackBuf(path []storage.BlockNumber, childBlk storage.BlockNumber, childLevel uint32) (storage.BlockNumber, []storage.BlockNumber, error) {
	parentLevel := childLevel + 1
	var start storage.BlockNumber
	var ancestors []storage.BlockNumber
	if len(path) > 0 {
		start, ancestors = path[len(path)-1], path[:len(path)-1]
	} else {
		var err error
		if start, ancestors, err = bt.leftmostAtLevel(parentLevel); err != nil {
			return 0, nil, err
		}
	}
	fellBack := len(path) == 0
	if start == childBlk && !fellBack {
		// The caller holds childBlk exclusively (the split keeps its left
		// half latched across this search), so a hint naming it — only
		// possible after the block was recycled at another level — must not
		// be read: start from the level's leftmost page.
		fellBack = true
		var err error
		if start, ancestors, err = bt.leftmostAtLevel(parentLevel); err != nil {
			return 0, nil, err
		}
	}
	for blk := start; ; {
		slot, err := bt.pinR(blk)
		if err != nil {
			return 0, nil, err
		}
		op := readOpaque(slot.Page())
		if op.Level != parentLevel && !fellBack {
			// The hint is not on the parent level at all: start over from
			// the level's leftmost page.
			bt.unpinR(slot)
			fellBack = true
			if blk, ancestors, err = bt.leftmostAtLevel(parentLevel); err != nil {
				return 0, nil, err
			}
			continue
		}
		if op.Level == parentLevel && op.HasIncompleteSplit() {
			// _bt_getstackbuf finishes an incomplete split on the parent
			// level before reading the page, so the downlink is never
			// inserted into half of a split; then it re-reads the page.
			bt.unpinR(slot)
			if err := bt.finishSplit(blk, ancestors); err != nil {
				return 0, nil, err
			}
			continue
		}
		if !op.IsHalfDead() && !op.IsDeleted() && op.Level == parentLevel {
			items, perr := bt.format().pageItems(slot.Page())
			if perr != nil {
				bt.unpinR(slot)
				return 0, nil, perr
			}
			for _, it := range items {
				if it.ptr.Block == childBlk {
					bt.unpinR(slot)
					return blk, ancestors, nil
				}
			}
		}
		next := op.Next
		bt.unpinR(slot)
		if next == storage.InvalidBlockNumber {
			return 0, nil, fmt.Errorf("btree: failed to re-find parent key in index %d for split page %d", bt.rel.RelOid, childBlk)
		}
		blk = next
	}
}

// leftmostAtLevel is _bt_get_endpoint's leftmost descent: the leftmost page on
// level and the pages above it, from the metapage's root down the first
// downlinks.
func (bt *BTree) leftmostAtLevel(level uint32) (storage.BlockNumber, []storage.BlockNumber, error) {
	meta, err := bt.readMeta()
	if err != nil {
		return 0, nil, err
	}
	if meta.Level < level {
		return 0, nil, fmt.Errorf("btree: index %d has no level %d (root level %d)", bt.rel.RelOid, level, meta.Level)
	}
	var ancestors []storage.BlockNumber
	cur := meta.Root
	for {
		slot, err := bt.pinR(cur)
		if err != nil {
			return 0, nil, err
		}
		op := readOpaque(slot.Page())
		if op.Level <= level {
			bt.unpinR(slot)
			return cur, ancestors, nil
		}
		items, perr := bt.format().pageItems(slot.Page())
		bt.unpinR(slot)
		if perr != nil {
			return 0, nil, perr
		}
		if len(items) == 0 {
			return 0, nil, fmt.Errorf("btree: internal page %d of index %d has no downlinks", cur, bt.rel.RelOid)
		}
		ancestors = append(ancestors, cur)
		cur = items[0].ptr.Block
	}
}

// clearIncompleteSplit (M0055-0004-followup-finish-split) unsets
// the BTIncompleteSplit flag on the page. Invoked at the end of
// a successful split sequence (parent downlink inserted), and
// by `finishSplit` when a writer / vacuum encounters a stale
// incomplete-split marker from a crashed prior run.
// Since M0130-S11.5b-3 a cascading parent SPLIT clears the flag itself (under
// the split record, as _bt_split does), so this is frequently reached with the
// flag already clear; it then returns without writing or logging anything
// rather than emitting a redundant page record.
func (bt *BTree) clearIncompleteSplit(blk storage.BlockNumber) error {
	slot, err := bt.pinW(blk)
	if err != nil {
		return err
	}
	op := readOpaque(slot.Page())
	if op.Flags&BTIncompleteSplit == 0 {
		bt.unpinW(slot)
		return nil
	}
	op.Flags &^= BTIncompleteSplit
	writeOpaque(slot.Page(), op)
	err = bt.markDirtyWithPageRecord(slot, blk)
	bt.unpinW(slot)
	return err
}

// CompleteDeferredSplits (M0055-0004-followup-stage2-splitmu-
// removal) scans the tree for any pages still flagged
// BTIncompleteSplit (Phase 1 — leaf split — committed but the
// parent-downlink insertion did not). Used by maintenance
// passes (vacuum, post-recovery startup) to complete in-flight
// splits that were interrupted by a crash. Writers also finish
// such a split on contact (finishSplit); steady-state operation
// never leaves one, because a split keeps its left page latched
// until the record that clears the flag.
func (bt *BTree) CompleteDeferredSplits() (int, error) {
	rel := bt.rel
	nBlocks, err := bt.pool.NBlocks(rel)
	if err != nil {
		return 0, err
	}
	completed := 0
	for blk := storage.BlockNumber(1); blk < nBlocks; blk++ {
		slot, err := bt.pinR(blk)
		if err != nil {
			continue
		}
		op := readOpaque(slot.Page())
		incomplete := op.HasIncompleteSplit()
		bt.unpinR(slot)
		if !incomplete {
			continue
		}
		if err := bt.finishSplit(blk, nil); err != nil {
			return completed, err
		}
		completed++
	}
	return completed, nil
}

// finishSplit is _bt_finish_split (nbtinsert.c) for a page met with
// BTIncompleteSplit set: a split whose parent step never ran — an error
// between the split record and the downlink insert, or a crash in between,
// which redo leaves as the half split. Writers call it on contact: the insert
// descent (_bt_moveright with forupdate), getStackBuf (_bt_getstackbuf) and
// vacuum's parent search. path is the caller's ancestors of blk, only a hint
// for getStackBuf; nil when unknown.
//
// It latches blk and re-checks the flag (another writer may have finished the
// split first), then completes the split exactly as the split path would: the
// right sibling latched while the metapage says whether blk was the root; a
// new root with both halves latched, or the downlink inserted into the parent
// re-found by downlink, with blk latched until the record that clears its flag
// is written — child before parent, the one latch order. The caller re-reads
// blk afterwards.
func (bt *BTree) finishSplit(blk storage.BlockNumber, path []storage.BlockNumber) error {
	held := wlatch{bt: bt}
	defer held.release()
	slot, err := bt.pinW(blk)
	if err != nil {
		return err
	}
	held.hold(slot)
	op := readOpaque(slot.Page())
	if !op.HasIncompleteSplit() {
		return nil
	}
	// The separator the split was pushing up is the left page's high key,
	// with a downlink to the right sibling (_bt_insert_parent).
	hk, hasHK, err := bt.format().pageHighKey(slot.Page())
	if err != nil {
		return err
	}
	if !hasHK || op.Next == storage.InvalidBlockNumber {
		// Malformed: a page with no right sibling has no split to finish.
		op.Flags &^= BTIncompleteSplit
		writeOpaque(slot.Page(), op)
		return bt.markDirtyWithPageRecord(slot, blk)
	}
	rightBlk := op.Next
	sepKey := append([]byte(nil), hk...)

	// Latch the right sibling, the page missing its downlink, while the
	// metapage decides whether this was a root split.
	rightSlot, err := bt.pinW(rightBlk)
	if err != nil {
		return err
	}
	meta, err := bt.readMeta()
	if err != nil {
		bt.unpinW(rightSlot)
		return err
	}
	if meta.Root == blk {
		err := bt.createNewRoot(held.take(), blk, rightBlk, sepKey, op.Level+1)
		bt.unpinW(rightSlot)
		return err
	}
	bt.unpinW(rightSlot)
	parentBlk, parentPath, err := bt.getStackBuf(path, blk, op.Level)
	if err != nil {
		return err
	}
	if err := bt.insertIntoBlock(parentBlk, parentPath, downlinkItem(sepKey, rightBlk), blk, held.take()); err != nil {
		return err
	}
	return bt.clearIncompleteSplit(blk)
}

// (M0130-S11.4 slice 3b-2c-ii-B2-b-ii removed the by-key insert replay that
// used to live here — see ApplyInsertRecordAt in replay.go, which places the
// recorded bytes at the recorded offset number and therefore needs neither the
// index's key format nor its comparison semantics. See
// docs/design/0002-0003-redo-records.md.)

// createNewRoot lifts a new root above a root split (_bt_newroot). leftSlot
// is the old root's left half, still latched by the split that divided it (or
// by finishSplit completing one), and its right half is latched by the caller
// too: the new root, the metapage and the left half's INCOMPLETE_SPLIT change
// in one critical section and one XLOG_BTREE_NEWROOT record. leftSlot is
// released on return.
func (bt *BTree) createNewRoot(leftSlot *storage.Slot, leftBlk, rightBlk storage.BlockNumber, rightKey []byte, level uint32) error {
	defer bt.unpinW(leftSlot)
	return bt.newRootLocked(leftSlot, leftBlk, rightBlk, rightKey, level)
}

// newRootLocked is _bt_newroot for a root split whose halves are latched:
// a new root page with downlinks to leftBlk and rightBlk, the metapage pointed
// at it, and leftSlot's INCOMPLETE_SPLIT cleared, all under one
// XLOG_BTREE_NEWROOT record (block 0 the root, block 1 the left half, block 2
// the metapage).
func (bt *BTree) newRootLocked(leftSlot *storage.Slot, leftBlk, rightBlk storage.BlockNumber, rightKey []byte, level uint32) error {
	meta, err := bt.readMeta()
	if err != nil {
		return err
	}
	if meta.Root != leftBlk {
		return fmt.Errorf("btree: index %d: metapage root is %d, not the split root %d", bt.rel.RelOid, meta.Root, leftBlk)
	}
	rootSlot, rootBlk, err := bt.pool.PinNew(bt.rel)
	if err != nil {
		return err
	}
	rootSlot.Lock()
	defer func() {
		rootSlot.Unlock()
		bt.pool.Unpin(rootSlot)
	}()
	initPage(rootSlot.Page(), BTPageOpaque{
		Prev:  storage.InvalidBlockNumber,
		Next:  storage.InvalidBlockNumber,
		Level: level,
		Flags: BTRoot,
	})
	mustInsertItemSorted(bt.format(), rootSlot.Page(), downlinkItem(nil, leftBlk))
	mustInsertItemSorted(bt.format(), rootSlot.Page(), downlinkItem(append([]byte(nil), rightKey...), rightBlk))

	leftOp := readOpaque(leftSlot.Page())
	leftOp.Flags &^= BTIncompleteSplit | BTRoot
	writeOpaque(leftSlot.Page(), leftOp)

	emitter := bt.pool.LogBtreeNewRoot()
	if emitter == nil {
		if err := bt.markDirtyWithPageRecord(rootSlot, rootBlk); err != nil {
			return err
		}
		bt.pool.MarkDirty(leftSlot)
		return bt.updateRootMeta(rootBlk, level)
	}
	metaSlot, err := bt.pinW(MetaBlock)
	if err != nil {
		return err
	}
	defer bt.unpinW(metaSlot)
	m := ReadPGMetaPage(metaSlot.Page())
	m.Root = rootBlk
	m.Level = level
	m.FastRoot = rootBlk
	m.FastLevel = level
	WritePGMetaPage(metaSlot.Page(), m)
	return bt.pool.LogChange(func(images []storage.Page) (storage.LSN, error) {
		return emitter(bt.rel, rootBlk, rootSlot.Page(), leftBlk, MetaBlock, metaSlot.Page(), images...)
	}, storage.ChangeBlock{Slot: rootSlot, WillInit: true}, storage.ChangeBlock{Slot: leftSlot},
		storage.ChangeBlock{Slot: metaSlot, WillInit: true})
}

// itemEncodedSize / pageHasSpaceFor moved onto indexFormat in M0130-S11.4
// slice 3b-2c-ii-B1 (pgitemcodec.go): what an item costs on a page depends on
// whether its key carries its own tuple header, which is a per-index property.

// insertItemSorted (M0055-0002 Phase A) writes `it` into its
// sorted position on the page WITHOUT decoding and re-encoding
// every existing item. Binary-searches the existing line-pointer
// array reading only each candidate's key; calls
// `PageInsertItemRawAt` to memmove the line-pointer suffix and
// drop the new tuple bytes at pd_upper.
//
// Replaces the prior whole-page rewrite path that decoded every
// item, inserted into a Go slice, reset the page, and re-
// encoded every item. The pre-Phase-A path was the chief CPU
// hotspot per the M0055 baseline pprof (analysis/btree-baseline-
// 2026-05-06.md) — this rewrite eliminates the O(n) re-encode.
//
// A heap TID inside the TIDs of a posting list with the same key splits that
// list (_bt_swap_posting): it takes the new TID, and the new item its last one.
//
// Returns where the item went and any error from PageInsertItemRawAt. Callers that have pre-verified space
// via pageHasSpaceFor should use mustInsertItemSorted; callers on the
// no-split fast path should route storage.ErrNoSpaceInPage to the split
// path instead of panicking (root-0040).
func insertItemSorted(f indexFormat, p storage.Page, it item) (insertedAt, error) {
	count, err := PGDataItemCount(p)
	if err != nil {
		panic(err)
	}
	// Binary-search for the insertion slot. The line-pointer
	// accessors decode just one key per probe, not every item
	// on the page.
	lo, hi := 0, count
	for lo < hi {
		mid := (lo + hi) >> 1
		midItem, err := f.readPageItem(p, mid)
		if err != nil {
			panic(err)
		}
		if f.compare(midItem.key, it.key) < 0 {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	// (M0055-0003 Phase B's in-insertItemSorted dedup-grow path
	// was tried but produces page-fragment garbage that
	// accumulates over many duplicate inserts. The pre-split
	// dedup compaction variant — see `dedupPageBeforeSplit` —
	// is the safer landing for steady-state dedup retention.)
	raw := f.marshal(it)
	// PageInsertItemRawAt is 1-based, line-pointer index lo is
	// 0-based; convert.
	at := insertedAt{lineIdx: lo}
	var nposting []byte
	if lo > 0 && f.tupleKeys() && !it.pivot {
		var err error
		if nposting, raw, at.postingOff, err = f.splitPostingBefore(p, lo, it, raw); err != nil {
			return insertedAt{}, err
		}
	}
	if _, err := pgInsertItemRawAt(p, uint16(lo+1), raw); err != nil {
		return insertedAt{}, err
	}
	if nposting != nil {
		if err := pgReplaceItemRaw(p, uint16(lo), nposting); err != nil {
			panic(err) // it has the size of the list it replaces
		}
	}
	return at, nil
}

// insertedAt says where insertItemSorted put an item: its 0-based line pointer,
// and the offset in the posting list before it that the item split, or 0
// (insertstate.postingoff).
type insertedAt struct {
	lineIdx    int
	postingOff uint16
}

// slotOfTID is the line pointer that has the heap TID of the item now.
func (at insertedAt) slotOfTID() int {
	if at.postingOff != 0 {
		return at.lineIdx - 1
	}
	return at.lineIdx
}

// errPostingNeedsRewrite says that the posting list the new item belongs in
// cannot be split where it is. The page is rewritten without its dead items then.
var errPostingNeedsRewrite = errors.New("btree: posting list cannot be split in place")

// splitPostingBefore splits the posting list at line pointer lo-1 if the heap TID
// of the new item belongs inside it (_bt_binsrch_posting). It returns the list that
// replaces it, or nil, the item to insert at lo, and the offset of the split.
func (f indexFormat) splitPostingBefore(p storage.Page, lo int, it item, raw []byte) ([]byte, []byte, uint16, error) {
	prev, err := pgGetItemRawAllowDeadNoCopy(p, uint16(lo))
	if err != nil {
		return nil, nil, 0, err
	}
	if !isPostingRaw(prev) {
		return nil, raw, 0, nil
	}
	off, found, err := PostingListOffset(prev, it.ptr)
	if err != nil {
		return nil, nil, 0, err
	}
	if off == 0 && !found {
		return nil, raw, 0, nil
	}
	key, _, err := f.parsePostingRaw(prev)
	if err != nil {
		return nil, nil, 0, err
	}
	if f.compareKeyAttrs(key, it.key) != 0 {
		return nil, raw, 0, nil
	}
	// A dead list is deleted first (postingoff -1), and one with this TID or another
	// image of the key is no list the item can be in.
	if dead, err := pgItemIsDead(p, uint16(lo)); err != nil {
		return nil, nil, 0, err
	} else if dead || found || !samePostingKey(key, raw) {
		return nil, nil, 0, errPostingNeedsRewrite
	}
	nposting, raw, err := SwapPosting(raw, prev, off)
	if err != nil {
		return nil, nil, 0, err
	}
	return nposting, raw, uint16(off), nil
}

// samePostingKey compares the attributes of two leaf tuples byte by byte. The key
// of a posting list is padded.
func samePostingKey(posting, plain []byte) bool {
	return len(posting) == MaxAlign(len(plain)) &&
		bytes.Equal(posting[SizeOfIndexTupleData:len(plain)], plain[SizeOfIndexTupleData:]) &&
		(pgTInfo(posting)^pgTInfo(plain))&^IndexSizeMask == 0
}

// refillDeduplicated writes `items` — sorted, and in the EXPANDED one-entry-
// per-heap-TID form pageItems produces — onto a page that resetPageItems has
// just cleared, re-forming posting lists over runs of same-key entries.
//
// This is M0055-0003 Phase B's "full landing", which dedupConsolidate's
// comment deferred: before M0134-0177 the whole-page rewrites wrote one plain
// line pointer per (key, TID) pair, so a page whose posting lists pageItems
// had just expanded could not be written back at its original size. A leaf
// holding 8 KiB of postings expands to several times that, and the split path
// panicked trying to fit half of it onto one page. Upstream never has this
// problem because _bt_split moves RAW on-page items and never expands a
// posting (nbtsplitloc.c / nbtinsert.c); re-forming on the way out is how the
// expanded representation gets back to parity.
//
// Items are written in order, so the caller's sort order IS the page order.
func (bt *BTree) refillDeduplicated(blk storage.BlockNumber, p storage.Page, items []item) error {
	raws, spans := deduplicateToRawItemsWithSpans(bt.format(), items)
	consumed := 0
	for i, r := range raws {
		lineIdx, err := pgInsertItemRawAt(p, uint16(i+1), r.raw)
		if err != nil {
			return err
		}
		// One trace event per EXPANDED entry, all pointing at the line
		// pointer that now carries it: the insert log is read to answer
		// "which slot did this (key, TID) land in", and a posting answers
		// that for every TID it holds.
		for k := 0; k < spans[i]; k++ {
			bt.traceInsert(blk, int(lineIdx)-1, items[consumed+k])
		}
		consumed += spans[i]
	}
	return nil
}

// mustInsertItemSorted is the panicking variant for callers that have
// pre-verified space (dedup-recovery refill, split left/right refill,
// createNewRoot, WAL replay). A panic here means the space estimate and
// the real insert logic have diverged — a logic bug, not a runtime
// condition.
func mustInsertItemSorted(f indexFormat, p storage.Page, it item) int {
	idx, err := insertItemSorted(f, p, it)
	if err != nil {
		panic(err)
	}
	return idx.lineIdx
}

// tryInsertOnCachedRightmost (M0055-0002-followup-rightmost-cache)
// attempts to insert `it` on the cached rightmost leaf. Returns
// (true, nil) when the insert succeeded on the cached leaf; (false,
// nil) when the cache is stale or the key doesn't belong on this
// leaf (so the caller falls back to a full descent); (any, err)
// when an underlying I/O error fires.
//
// Staleness conditions:
//   - The leaf has a Next pointer set (a later split moved the
//     rightmost forward), or it is deleted / half-dead / mid-split.
//     The cache is stale; clear and miss.
//   - The leaf is full (no space for `it`). Caller takes the
//     normal split path.
//   - `it.key < leaf.HighKey` (the key belongs to a left sibling,
//     not this leaf — the cache is wrong for this insert).
//
// The cache is updated by the slow-path descent every time it
// reaches a leaf that's truly the rightmost (Next == InvalidBlockNumber).
func (bt *BTree) tryInsertOnCachedRightmost(blk storage.BlockNumber, it item) (bool, error) {
	slot, err := bt.pinW(blk)
	if err != nil {
		// Cache may reference a deleted page — clear and miss.
		bt.rightmostLeafBlk.Store(0)
		return false, nil
	}
	op := readOpaque(slot.Page())
	if op.Level != 0 || op.Next != storage.InvalidBlockNumber {
		// Not a leaf, or no longer rightmost — cache is stale.
		// (The sentinel is InvalidBlockNumber, not 0 — see NB-4 at
		// the descent-side store.)
		bt.unpinW(slot)
		bt.rightmostLeafBlk.Store(0)
		return false, nil
	}
	// A page that is being deleted, or that carries an unfinished split,
	// is not a legal insert target: upstream's _bt_findinsertloc reaches
	// neither (a deleted/half-dead page is unlinked from the descent, and
	// an incomplete split is completed by _bt_finish_split before the
	// insert). Only the descent path knows how to handle either, so miss
	// to it. Without this the cache could hand an insert to a page that
	// unlinkEmptyLeaf is about to recycle under a different key range
	// (review/260831-2 NB-5).
	if op.IsDeleted() || op.IsHalfDead() || op.HasIncompleteSplit() {
		bt.unpinW(slot)
		bt.rightmostLeafBlk.Store(0)
		return false, nil
	}
	// M0056-0001: verify the key actually belongs on this leaf
	// — the rightmost leaf has no high key, but it DOES have a
	// SMALLEST key. Inserting a key smaller than the leaf's
	// smallest entry would be a logical error (the key belongs
	// on a left sibling). For an empty leaf any key is in
	// range. With concurrent writers inserting disjoint key
	// ranges, the cache may point at a leaf that's rightmost
	// for one writer's range but irrelevant for another's;
	// fall back to the descent path in that case.
	count, perr := PGDataItemCount(slot.Page())
	if perr == nil && count > 0 {
		first, ferr := bt.format().readPageItem(slot.Page(), 0)
		if ferr == nil && bt.format().compare(it.key, first.key) < 0 {
			bt.unpinW(slot)
			return false, nil
		}
	}
	if !bt.format().pageHasSpaceFor(slot.Page(), it) {
		bt.unpinW(slot)
		return false, nil
	}
	at, err := bt.insertItemSortedVerified("tryInsertOnCachedRightmost", blk, slot.Page(), it)
	if err != nil {
		bt.unpinW(slot)
		return false, nil
	}
	err = bt.logInsert(slot, blk, at, it)
	bt.unpinW(slot)
	return true, err
}

// dedupConsolidate (M0055-0003 Phase B) walks a sorted item list
// and merges runs of same-key items into a single conceptual
// posting (represented here as the FIRST item; subsequent
// duplicates are suppressed and their TIDs are folded into the
// first via a synthetic posting marker). The result is suitable
// for a fresh insertItemSorted re-build of the page.
//
// Implementation note: items[] is the EXPANDED form (one item
// per (key, tid)) produced by `pageItems`. Consolidation
// re-builds postings by replacing the first item of each run
// with a posting-flagged item whose `key` is the actual key and
// whose `ptr` is the first TID; subsequent duplicates contribute
// their TIDs through a side-channel `extraTIDs` slice on the
// item.
//
// Posting bytes are NOT rebuilt here — this function's whole job
// is to drop exact (key, ptr) duplicates from the expanded list,
// which bounds duplicate-heavy workloads where the same heap
// tuple shows up more than once in the input. Re-forming runs
// into postings is the WRITER's job and happens in
// `refillDeduplicated` (via deduplicateToRawItems), which is
// where Phase B actually landed in M0134-0177; until then the
// rewrites wrote one plain line pointer per expanded (key, TID)
// pair and a posting-heavy page could not be written back at its
// original size, panicking the split path.
func dedupConsolidate(f indexFormat, items []item) []item {
	if len(items) <= 1 {
		return items
	}
	out := items[:0]
	for i, it := range items {
		if i == 0 {
			out = append(out, it)
			continue
		}
		prev := out[len(out)-1]
		if f.compare(prev.key, it.key) == 0 && prev.ptr == it.ptr {
			// Exact duplicate — drop.
			continue
		}
		out = append(out, it)
	}
	return out
}

// pageDataBudget is the payload bytes a page can hold once resetPageItems has
// cleared it: everything between the page header and the B-tree opaque area.
// Line pointers and MAXALIGNed item bodies are both charged against it, which
// is the same accounting itemEncodedSize / runFootprint use.
func pageDataBudget() int {
	return int(btSpecialOffset) - int(storage.SizeOfPageHeaderData)
}

// pageFreeBudget returns the remaining free byte budget on a
// page (pd_upper - pd_lower).
func pageFreeBudget(p storage.Page) int {
	h, err := storage.Header(p)
	if err != nil {
		return 0
	}
	return int(h.Upper()) - int(h.Lower())
}

// pageHighKeyFootprint is the number of payload bytes the page's separator
// occupies (line pointer + item body), or 0 on a rightmost page. Whole-page
// rewrite paths must subtract it from the data budget: the separator survives
// resetPageItems, so it is not free space even though it is not a data item.
func pageHighKeyFootprint(p storage.Page) int {
	raw, ok, err := PGHighKeyRaw(p)
	if err != nil || !ok {
		return 0
	}
	const itemIDSize = 4 // matches storage.itemIDSize
	// MAXALIGNed, matching what PageAddItemRaw will actually allocate when the
	// separator is re-added by a whole-page rewrite (M0130-S11.4 3b-3a).
	return itemIDSize + MaxAlign(len(raw))
}

// pageOccupied returns the bytes already used by line pointers
// + tuple data on a page.
func pageOccupied(p storage.Page) int {
	h, err := storage.Header(p)
	if err != nil {
		return 0
	}
	return int(h.Lower()) - int(storage.SizeOfPageHeaderData) +
		(int(btSpecialOffset) - int(h.Upper()))
}

// compactFootprint is the number of page bytes `items` occupies once written
// back through deduplicateToRawItems — line pointers plus MAXALIGNed bodies,
// with runs of same-key entries priced as the posting lists they are actually
// stored as.
//
// It is NOT compactRawSize. compactRawSize prices every expanded (key, TID)
// pair as its own plain line pointer, which is what the whole-page rewrites
// used to write; since M0134-0177 they re-form postings instead, so the budget
// has to be asked the same question the writer answers.
func (f indexFormat) compactFootprint(items []item) int {
	total := 0
	for i := 0; i < len(items); {
		j := i + 1
		for j < len(items) && f.compareKeyAttrs(items[j].key, items[i].key) == 0 {
			j++
		}
		total += f.runFootprint(items[i].key, j-i)
		i = j
	}
	return total
}

// compactSplitLoc picks the 0-based index where `items` — the EXPANDED,
// sorted content of a page plus the item being inserted — is cut into the two
// halves of a page split, and reports whether such a cut exists at all.
//
// It replaces byteAwareSplitLoc on the split path (M0134-0177). The older
// function balanced the halves by a per-item byte estimate that assumed every
// entry becomes its own line pointer. That assumption fails exactly where
// pageItems has just EXPANDED posting lists: a leaf holding 8 KiB of postings
// can expand to 21 KiB of (key, TID) pairs, and half of 21 KiB does not fit on
// an 8 KiB page — the refill then panicked out of mustInsertItemSorted with
// "storage: not enough free space in page", taking the backend down mid-COPY.
// Balancing on the COMPACT footprint restores the invariant the split path
// depends on: each half is priced as the page it will actually be written as.
//
// Budgets are the halves' data budgets: `leftBudget` BEFORE the new separator
// (which depends on where the cut lands, so it is charged per candidate) and
// `rightBudget` already net of the high key the right half inherits.
//
// The separator charge follows _bt_recsplitloc (nbtsplitloc.c): the first item
// on the right becomes the left page's high key, so it counts against left as
// well as right, and upstream declines to assume suffix truncation shrinks it
// ("we cannot assume that suffix truncation will make it any smaller"). goopg
// adds one MAXALIGNed heap TID on top, because truncateSeparator may APPEND
// the tiebreaker TID when no key attribute distinguishes the two halves — a
// pivot that is larger than the plain item it was derived from.
func (f indexFormat) compactSplitLoc(items []item, leftBudget, rightBudget int) (int, bool) {
	return f.compactSplitLocFill(items, leftBudget, rightBudget, 0)
}

// BTreeNonLeafFillFactor mirrors upstream's BTREE_NONLEAF_FILLFACTOR
// (postgres/src/include/access/nbtree.h): the share of a rightmost INTERNAL
// page a split leaves on the left.
const BTreeNonLeafFillFactor = 70

// splitFillFactorMult is _bt_findsplitloc's choice of `fillfactormult` for a
// split with `usemult` set (nbtsplitloc.c): a RIGHTMOST page is split so the
// left half keeps fillfactor% of the space — the leaf fillfactor on the leaf
// level, BTREE_NONLEAF_FILLFACTOR above it — because ascending insertions only
// ever land on the right half again, and an even split would leave every left
// page half empty for good (an int4 serial key's index came out 1.75x PG's
// size, M0146-0178). Every other split balances free space (0, usemult off).
// Not ported: the per-index fillfactor reloption (BTGetFillFactor; goopg uses
// BTreeDefaultFillFactor as the bulk loader does). The non-rightmost leaf arm,
// _bt_afternewitemoff, is afterNewItemOff below (M0146-0213).
func splitFillFactorMult(leaf, rightmost bool) float64 {
	if !rightmost {
		return 0
	}
	if leaf {
		return BTreeDefaultFillFactor / 100.0
	}
	return BTreeNonLeafFillFactor / 100.0
}

// afterNewItemOff is _bt_afternewitemoff (nbtsplitloc.c), the "split after new
// item" arm of _bt_findsplitloc for a NON-rightmost leaf (M0146-0213). It
// recognises localized monotonically increasing insertion into a composite
// index: the new item extends a grouping of its leading attribute(s), so later
// inserts will land just to its right, and a 50:50 split would leave every left
// half permanently half empty. That was TPC-H's partsupp_pk after the 2026-10-15
// INSERT replay: interleaved ascending streams left 4668 of 5141 leaves about
// 54 % full, 5170 pages against PG's 3082, which priced PG's Parallel Index Only
// Scan out of Q16.
//
// items is the page's data items with the new one merged in, at newIdx. ok
// reports that the optimization applies; usemult then says how (upstream's
// *usemult). true means apply the leaf fillfactor multiplier; false means split
// exactly after the new item, leaving it as lastleft.
//
// The conditions are upstream's, in order:
//   - a composite key;
//   - the new item not first on the page;
//   - equal-sized tuples: every item the size of the new one, so no posting
//     list. Upstream's minfirstrightsz / olddataitemstotal test; an equal-key run
//     here is a posting on disk.
//   - a tuple no wider than two int8 attributes;
//   - _bt_keep_natts_fast against the item to its left: the first attribute
//     equal by image, and not a duplicate on every key attribute.
//
// A new item to the right of every existing item needs nothing more. Otherwise
// the left neighbour must also be heap-TID adjacent (_bt_adjacenthtid), and the
// exact cut is used only when it does not lie right of where a fillfactor split
// would cut.
func (f indexFormat) afterNewItemOff(items []item, newIdx int) (usemult, ok bool) {
	if !f.tupleKeys() || f.desc.NKeyAtts() == 1 || newIdx <= 0 || newIdx >= len(items) {
		return false, false
	}
	newSz := f.bodySize(items[newIdx].key)
	for i := range items {
		if f.bodySize(items[i].key) != newSz {
			return false, false
		}
		if i > 0 && f.compareKeyAttrs(items[i-1].key, items[i].key) == 0 {
			return false, false
		}
	}
	// MAXALIGN(sizeof(IndexTupleData) + sizeof(int64) * 2) + sizeof(ItemIdData),
	// with the line pointer on both sides of the comparison.
	if MaxAlign(newSz) > MaxAlign(SizeOfIndexTupleData+16) {
		return false, false
	}
	keep, err := f.keepNAttsFast(items[newIdx-1].key, items[newIdx].key)
	if err != nil {
		return false, false
	}
	nkey := f.desc.NKeyAtts()
	if keep <= 1 || keep > nkey {
		return false, false
	}
	// The new item is right of every existing item (newitemoff > maxoff): the
	// insertion pattern speaks for itself, no heap TID test.
	if newIdx == len(items)-1 {
		return true, true
	}
	if !adjacentHeapTID(items[newIdx-1].ptr, items[newIdx].ptr) {
		return false, false
	}
	// interp = newitemoff / (maxoff + 1) on the ORIGINAL page. A non-rightmost
	// page holds its high key at P_HIKEY, so data begins at offset 2 and the
	// new item's offset is newIdx+2; maxoff is the existing data items plus the
	// high key.
	existing := len(items) - 1
	interp := float64(newIdx+2) / float64(existing+1+1)
	return interp > BTreeDefaultFillFactor/100.0, true
}

// keepNAttsFast is _bt_keep_natts_fast (nbtutils.c). It is keepNAtts with
// image equality in place of the opclass, as _bt_afternewitemoff and the
// posting-run checks use it.
func (f indexFormat) keepNAttsFast(a, b []byte) (int, error) {
	nkey := f.desc.NKeyAtts()
	phys := f.desc.Physical()
	av, an, err := DeformPGIndexTuple(a, phys, nkey)
	if err != nil {
		return 0, err
	}
	bv, bn, err := DeformPGIndexTuple(b, phys, nkey)
	if err != nil {
		return 0, err
	}
	for i := range nkey {
		if an[i] != bn[i] || (!an[i] && !bytes.Equal(av[i], bv[i])) {
			return i + 1, nil
		}
	}
	return nkey + 1, nil
}

// indexOfItem finds `it` (key image and heap TID) in items, or -1. The split
// works on the post-dedup list, where an item merged into a posting is no
// longer present on its own; -1 then simply declines the optimization.
func indexOfItem(items []item, it item) int {
	for i := range items {
		if items[i].ptr == it.ptr && bytes.Equal(items[i].key, it.key) {
			return i
		}
	}
	return -1
}

// adjacentHeapTID is _bt_adjacenthtid (nbtsplitloc.c): the same heap block, or
// the next block's first offset.
func adjacentHeapTID(low, high storage.ItemPointer) bool {
	if low.Block == high.Block {
		return true
	}
	return low.Block+1 == high.Block && high.Offset == 1
}

// compactSplitAtFits reports whether a cut whose first right item is items[m]
// fits both pages, charged exactly as compactSplitLocFill charges a candidate.
func (f indexFormat) compactSplitAtFits(items []item, leftBudget, rightBudget, m int) bool {
	if m <= 0 || m >= len(items) {
		return false
	}
	const itemIDSize = 4 // matches storage.itemIDSize
	sepCharge := itemIDSize + MaxAlign(f.bodySize(items[m].key)) + MaxAlign(SizeOfItemPointerData)
	return f.compactFootprint(items[:m])+sepCharge <= leftBudget && f.compactFootprint(items[m:]) <= rightBudget
}

// compactSplitLocFill is compactSplitLoc with _bt_deltasortsplits' weighting:
// fillMult == 0 picks the cut whose halves' free space is most even
// (`usemult` off); fillMult in (0,1) picks the smallest
// |fillMult*leftfree - (1-fillMult)*rightfree| (`usemult` on). Free space is
// each half's budget less its compact footprint, the left half also paying for
// the separator, as _bt_recsplitloc charges it.
func (f indexFormat) compactSplitLocFill(items []item, leftBudget, rightBudget int, fillMult float64) (int, bool) {
	bestMid, bestSkew, found := 0, 0.0, false
	for _, c := range f.splitCandidates(items, leftBudget, rightBudget) {
		var skew float64
		if fillMult > 0 {
			skew = math.Abs(fillMult*float64(c.leftfree) - (1-fillMult)*float64(c.rightfree))
		} else {
			skew = math.Abs(float64(c.left - c.right))
		}
		if !found || skew < bestSkew {
			bestMid, bestSkew, found = c.m, skew, true
		}
	}
	return bestMid, found
}

// splitCand is one legal split point, upstream's SplitPoint (nbtsplitloc.c):
// items[:m] go left, items[m:] right. left/right are the halves' compact
// footprints; leftfree/rightfree are _bt_recsplitloc's free space, the left
// half also paying for the new high key (firstright plus a heap TID, the leaf
// worst case).
type splitCand struct {
	m                   int
	left, right         int
	leftfree, rightfree int
	curdelta            int16
}

// splitCandidates enumerates every legal split of items, in ascending m, which
// is the order _bt_findsplitloc records them in (by firstrightoff, with "new
// item first on the right" before "new item last on the left"). It is shared
// by compactSplitLocFill and pgFindSplitLoc, so both price a candidate the
// same way.
func (f indexFormat) splitCandidates(items []item, leftBudget, rightBudget int) []splitCand {
	n := len(items)
	if n < 2 {
		return nil
	}
	const itemIDSize = 4 // matches storage.itemIDSize
	// Run boundaries: starts[r] is the index of run r's first item, and
	// starts[len(starts)-1] == n closes the last run.
	starts := make([]int, 0, n+1)
	for i := 0; i < n; {
		starts = append(starts, i)
		j := i + 1
		for j < n && f.compareKeyAttrs(items[j].key, items[i].key) == 0 {
			j++
		}
		i = j
	}
	starts = append(starts, n)
	nr := len(starts) - 1
	// prefix[r] / suffix[r]: compact footprint of the runs strictly before /
	// from run r. A cut inside run r then costs prefix[r] + the head of r on
	// the left, and the tail of r + suffix[r+1] on the right.
	prefix := make([]int, nr+1)
	for r := 0; r < nr; r++ {
		prefix[r+1] = prefix[r] + f.runFootprint(items[starts[r]].key, starts[r+1]-starts[r])
	}
	suffix := make([]int, nr+1)
	for r := nr - 1; r >= 0; r-- {
		suffix[r] = suffix[r+1] + f.runFootprint(items[starts[r]].key, starts[r+1]-starts[r])
	}
	var out []splitCand
	r := 0
	for m := 1; m < n; m++ {
		for starts[r+1] <= m {
			r++
		}
		// m lies in run r (or exactly on its first item, in which case the
		// head is empty and the tail is the whole run).
		head := m - starts[r]
		tail := starts[r+1] - m
		left := prefix[r] + f.runFootprint(items[starts[r]].key, head)
		right := f.runFootprint(items[starts[r]].key, tail) + suffix[r+1]
		sepCharge := itemIDSize + MaxAlign(f.bodySize(items[m].key)) + MaxAlign(SizeOfItemPointerData)
		if left+sepCharge > leftBudget || right > rightBudget {
			continue
		}
		out = append(out, splitCand{m: m, left: left, right: right,
			leftfree: leftBudget - left - sepCharge, rightfree: rightBudget - right})
	}
	return out
}

// readPageItem (M0055-0002 Phase A) decodes a single item at the
// given 0-based line-pointer index. Used by binary-search probes
// in `insertItemSorted` so the insert path no longer decodes
// every item on the page. For posting-list line pointers
// (M0047-0003) it returns the FIRST tid bundled in the posting
// — that's enough for the binary search since all posting tids
// share the same key.
// The returned item's key ALIASES the page bytes (review/260831 NB-9): both
// callers are ordering probes that compare and discard while holding the page
// pinned, and copying the key per probe made a binary search allocate O(log n)
// times per insert.
func (f indexFormat) readPageItem(p storage.Page, idx int) (item, error) {
	// C3-S1: AllowDead — this is a binary-search ordering probe; Dead
	// items retain valid key bytes until purged, and result filtering
	// happens at the caller's visibility layer.
	raw, err := pgGetItemRawAllowDead(p, uint16(idx+1))
	if err != nil {
		return item{}, err
	}
	if isPostingRaw(raw) {
		key, tids, perr := f.parsePostingRaw(raw)
		if perr != nil {
			maybeDumpPageOnParseErr(p, "readPageItem: parsePostingRaw")
			return item{}, perr
		}
		var ptr storage.ItemPointer
		if len(tids) > 0 {
			ptr = tids[0]
		}
		// The parsed key already names tids[0] in the tuple format, so the
		// item is self-consistent: this is the posting's FIRST entry, which is
		// what an ordering probe against the run wants.
		return item{ptr: ptr, key: key}, nil
	}
	it, perr := f.parseNoCopy(raw)
	if perr != nil {
		maybeDumpPageOnParseErr(p, "readPageItem: parseItem")
	}
	return it, perr
}

func appendSorted(f indexFormat, items []item, it item) []item {
	idx := sort.Search(len(items), func(i int) bool {
		return f.compare(items[i].key, it.key) >= 0
	})
	// Within a run of entries that share the key, order by heap TID.
	// sort.Search alone lands the new entry at the FRONT of its run, which is
	// fine while every entry is its own plain line pointer but not once the
	// refill re-forms the run into a posting list (M0134-0177): a posting's
	// TID array is defined ascending — _bt_swap_posting calls a non-ascending
	// one corruption, and amcheck checks it. Ordering by (key, heap TID) is
	// also what a heapkeyspace leaf means by "sorted"
	// (postgres/src/backend/access/nbtree/nbtinsert.c, _bt_findinsertloc).
	for idx < len(items) &&
		f.compareKeyAttrs(items[idx].key, it.key) == 0 &&
		compareItemPointers(items[idx].ptr, it.ptr) < 0 {
		idx++
	}
	out := make([]item, len(items)+1)
	copy(out[:idx], items[:idx])
	out[idx] = it
	copy(out[idx+1:], items[idx:])
	return out
}

// resetPageItems clears the page's DATA items while keeping the opaque area
// and the high key intact.
//
// Preserving the high key is not a convenience: since S11.2b the high key is a
// page item at P_HIKEY, and a non-rightmost page that has lost it is
// structurally invalid — P_FIRSTDATAKEY still says data starts at offset 2, so
// the first refilled item would be written into a slot that does not exist yet.
// Every caller (the split and dedup-recovery rewrites, the VACUUM kept-items
// rewrites, WAL replay) rewrites only the data items, so re-installing the
// separator here is exactly right; the split path overwrites it immediately
// afterwards with the new separator.
func resetPageItems(p storage.Page) {
	hk, hasHK, err := PGHighKeyRaw(p)
	if err != nil {
		panic(err)
	}
	h := storage.MustHeader(p)
	h.SetLower(uint16(storage.SizeOfPageHeaderData))
	h.SetUpper(uint16(btSpecialOffset))
	// Zero the in-between bytes for cleanliness; not strictly required.
	// review/260831 NB-8: `clear` on the slice, not a byte-at-a-time loop —
	// this is ~8 KB per page rewrite and page rewrites happen on every split
	// and every vacuum-compaction of a leaf.
	clear(p[storage.SizeOfPageHeaderData:btSpecialOffset])
	if hasHK {
		if err := pgSetHighKeyRaw(p, hk); err != nil {
			panic(err)
		}
	}
}

// Search returns the heap pointer associated with key, if any.
//
// Search takes no tree-wide lock — concurrent Searches and the
// single in-flight Insert run truly in parallel except where they
// touch the same page (and there only transiently, under the
// buffer pool's per-slot content latch). Right-link recovery at
// the leaf catches the case where a split moved our key to the
// right sibling between descent and lookup.
func (bt *BTree) Search(key []byte) (storage.ItemPointer, bool, error) {
	leafBlk, _, err := bt.descendToLeaf(key)
	if err != nil {
		return storage.ItemPointer{}, false, err
	}
	cur := leafBlk
	for {
		slot, err := bt.pinR(cur)
		if err != nil {
			return storage.ItemPointer{}, false, err
		}
		op := readOpaque(slot.Page())
		if op.isUnlinked() {
			// Unlinked since the descent: its range is to the right.
			next := op.Next
			bt.unpinR(slot)
			if next == storage.InvalidBlockNumber {
				return storage.ItemPointer{}, false, nil
			}
			cur = next
			continue
		}
		if keyExceedsHighKey(bt.format(), slot.Page(), key) {
			next := op.Next
			bt.unpinR(slot)
			cur = next
			continue
		}
		items, err := bt.format().pageItems(slot.Page())
		bt.unpinR(slot)
		if err != nil {
			return storage.ItemPointer{}, false, err
		}
		idx := sort.Search(len(items), func(i int) bool {
			return bt.format().compare(items[i].key, key) >= 0
		})
		if idx >= len(items) {
			// M0130-S11.4 slice 3b-2c-ii-B2-c (the flip): the probe can sort
			// before every entry on this page and still have its matches on the
			// next one. Under the blob format that was unreachable — a probe key
			// and an entry key for the same value are the SAME bytes, so descent
			// landed on the page the group starts on. Under the tuple format the
			// probe carries the zero heap TID (minus infinity in the
			// heapkeyspace tiebreak) while the entry carries the row's real one,
			// so a group beginning exactly at a page boundary sits one page to
			// the right of where the probe descends. Upstream has the same shape
			// and answers it the same way: `_bt_binsrch` returns an offset past
			// the end and `_bt_first` steps right (`_bt_stepright`, nbtsearch.c).
			// This terminates for the usual reason a right-walk does: the first
			// item on the next page is >= the probe, so the next iteration
			// either matches or reports absence.
			if op.Next == storage.InvalidBlockNumber {
				return storage.ItemPointer{}, false, nil
			}
			cur = op.Next
			continue
		}
		// compareKeyAttrs, not compare: `Search` asks "is there an entry with
		// these key attributes?", and under the tuple format `compare` also
		// weighs the heap TID, which a search key never carries — full-key
		// equality against a real entry is then impossible by construction and
		// every unique-index probe would report "no such key". This is the
		// grouping question B2-c-vi named, asked at the scan's front door.
		// Identical to the old test under the blob format, where both are
		// `CompareKeys`.
		if bt.format().compareKeyAttrs(items[idx].key, key) != 0 {
			return storage.ItemPointer{}, false, nil
		}
		return items[idx].ptr, true, nil
	}
}

// ScanPos identifies where a RangeScan callback's entry physically lives:
// the leaf block, the 1-based line-pointer slot, and the leaf's pd_lsn AS
// CAPTURED AT SCAN TIME. C3-S2 scan plumbing: the executor records these
// alongside TIDs so the deferred kill pass (S3) can re-latch the leaf and
// re-verify identity keyed on PageLSN (design D7 — a changed LSN means the
// page split/vacuumed/recycled and the pending kill is dropped).
type ScanPos struct {
	Blk     storage.BlockNumber
	Slot    uint16
	PageLSN storage.LSN
}

// CountSearches lets the scans of this handle add their descents to n, as _bt_first
// does to IndexScanInstrumentation.nsearches.
func (bt *BTree) CountSearches(n *int64) { bt.searches = n }

func (bt *BTree) countSearch() {
	if bt.searches != nil {
		*bt.searches++
	}
}

// RangeScanWithPos is RangeScan carrying a ScanPos per callback (C3-S2,
// additive — the plain RangeScan signature and its callers are untouched;
// both share one implementation).
func (bt *BTree) RangeScanWithPos(lo, hi []byte, loExclusive, hiExclusive bool, fn func(key []byte, ptr storage.ItemPointer, pos ScanPos) (bool, error)) error {
	return bt.rangeScanPos(lo, hi, loExclusive, hiExclusive, fn)
}

func (bt *BTree) RangeScan(lo, hi []byte, fn func(key []byte, ptr storage.ItemPointer) (bool, error)) error {
	// Inclusive at both ends: the historical behavior, and what every
	// RangeScan caller (probe/unique/exclusion/IO-scan paths) relies on.
	return bt.rangeScanPos(lo, hi, false, false, func(key []byte, ptr storage.ItemPointer, _ ScanPos) (bool, error) {
		return fn(key, ptr)
	})
}

// RangeScan invokes fn for every (key, ptr) pair where lo ≤ key ≤ hi.
// Either bound may be nil to indicate an open-ended range:
//   - nil lo means no lower bound (scan from the leftmost key).
//   - nil hi means no upper bound (scan through the rightmost key).
//
// fn returning false stops the scan; the returned error from fn aborts
// with that error.
//
// **CONTRACT (M0091-0002):** the `key []byte` passed to `fn` ALIASES
// the still-pinned btree leaf page. `fn` MUST NOT:
//   - retain `key` beyond its return (the page may be unpinned and
//     reused for a different page after the next call);
//   - re-enter THIS btree (would deadlock against our held RLock
//     on the leaf page);
//   - perform long-running I/O (the RLock blocks btree writers on
//     this leaf page only; bounded writer-starvation is acceptable
//     for point lookups / heap-fetch but not for arbitrary I/O).
//
// Callers that need to retain `key` clone it explicitly:
//
//	keyCopy := append([]byte(nil), key...)
//
// All 4 production callers (indexScanOp.Rescan,
// indexOnlyScanOp.Rescan, upsertOp.probeArbiter, and the non-HOT
// UPDATE index-probe in operators_storage.go) are CAT-1 per
// docs/design/0091-0002 — audited 2026-05-11.
//
// RangeScan takes no tree-wide lock; each page is read under the
// buffer pool's per-slot shared content latch. The first leaf is
// reached via descendToLeaf (which already handles right-link
// recovery); subsequent leaves are walked rightward via op.Next.
func (bt *BTree) rangeScanPos(lo, hi []byte, loExclusive, hiExclusive bool, fn func(key []byte, ptr storage.ItemPointer, pos ScanPos) (bool, error)) error {
	return bt.rangeScanPosLeaf(lo, hi, loExclusive, hiExclusive, nil, fn)
}

// RangeScanWithPosLeafFilter is RangeScanWithPos with a per-LEAF admission
// test. When leafFilter is non-nil it is consulted once per leaf page, before
// any entry on that page is parsed, and a false answer skips the page whole.
//
// It exists for the parallel index-only scan (M0134-0189), where every worker
// walks the same leaf chain and must process a disjoint share of it. Filtering
// per ENTRY instead — the obvious shape, and the one measured first — leaves
// each worker parsing all 800k entries of TPC-H's partsupp_pk and made the
// parallel scan SLOWER than the serial one (1.6s -> 4.5s): skipped work has to
// be skipped before it is done, not after. With the page-level test a worker
// still pins every leaf (cheap, buffer-cached) but parses only its own.
//
// leafFilter must be a pure function of the block number: it is called once per
// leaf per scan, and the scan does not revisit a page it declined.
func (bt *BTree) RangeScanWithPosLeafFilter(lo, hi []byte, loExclusive, hiExclusive bool, leafFilter func(storage.BlockNumber) bool, fn func(key []byte, ptr storage.ItemPointer, pos ScanPos) (bool, error)) error {
	return bt.rangeScanPosLeaf(lo, hi, loExclusive, hiExclusive, leafFilter, fn)
}

func (bt *BTree) rangeScanPosLeaf(lo, hi []byte, loExclusive, hiExclusive bool, leafFilter func(storage.BlockNumber) bool, fn func(key []byte, ptr storage.ItemPointer, pos ScanPos) (bool, error)) error {
	bt.countSearch()
	cur, err := bt.descendToLowerBound(lo, loExclusive)
	if err != nil {
		return err
	}
	for cur != storage.InvalidBlockNumber {
		slot, err := bt.pinR(cur)
		if err != nil {
			return err
		}
		op := readOpaque(slot.Page())
		// _bt_readnextpage skips P_IGNORE pages: a leaf unlinked after the
		// descent or after its left sibling's link was read.
		if op.isUnlinked() {
			next := op.Next
			bt.unpinR(slot)
			cur = next
			continue
		}
		// Recovery on the first iteration: descendToLeaf may
		// have returned a leaf that has since been split. Skip
		// rightward until we land on a page whose key range
		// covers `lo` (or we run out of pages).
		// When lo is nil, keyExceedsHighKey(page, nil) is always false
		// (nil compares less than any real key), so we never skip — correct.
		if lo != nil && lowerBoundPastPage(bt.format(), slot.Page(), lo, loExclusive) {
			next := op.Next
			bt.unpinR(slot)
			cur = next
			continue
		}
		// Per-leaf admission (M0134-0189). AFTER the high-key recovery skip so
		// a declined page is one this scan would really have read, and BEFORE
		// PGDataItemCount so declining costs the pin and nothing else.
		if leafFilter != nil && !leafFilter(cur) {
			next := op.Next
			bt.unpinR(slot)
			cur = next
			continue
		}
		// M0091-0002: parse + invoke fn WHILE the pin is held.
		// Pre-fix this loop copied every slot's raw bytes to a
		// per-slot []byte ("append([]byte(nil), r...)") so the
		// pin could be released before fn ran — ~400 allocations
		// per point-lookup leaf-page visit, driving 13 % of
		// allocations in the select-only pprof. All current
		// callers are CAT-1 (see contract above); none retain
		// key beyond fn, none re-enter the btree.
		nextBlk := op.Next
		stop, fnErr := bt.scanLeafItems(slot, cur, lo, hi, loExclusive, hiExclusive, nil, fn)
		bt.unpinR(slot)
		if fnErr != nil {
			return fnErr
		}
		if stop {
			return nil
		}
		cur = nextBlk
	}
	return nil
}

// scanLeafItems invokes fn for every in-range entry on the already-pinned
// leaf `slot` (physical block `cur`), in leaf order, applying the lo/hi
// bounds with the rules the range scans document above. Shared by the
// eager rangeScanPosLeaf walk and the resumable ScanCursor (M0142-0005b)
// so both apply byte-identical bound semantics. The fn contract is the
// RangeScan one: `key` aliases the still-pinned page and must not be
// retained, fn must not re-enter this btree.
//
// Returns stop=true when the scan must not continue rightward: the hi
// bound was reached, fn declined, or fn errored (the error is returned
// alongside stop).
//
// skip, when non-nil, is the cursor's within-page jump (ScanCursor.SkipTo,
// PG's pstate.skip): fn may set it to a later slot, and the walk resumes
// there instead of at the next slot. It is honoured only without a hi bound,
// so a jump can never step over the entry that would have ended the scan.
func (bt *BTree) scanLeafItems(slot *storage.Slot, cur storage.BlockNumber, lo, hi []byte, loExclusive, hiExclusive bool, skip *uint16, fn func(key []byte, ptr storage.ItemPointer, pos ScanPos) (bool, error)) (stop bool, err error) {
	if hi != nil {
		skip = nil
	}
	count, countErr := PGDataItemCount(slot.Page())
	if countErr != nil {
		return false, nil
	}
	pageLSN := storage.MustHeader(slot.Page()).LSN()
	for s := bt.leafScanStart(slot.Page(), count, lo, loExclusive); s <= uint16(count); s++ {
		// M0091-0002: NoCopy aliases the still-pinned
		// page; we never retain it past `fn`'s return,
		// and the pin is held across this whole loop.
		r, rawErr := pgGetItemRawNoCopy(slot.Page(), s)
		if rawErr != nil {
			// Includes ItemIDDead slots (ErrUnsupportedItem):
			// C3-S1 — dead entries are invisible to scans.
			continue
		}
		if isPostingRaw(r) {
			// Posting items still allocate inside
			// parsePostingRaw (TID slice + key copy).
			// Out-of-scope for M0091; pgbench pkey is
			// non-posting so this branch doesn't fire
			// in the target workload.
			key, tids, perr := bt.format().parsePostingRaw(r)
			if perr != nil {
				continue
			}
			if lo != nil {
				// Exclusive lower bound: skip the whole equal-key group,
				// so compare attribute-only (compareHigh) — the zero-TID
				// probe bound is PLUS infinity among its duplicates under
				// `compare`, which would keep the boundary group. The
				// inclusive form keeps `compare`: it starts at the first
				// duplicate. M0134-0001 S4.
				if loExclusive {
					if bt.format().compareHigh(key, lo) <= 0 {
						continue
					}
				} else if bt.format().compare(key, lo) < 0 {
					continue
				}
				// Leaf order: every later entry passes too (the
				// monotone predicate leafScanStart binary-searches), so
				// the rest of the leaf skips the test (M0122-0012
				// slice 57).
				lo = nil
			}
			// compareHigh, not compare: a bound naming only a prefix of
			// the key attributes is PLUS infinity beyond them (see
			// pgkeycmp.go, slice 3b-2c-ii-B2-c-i). Identical to compare
			// for the blob format. An EXCLUSIVE upper bound stops at the
			// boundary key itself (>= 0). M0134-0001 S4.
			if hi != nil {
				if hiExclusive {
					if bt.format().compareHigh(key, hi) >= 0 {
						return true, nil
					}
				} else if bt.format().compareHigh(key, hi) > 0 {
					return true, nil
				}
			}
			for _, tid := range tids {
				ok, ferr := fn(key, tid, ScanPos{Blk: cur, Slot: s, PageLSN: pageLSN})
				if ferr != nil {
					return true, ferr
				}
				if !ok {
					return true, nil
				}
				if skip != nil && *skip != 0 {
					break
				}
			}
		} else {
			// M0091-0002: parseItemNoCopy aliases the
			// page; key MUST NOT be retained by fn.
			it, perr := bt.format().parseNoCopy(r)
			if perr != nil {
				continue
			}
			if lo != nil {
				// Exclusive lower bound: see the posting branch above.
				if loExclusive {
					if bt.format().compareHigh(it.key, lo) <= 0 {
						continue
					}
				} else if bt.format().compare(it.key, lo) < 0 {
					continue
				}
				lo = nil // see the posting branch above
			}
			// compareHigh: see the posting branch above. An EXCLUSIVE
			// upper bound stops at the boundary key itself.
			if hi != nil {
				if hiExclusive {
					if bt.format().compareHigh(it.key, hi) >= 0 {
						return true, nil
					}
				} else if bt.format().compareHigh(it.key, hi) > 0 {
					return true, nil
				}
			}
			ok, ferr := fn(it.key, it.ptr, ScanPos{Blk: cur, Slot: s, PageLSN: pageLSN})
			if ferr != nil {
				return true, ferr
			}
			if !ok {
				return true, nil
			}
		}
		if skip != nil && *skip != 0 {
			if *skip > s+1 {
				s = *skip - 1
			}
			*skip = 0
		}
	}
	return false, nil
}

// leafBinarySearch gates leafScanStart (M0146-0088); the equivalence test
// flips it to compare the binary-search start against the linear walk.
var leafBinarySearch = true

// leafScanStartMinItems is the item count below which a linear walk from
// slot 1 is as cheap as the binary search.
const leafScanStartMinItems = 8

// leafScanStart returns the first data slot scanLeafItems has to examine for
// the lower bound lo — _bt_binsrch's role in _bt_first/_bt_readpage
// (nbtsearch.c), which binary-searches the leaf for the first item >= the scan
// key instead of comparing every item from the left (M0146-0088).
//
// The test is scanLeafItems' own skip predicate: compare(key, lo) < 0 for an
// inclusive bound, compareHigh(key, lo) <= 0 for an exclusive one. Both use the
// index's comparator, and a leaf's items are in that order, so the predicate is
// true for a prefix of the slots and false after it. The loop starting at the
// returned slot therefore yields exactly the entries a walk from slot 1 would.
// An LP_DEAD item keeps its key and its place in that order and is read with
// AllowDead for the comparison (the scan loop still skips it). Any item the
// search cannot read or parse makes it fall back to slot 1.
func (bt *BTree) leafScanStart(p storage.Page, count int, lo []byte, loExclusive bool) uint16 {
	if lo == nil || !leafBinarySearch || count < leafScanStartMinItems {
		return 1
	}
	f := bt.format()
	pp, err := newPageProbe(p)
	if err != nil {
		return 1
	}
	tuple := f.tupleKeys()
	skip := func(s int) (skipped, ok bool) {
		r, err := pp.rawAllowDead(uint16(s))
		if err != nil {
			return false, false
		}
		var key []byte
		if isPostingRaw(r) {
			k, _, perr := f.parsePostingRaw(r)
			if perr != nil {
				return false, false
			}
			key = k
		} else if tuple {
			// C28: the tuple is its own key; compare it in place.
			if !probeTupleOK(r) {
				return false, false
			}
			key = r
		} else {
			it, perr := f.parseNoCopy(r)
			if perr != nil {
				return false, false
			}
			key = it.key
		}
		if loExclusive {
			return f.compareHigh(key, lo) <= 0, true
		}
		return f.compare(key, lo) < 0, true
	}
	low, high := 1, count+1 // first slot in [low, high) that is not skipped
	for low < high {
		mid := int(uint(low+high) >> 1)
		skipped, ok := skip(mid)
		if !ok {
			return 1
		}
		if skipped {
			low = mid + 1
		} else {
			high = mid
		}
	}
	return uint16(low)
}

// ScanCursor is a resumable, leaf-grain range scan (M0142-0005b): where
// RangeScanWithPosLeafFilter walks the entire matching leaf chain inside
// one call, a cursor delivers one leaf page's in-range entries per Next
// call, so a consumer that stops early never pays to walk leaves it never
// needed — the laziness PG's index_getnext_tid gives nodeIndexscan.c
// (nbtree's _bt_next/_bt_steppage). The descent happens once at
// construction; no pin or latch is held across calls, so the unpin→pin
// leaf-boundary window — and its split exposure — is identical to the
// eager scan's: only the next block number is remembered, read fresh from
// op.Next each call, so a split that inserted a new right sibling is
// discovered exactly as the eager walk discovers it.
type ScanCursor struct {
	bt *BTree
	// lo/hi are the same encoded bounds the eager scans take; both are
	// retained (not copied — callers pass scan-key bytes that outlive the
	// scan) for the per-item bound checks on every leaf.
	lo, hi                   []byte
	loExclusive, hiExclusive bool
	leafFilter               func(storage.BlockNumber) bool
	next                     storage.BlockNumber // InvalidBlockNumber once exhausted
	last                     storage.BlockNumber // the leaf read last, 0 = none
	// page is the leaf Next is walking, set only while fn runs (LeafLastKey).
	page storage.Page
	// skip is the within-page jump fn requested (SkipTo); 0 = none.
	skip uint16
}

// LeafLastKey returns the key of the last data item on the leaf the current
// Next call is walking — PG's finaltup, the tuple _bt_advance_array_keys
// tests to decide that no tuple left on the page can satisfy the advanced
// array keys and that a new primitive index scan should start
// (nbtutils.c, "Proactively check finaltup"). Upstream uses the page's high
// key; every data item orders at or below it, so the last item is the
// tighter test. Valid only inside Next's fn: the key aliases the pinned page.
// An LP_DEAD item keeps its place in key order, so it counts. ok is false on
// an empty or unreadable leaf, or outside fn.
func (c *ScanCursor) LeafLastKey() (key []byte, ok bool) {
	n := c.LeafItemCount()
	if n == 0 {
		return nil, false
	}
	return c.LeafKeyAt(uint16(n))
}

// LeafItemCount is the number of data items on the leaf the current Next call
// is walking (0 outside fn or on an unreadable leaf); data slots run 1..n,
// as ScanPos.Slot numbers them.
func (c *ScanCursor) LeafItemCount() int {
	if c.page == nil {
		return 0
	}
	count, err := PGDataItemCount(c.page)
	if err != nil {
		return 0
	}
	return count
}

// SkipTo asks the walk of the current leaf to continue at data slot slot,
// passing over the slots between — PG's pstate.skip, which _bt_readpage
// honours after _bt_checkkeys_look_ahead found a later tuple still before the
// scan's array keys (nbtsearch.c / nbtutils.c). Only a forward jump on a
// cursor without a hi bound takes effect; valid only inside Next's fn.
func (c *ScanCursor) SkipTo(slot uint16) { c.skip = slot }

// LeafKeyAt returns the key of data slot slot on the leaf the current Next
// call is walking — LeafLastKey's read at any slot, with the same rules (an
// LP_DEAD item keeps its place in key order; valid only inside fn).
func (c *ScanCursor) LeafKeyAt(slot uint16) (key []byte, ok bool) {
	if c.page == nil || slot == 0 {
		return nil, false
	}
	r, err := pgGetItemRawAllowDeadNoCopy(c.page, slot)
	if err != nil {
		return nil, false
	}
	if isPostingRaw(r) {
		k, _, perr := c.bt.format().parsePostingRaw(r)
		return k, perr == nil
	}
	it, perr := c.bt.format().parseNoCopy(r)
	return it.key, perr == nil
}

// NewScanCursor descends once to the leaf that could contain lo — the
// same descent rangeScanPosLeaf performs — and returns a cursor ready to
// walk rightward from it. A nil lo means "scan from the leftmost leaf",
// matching the eager scans.
func (bt *BTree) NewScanCursor(lo, hi []byte, loExclusive, hiExclusive bool, leafFilter func(storage.BlockNumber) bool) (*ScanCursor, error) {
	c := &ScanCursor{}
	if err := bt.ResetScanCursor(c, lo, hi, loExclusive, hiExclusive, leafFilter); err != nil {
		return nil, err
	}
	return c, nil
}

// ResetScanCursor re-aims an existing cursor: the descent NewScanCursor
// performs, into c instead of a new cursor. A skip scan starts a new
// primitive index scan per prefix group — TPC-DS Q72 starts ~0.86M of them —
// and PG reuses its one BTScanOpaque across them (btbeginscan allocates it
// once; _bt_first re-runs per primitive scan), where a fresh ScanCursor per
// descent was over half of Q72's per-run allocation (M0122-0012 slice 77).
// c must not be in use: a Next call on it has returned. On an error c is left
// unchanged.
func (bt *BTree) ResetScanCursor(c *ScanCursor, lo, hi []byte, loExclusive, hiExclusive bool, leafFilter func(storage.BlockNumber) bool) error {
	bt.countSearch()
	cur, err := bt.descendToLowerBound(lo, loExclusive)
	if err != nil {
		return err
	}
	*c = ScanCursor{
		bt:          bt,
		lo:          lo,
		hi:          hi,
		loExclusive: loExclusive,
		hiExclusive: hiExclusive,
		leafFilter:  leafFilter,
		next:        cur,
	}
	return nil
}

// NextWindow aims c at another range, as ResetScanCursor does, but goes on with the
// leaf that c read last if the range begins on it: _bt_advance_array_keys starts a new
// primitive scan only if the next array key is not on the current page.
func (bt *BTree) NextWindow(c *ScanCursor, lo, hi []byte, loExclusive, hiExclusive bool, leafFilter func(storage.BlockNumber) bool) error {
	stays := false
	if c.bt == bt {
		var err error
		if stays, err = bt.beginsOn(c.last, lo, loExclusive); err != nil {
			return err
		}
	}
	if !stays {
		return bt.ResetScanCursor(c, lo, hi, loExclusive, hiExclusive, leafFilter)
	}
	*c = ScanCursor{bt: bt, lo: lo, hi: hi, loExclusive: loExclusive, hiExclusive: hiExclusive, leafFilter: leafFilter, next: c.last, last: c.last}
	return nil
}

// beginsOn says that the first entry from lo on, if there is one, is on the leaf blk
// or on a page split off it since: an entry before lo is there, and lo is not behind
// the high key.
func (bt *BTree) beginsOn(blk storage.BlockNumber, lo []byte, loExclusive bool) (bool, error) {
	if blk == 0 || lo == nil {
		return false, nil
	}
	slot, err := bt.pinR(blk)
	if err != nil {
		return false, err
	}
	defer bt.unpinR(slot)
	op := readOpaque(slot.Page())
	if op.isUnlinked() || !op.IsLeaf() || lowerBoundPastPage(bt.format(), slot.Page(), lo, loExclusive) {
		return false, nil
	}
	c := ScanCursor{bt: bt, page: slot.Page()}
	first, ok := c.LeafKeyAt(1)
	return ok && bt.CompareLowBound(first, lo) < 0, nil
}

// ScanWindow is RangeScanWithPosLeafFilter for the next of several ranges.
func (bt *BTree) ScanWindow(c *ScanCursor, lo, hi []byte, loExclusive, hiExclusive bool, leafFilter func(storage.BlockNumber) bool, fn func(key []byte, ptr storage.ItemPointer, pos ScanPos) (bool, error)) error {
	if err := bt.NextWindow(c, lo, hi, loExclusive, hiExclusive, leafFilter); err != nil {
		return err
	}
	for {
		if ok, err := c.Next(fn); err != nil || !ok {
			return err
		}
	}
}

// Next reads exactly one admitted leaf page: every in-range entry on it
// is delivered to fn in leaf order under the same bound rules and the
// same fn contract as RangeScanWithPos (the key argument aliases the
// pinned page; do not retain it). Leaves declined by leafFilter — and the
// descendToLeaf high-key recovery skips — are walked internally, so one
// call can legitimately run fn zero times.
//
// Next returns ok=true when it processed a leaf (entries delivered or
// not) and ok=false once the leaf chain is exhausted. If fn returns
// false or an error, or the hi bound is hit mid-leaf, the scan ends: the
// cursor is left exhausted. Mid-leaf resumption is deliberately absent —
// leaf grain is what keeps the split/correctness envelope identical to
// the eager walk's.
func (c *ScanCursor) Next(fn func(key []byte, ptr storage.ItemPointer, pos ScanPos) (bool, error)) (bool, error) {
	for c.next != storage.InvalidBlockNumber {
		cur := c.next
		slot, err := c.bt.pinR(cur)
		if err != nil {
			c.next = storage.InvalidBlockNumber
			return false, err
		}
		op := readOpaque(slot.Page())
		// Same P_IGNORE skip as the eager walk (isUnlinked).
		if op.isUnlinked() {
			c.next = op.Next
			c.bt.unpinR(slot)
			continue
		}
		// Same high-key recovery skip as the eager walk (applies
		// meaningfully to the first leaf descendToLeaf returned; harmless
		// on later leaves, whose key ranges all exceed lo).
		if c.lo != nil && lowerBoundPastPage(c.bt.format(), slot.Page(), c.lo, c.loExclusive) {
			c.next = op.Next
			c.bt.unpinR(slot)
			continue
		}
		if c.leafFilter != nil && !c.leafFilter(cur) {
			c.next = op.Next
			c.bt.unpinR(slot)
			continue
		}
		nextBlk := op.Next
		c.last = cur
		c.page = slot.Page()
		c.skip = 0
		stop, ferr := c.bt.scanLeafItems(slot, cur, c.lo, c.hi, c.loExclusive, c.hiExclusive, &c.skip, fn)
		c.page = nil
		c.bt.unpinR(slot)
		if ferr != nil {
			c.next = storage.InvalidBlockNumber
			return false, ferr
		}
		if stop {
			c.next = storage.InvalidBlockNumber
		} else {
			c.next = nextBlk
		}
		return true, nil
	}
	return false, nil
}
