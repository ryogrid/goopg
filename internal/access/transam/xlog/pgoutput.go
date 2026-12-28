// `pgoutput` output plugin for the M0008 logical-decoding
// pipeline.
//
// PgOutput implements the `OutputPlugin` interface
// (`Begin` / `Change` / `Commit`) and emits messages whose byte
// shape matches upstream PostgreSQL's pgoutput v1 protocol. The
// per-message layouts are pinned in
// docs/design/0008-0002-pgoutput-plugin.md.
//
// v0 covers the message types the M0008 DoD requires:
//
//   - `B` Begin    (per-xact prologue)
//   - `C` Commit   (per-xact epilogue)
//   - `R` Relation (one per relation per session, lazy-emitted
//                   on the first change touching that rel)
//   - `I` Insert
//   - `D` Delete   (needs an old tuple; skipped without one)
//
// `U` Update is deferred: v0's executor emits UPDATE as a paired
// HeapDelete + HeapInsert and the reorder buffer doesn't yet
// fold them. TRUNCATE / TYPE / 2PC / streaming-mode messages are
// out of scope for this milestone. MESSAGE frame wire support is
// available through Message; SQL-level logical-message WAL production
// remains a separate continuation.

package xlog

import (
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/goopg/goopg/internal/access/common/varatt"
	"github.com/goopg/goopg/internal/access/common/pglz"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/nodes"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/utils/adt/aclitem"
	"github.com/goopg/goopg/internal/utils/adt/array"
	"github.com/goopg/goopg/internal/utils/adt/cash"
	"github.com/goopg/goopg/internal/utils/adt/datetime"
	"github.com/goopg/goopg/internal/utils/adt/fixedgeo"
)

// pgoutput message kinds. Mirror upstream's
// `LOGICAL_REP_MSG_*` constants from
// postgres/src/include/replication/logicalproto.h.
const (
	pgoBegin    = 'B'
	pgoCommit   = 'C'
	pgoRelation = 'R'
	pgoInsert   = 'I'
	pgoDelete   = 'D'
	pgoUpdate   = 'U'
	pgoTruncate = 'T'
	pgoMessage  = 'M'
	pgoType     = 'Y'
)

// pgoutput TRUNCATE option-bit constants. Mirror upstream's
// `TRUNCATE_CASCADE` / `TRUNCATE_RESTART_SEQS` in
// postgres/src/include/replication/logicalproto.h. The byte is a
// bitmask: bit 0 = CASCADE, bit 1 = RESTART IDENTITY.
const (
	pgoTruncateCascade     byte = 0x01
	pgoTruncateRestartSeqs byte = 0x02
)

// pgoutput tuple-column status bytes. Mirror upstream's
// `LOGICALREP_COLUMN_*` constants.
const (
	pgoColNull = 'n'
	pgoColText = 't'
	// pgoColUnchanged is LOGICALREP_COLUMN_UNCHANGED: an out-of-line value
	// the change did not touch.
	pgoColUnchanged = 'u'
)

// RelationFilter decides whether a given (relation, change kind)
// pair should be emitted to the wire. Used by PgOutput to apply
// the publication-membership rules a real subscriber expects:
// `CREATE PUBLICATION p FOR TABLE t1, t2` means changes to t1 /
// t2 land on the wire and changes to other tables don't, with
// the publish=insert,update,delete flags filtering at the
// change-kind level. nil filter = pass everything.
type RelationFilter interface {
	Allows(rel *RelationDef, kind ChangeKind) bool
}

// PositionedFilter is implemented by a RelationFilter that depends on the place
// of a change in the WAL. SetPosition is called before the change that ends at
// lsn, and returns whether the answers may differ from those for the one before:
// the Relation messages are then sent again, as after an invalidation.
type PositionedFilter interface {
	SetPosition(lsn uint64) (changed bool)
}

// GenColsFilter is implemented by a RelationFilter that knows the
// publications' publish_generated_columns: PublishesStoredGenerated
// reports whether rel's publications publish its STORED generated columns
// (pgoutput's include_gencols_type = PUBLISH_GENCOLS_STORED).
type GenColsFilter interface {
	PublishesStoredGenerated(rel *RelationDef) bool
}

// ColumnListFilter is implemented by a RelationFilter that knows the
// publications' column lists: ColumnList returns rel's published column
// names when every covering publication has a list (their union), and
// ok = false when some publication publishes the whole table.
type ColumnListFilter interface {
	ColumnList(rel *RelationDef) (cols []string, ok bool)
}

// ColumnListChecker is implemented by a RelationFilter that can tell when
// the publications covering a relation give it different column lists:
// pgoutput_column_list_init raises an ERROR for such a relation, which ends
// the stream. M0149-0060.
type ColumnListChecker interface {
	CheckColumnLists(rel *RelationDef) error
}

// PgOutput emits logical-replication messages to an io.Writer in
// upstream pgoutput's wire format. One PgOutput per active
// logical slot; not goroutine-safe (the `SlotDecoder` loop is
// sequential by design).
type PgOutput struct {
	snap *CatalogSnapshot
	w    io.Writer

	// emittedRel tracks which relation OIDs have already had
	// their `R` message sent in this session. The first Change
	// touching a relation emits `R` ahead of the per-row
	// message; subsequent changes skip it. Mirrors upstream's
	// `relsynced` set.
	emittedRel map[uint32]struct{}

	// filter, when non-nil, gates every Change emission against
	// publication-membership rules. SetFilter installs it; nil
	// (the default) means "ship every change for every relation
	// in the snapshot" — useful for tests and for the
	// catalog-only initial scaffolding before publications
	// existed.
	filter RelationFilter

	// commitStart is the current transaction's commit record start LSN
	// (SetCommitStart), 0 when unknown.
	commitStart uint64

	// conv, while a change is written, maps the leaf tuple being published
	// via its root onto the root's column layout (nil: same layout).
	conv *tupleConv

	// messages is pgoutput's "messages" option: logical decoding
	// messages are written only when the subscriber asked for them
	// (pgoutput_message returns early otherwise).
	messages bool

	// Streaming of in-progress transactions (pgoutput "streaming" option,
	// stream_*_cb). parallel is streaming = parallel, whose stream abort
	// carries the abort LSN and time. Inside a stream segment every change
	// message carries streamXid after its type byte, and emittedRel is the
	// streamed transaction's own relation set (RelationSyncEntry's
	// streamed_txns): a schema sent inside a stream counts for the session
	// only once that transaction commits. M0149-0063a.
	streaming, parallel bool
	// twoPhase is the "two_phase" option (M0149-0068a).
	twoPhase  bool
	inStream  bool
	streamXid storage.TransactionID
	// changeXid is the subtransaction xid of the change being written
	// (Change.SubXID), 0 for a top-level change. M0149-0064.
	changeXid  storage.TransactionID
	sessionRel map[uint32]struct{}
	streamRel  map[storage.TransactionID]map[uint32]struct{}

	// txn is the plain transaction being replayed (PGOutputTxnData); nil
	// outside one, and for a streamed or two-phase transaction, whose
	// start messages are never held back. M0149-0080i.
	txn *pgoTxn
	// onSkipped is told that a transaction was not sent (SetSkippedHook).
	onSkipped func() error
	// logger receives the plugin's DEBUG1 messages (SetLogger).
	logger *slog.Logger
}

// SetLogger sets where the plugin's elog(DEBUG1) messages go. The server
// must pass its own logger: log_min_messages does not affect slog's default.
func (p *PgOutput) SetLogger(l *slog.Logger) {
	if l != nil {
		p.logger = l
	}
}

// pgoTxn is PGOutputTxnData: the BEGIN goes out with the first change that
// is sent, so a transaction that publishes nothing sends nothing.
type pgoTxn struct {
	xid       storage.TransactionID
	commitLSN uint64
	sentBegin bool
}

// SetSkippedHook sets the callback for a transaction that was not sent
// (OutputPluginUpdateProgress with skipped_xact = true).
func (p *PgOutput) SetSkippedHook(fn func() error) { p.onSkipped = fn }

// NewPgOutput constructs a plugin that writes pgoutput messages
// to `w`. `snap` is the slot-creation-time HISTORIC catalog
// view from `BuildCatalogSnapshot`; the plugin uses it to
// resolve column descriptors when encoding tuples and to emit
// relation metadata on the first reference.
func NewPgOutput(snap *CatalogSnapshot, w io.Writer) *PgOutput {
	return &PgOutput{
		snap:       snap,
		w:          w,
		emittedRel: map[uint32]struct{}{},
		logger:     slog.Default(),
	}
}

// SetFilter installs a publication-membership filter. Call once
// at construction time — the SlotDecoder loop is sequential, so
// changing the filter mid-stream isn't supported. Pass nil to
// clear an existing filter.
func (p *PgOutput) SetFilter(f RelationFilter) {
	p.filter = f
}

// Begin is pgoutput_begin_txn: it sends nothing, because the BEGIN waits for
// the transaction's first published change (sendBegin).
func (p *PgOutput) Begin(xid storage.TransactionID, commitLSN uint64) error {
	p.txn = &pgoTxn{xid: xid, commitLSN: commitLSN}
	return nil
}

// sendBegin is pgoutput_send_begin, called before anything is written for a
// transaction: it emits the per-xact `B` prologue unless it already went out
// or the transaction is streamed or two-phase. final_lsn = commitLSN
// matches what upstream's reorder buffer passes (the WAL
// position of the commit record). commit_time is captured at
// emission time — v0 doesn't yet stamp xact-end records with
// the commit timestamp, so the plugin uses time.Now(). Apply
// workers don't depend on commit_time being the exact original.
func (p *PgOutput) sendBegin() error {
	if p.txn == nil || p.txn.sentBegin {
		return nil
	}
	p.txn.sentBegin = true
	_, err := p.w.Write(EncodeBegin(p.txn.xid, p.finalLSN(p.txn.commitLSN)))
	return err
}

// EncodeBegin is logicalrep_write_begin: 'B' final_lsn commit_time xid.
func EncodeBegin(xid storage.TransactionID, finalLSN uint64) []byte {
	buf := make([]byte, 0, 21)
	buf = append(buf, pgoBegin)
	buf = appendUint64(buf, finalLSN)
	buf = appendUint64(buf, pgoTimestamp(time.Now()))
	return appendUint32(buf, uint32(xid))
}

// SetCommitStart implements CommitStartAware.
func (p *PgOutput) SetCommitStart(lsn uint64) { p.commitStart = lsn }

// finalLSN is the commit record's start (Begin final_lsn / Commit
// commit_lsn), falling back to its end when the decoder did not say.
func (p *PgOutput) finalLSN(commitEnd uint64) uint64 {
	if p.commitStart != 0 {
		return p.commitStart
	}
	return commitEnd
}

// Commit is pgoutput_commit_txn: a transaction whose BEGIN never went out
// sends no COMMIT either. Otherwise it emits the per-xact `C` epilogue.
// flags is fixed at 0 (upstream documents the field as "unused for now").
// commit_lsn is the commit record's start and end_lsn its end
// (logicalrep_write_commit; M0149-0061b).
func (p *PgOutput) Commit(xid storage.TransactionID, commitLSN uint64) error {
	txn := p.txn
	p.txn = nil
	if txn != nil && !txn.sentBegin {
		if p.onSkipped != nil {
			if err := p.onSkipped(); err != nil {
				return err
			}
		}
		p.logger.Debug("skipped replication of an empty transaction with XID: " + strconv.FormatUint(uint64(xid), 10))
		return nil
	}
	buf := make([]byte, 0, 26)
	buf = append(buf, pgoCommit)
	buf = append(buf, 0) // flags
	buf = appendUint64(buf, p.finalLSN(commitLSN))
	buf = appendUint64(buf, commitLSN) // end_lsn
	buf = appendUint64(buf, pgoTimestamp(time.Now()))
	_, err := p.w.Write(buf)
	return err
}

// Message emits a protocol-v1 pgoutput MESSAGE frame. Logical messages carry
// extension-defined bytes rather than a relation change, so they do not need a
// catalog snapshot or relation descriptor. transactional controls bit zero of
// the flags field; callers must preserve PostgreSQL's ordering rule by placing
// transactional messages between their surrounding Begin and Commit frames.
//
// The shape mirrors logicalrep_write_message in PostgreSQL's proto.c:
// 'M' | flags(1) | lsn(8) | prefix(NUL) | size(4) | payload.
func (p *PgOutput) Message(transactional bool, lsn uint64, prefix string, payload []byte) error {
	buf := make([]byte, 0, 14+len(prefix)+len(payload))
	buf = append(buf, pgoMessage)
	var flags byte
	if transactional {
		flags = 0x01 // MESSAGE_TRANSACTIONAL
	}
	buf = append(buf, flags)
	buf = appendUint64(buf, lsn)
	buf = appendCString(buf, prefix)
	buf = appendUint32(buf, uint32(len(payload)))
	buf = append(buf, payload...)
	_, err := p.writeChange(buf)
	return err
}

// SetMessages sets pgoutput's "messages" option.
func (p *PgOutput) SetMessages(on bool) { p.messages = on }

// LogicalMessage is pgoutput_message: when the "messages" option is on it
// writes the MESSAGE frame (logicalrep_write_message); otherwise it drops the
// message. Implements MessagePlugin.
func (p *PgOutput) LogicalMessage(_ storage.TransactionID, lsn uint64, transactional bool, prefix string, content []byte) error {
	if !p.messages {
		return nil
	}
	if transactional {
		if err := p.sendBegin(); err != nil {
			return err
		}
	}
	return p.Message(transactional, lsn, prefix, content)
}

// Change emits `R` (if not yet sent) followed by `I` or `D`.
// Unknown relations (not present in the snapshot) are skipped —
// they were created after slot creation and are out of v0's
// scope.
func (p *PgOutput) Change(c Change) error {
	p.changeXid = c.SubXID
	defer func() { p.changeXid = 0 }()
	if c.Kind == ChangeTruncate {
		return p.truncate(c)
	}
	rel, changed, ok := p.snap.CurrentAt(c.Rel, c.LSN)
	if changed {
		// The relation's schema changed since its Relation message
		// went out: send it again before this change (pgoutput's
		// schema_sent = false after an invalidation). M0149-0042b.
		delete(p.emittedRel, rel.OID)
	}
	if !ok {
		// Future loop: surface this as an error once schema
		// changes are honoured. For now skip silently — the
		// classifier already filtered everything actionable.
		return nil
	}
	leaf := rel
	defer func() { p.dropToast(leaf, c) }()
	if !relationIsPublishable(rel) {
		// System catalogs never reach the output plugin: reorderbuffer.c
		// skips a change whose relation is not RelationIsLogicallyLogged
		// (IsCatalogRelation), and pgoutput_change returns early for a
		// relation that is not is_publishable_relation. A FOR ALL TABLES
		// filter would otherwise admit catalog rows — e.g. the pg_type /
		// pg_class rows an ALTER TABLE writes — and encoding them killed
		// the walsender. M0149-0042b.
		return nil
	}
	p.positionFilter(c.LSN)
	if p.filter != nil && !p.filter.Allows(rel, c.Kind) {
		// Out of the slot's publication set (or excluded by
		// publish=... flags). No `R` is emitted either —
		// subscribers never need a relation descriptor for
		// changes they'll never receive.
		return nil
	}
	if c.Kind == ChangeDelete && len(c.OldTuple) == 0 {
		// A DELETE can't be published without an old tuple, which is
		// missing when the table has no replica identity. goopg sent a
		// 'K' tuple with no columns. M0149-0080i.
		p.logger.Debug("didn't send DELETE change because of missing oldtuple")
		return nil
	}
	// publish_via_partition_root: the change goes out as the topmost
	// published ancestor's (get_rel_sync_entry publish_as_relid). The
	// tuple bytes are the leaf's, so the substitution needs the same column
	// layout; PG converts through an attribute map (ledgered).
	// M0149-0057d.
	if vf, ok := p.filter.(ViaRootFilter); ok {
		if oid, ok := vf.PublishAsAncestor(rel); ok {
			if root, rchanged, rok := p.snap.CurrentAt(storage.RelFileNode{RelOid: oid}, c.LSN); rok {
				// A leaf laid out differently from the root (columns in
				// another order) is converted through an attribute map,
				// as get_rel_sync_entry's attrmap does. M0149-0061b.
				conv, cok := (*tupleConv)(nil), sameTupleLayout(rel, root)
				if !cok {
					conv, cok = newTupleConv(rel, root)
				}
				if cok {
					if rchanged {
						delete(p.emittedRel, root.OID)
					}
					rel = root
					p.conv = conv
					defer func() { p.conv = nil }()
				}
			}
		}
	}
	// get_rel_sync_entry's pgoutput_column_list_init: differing column
	// lists across the publications are an ERROR. M0149-0060.
	if cc, ok := p.filter.(ColumnListChecker); ok {
		if err := cc.CheckColumnLists(rel); err != nil {
			return err
		}
	}
	// Row filter (pgoutput_row_filter), before the Relation message: a
	// filtered-out change sends nothing, and an UPDATE may go out as an
	// INSERT or a DELETE. M0149-0059c.
	outcome, err := p.applyRowFilter(rel, c)
	if err != nil {
		return fmt.Errorf("pgoutput: row filter for %q: %w", rel.Name, err)
	}
	if outcome == rowFilterSkip {
		return nil
	}
	// The change will be sent, so the BEGIN goes first (pgoutput_change).
	if err := p.sendBegin(); err != nil {
		return err
	}
	if _, ok := p.emittedRel[rel.OID]; !ok {
		if err := p.writeRelation(rel); err != nil {
			return err
		}
		p.emittedRel[rel.OID] = struct{}{}
	}
	ext := p.newTupleExternal(rel, c, outcome == rowFilterAsInsert)
	switch outcome {
	case rowFilterAsInsert:
		// c is still the UPDATE, so an unchanged value that is not in the old
		// tuple goes out as unchanged here too, as in PG.
		return p.writeInsert(rel, c.NewTuple, ext)
	case rowFilterAsDelete:
		return p.writeDelete(rel, c.OldTuple)
	}
	switch c.Kind {
	case ChangeInsert:
		return p.writeInsert(rel, c.NewTuple, ext)
	case ChangeDelete:
		return p.writeDelete(rel, c.OldTuple)
	case ChangeUpdate:
		return p.writeUpdate(rel, c.OldTuple, c.NewTuple, ext)
	}
	return fmt.Errorf("pgoutput: unknown change kind %d", c.Kind)
}

// positionFilter tells the filter which change it is asked about. It is called
// only for a relation that can be published, as get_rel_sync_entry, which loads
// the publications and warns about a missing one.
func (p *PgOutput) positionFilter(lsn uint64) {
	if pf, ok := p.filter.(PositionedFilter); ok && pf.SetPosition(lsn) {
		clear(p.emittedRel)
	}
}

// truncate is pgoutput_truncate: of the truncated relations, those that
// are publishable and published with publish = 'truncate' get their
// Relation message (if not yet sent) and are listed in one `T` message
// with the CASCADE / RESTART IDENTITY option bits. Nothing is written when
// no relation qualifies.
func (p *PgOutput) truncate(c Change) error {
	relids := make([]uint32, 0, len(c.Relids))
	for _, oid := range c.Relids {
		rel, changed, ok := p.snap.CurrentAt(storage.RelFileNode{RelOid: oid}, c.LSN)
		if !ok || !relationIsPublishable(rel) {
			continue
		}
		if changed {
			delete(p.emittedRel, rel.OID)
		}
		p.positionFilter(c.LSN)
		if p.filter != nil && !p.filter.Allows(rel, ChangeTruncate) {
			continue
		}
		// pgoutput_truncate: a partition published through its root
		// (publish_as_relid != relid) is not sent — the root, listed in the
		// same TRUNCATE, is. M0149-0061f.
		if vf, ok := p.filter.(ViaRootFilter); ok && len(rel.AncestorOIDs) > 0 {
			if anc, ok := vf.PublishAsAncestor(rel); ok && anc != rel.OID {
				continue
			}
		}
		relids = append(relids, rel.OID)
		if err := p.sendBegin(); err != nil {
			return err
		}
		if _, sent := p.emittedRel[rel.OID]; !sent {
			if err := p.writeRelation(rel); err != nil {
				return err
			}
			p.emittedRel[rel.OID] = struct{}{}
		}
	}
	if len(relids) == 0 {
		return nil
	}
	var opts byte
	if c.TruncateFlags&XLHTruncateCascade != 0 {
		opts |= pgoTruncateCascade
	}
	if c.TruncateFlags&XLHTruncateRestartSeqs != 0 {
		opts |= pgoTruncateRestartSeqs
	}
	buf := make([]byte, 0, 6+4*len(relids))
	buf = append(buf, pgoTruncate)
	buf = appendUint32(buf, uint32(len(relids)))
	buf = append(buf, opts)
	for _, oid := range relids {
		buf = appendUint32(buf, oid)
	}
	_, err := p.writeChange(buf)
	return err
}

// relationIsPublishable is is_publishable_class for a decoded change: a
// user relation (OID >= FirstNormalObjectId) outside pg_catalog,
// information_schema and pg_toast whose relkind / persistence is
// publishable (RelationDef.NotPublishable). It also covers
// RelationIsLogicallyLogged's !IsCatalogRelation (catalog OIDs are below
// FirstUnpinnedObjectId, hence below FirstNormalObjectId).
func relationIsPublishable(rel *RelationDef) bool {
	if rel.NotPublishable {
		// A materialized view (or another non-table relkind): its heap
		// writes decode, but pgoutput never publishes them
		// (is_publishable_class, bug #15044). M0149-0045.
		return false
	}
	switch rel.Schema {
	case "pg_catalog", "information_schema", "pg_toast":
		return false
	}
	return rel.OID >= catalog.FirstNormalObjectId
}

// relationNamespace is logicalrep_write_namespace: pg_catalog is written as
// the empty string, every other namespace by name. goopg records a table in
// public with an empty Schema, which was written verbatim — and a PG
// subscriber reads an empty namespace as pg_catalog
// (logicalrep_read_namespace), so it looked for pg_catalog.<table>.
func relationNamespace(schema string) string {
	switch schema {
	case "":
		return "public"
	case "pg_catalog":
		return ""
	}
	return schema
}

func (p *PgOutput) writeRelation(rel *RelationDef) error {
	buf := make([]byte, 0, 64)
	buf = append(buf, pgoRelation)
	buf = appendUint32(buf, rel.OID)
	buf = appendCString(buf, relationNamespace(rel.Schema))
	buf = appendCString(buf, rel.Name)
	// relreplident (logicalrep_write_rel).
	ident := rel.ReplIdent
	if ident == 0 {
		ident = 'd'
	}
	buf = append(buf, ident)
	include := p.publishedColumns(rel)
	buf = appendUint16(buf, uint16(countPublished(rel.Columns, include)))
	for i, col := range rel.Columns {
		if include != nil && !include[i] {
			continue
		}
		// flag byte: bit 0 = LOGICALREP_IS_REPLICA_IDENTITY, set only on
		// the replica identity's columns (logicalrep_write_attrs). It
		// used to be set on every column, and a subscriber locating a
		// row for an old-tuple-less UPDATE by the flagged columns then
		// searched for the NEW non-key values.
		var flags byte
		if col.ReplIdent {
			flags = 1
		}
		buf = append(buf, flags)
		buf = appendCString(buf, col.Name)
		buf = appendUint32(buf, pgoColumnTypeOID(col.Type))
		// atttypmod (logicalrep_write_attrs), -1 for none.
		buf = appendUint32(buf, uint32(col.Typmod))
	}
	_, err := p.writeChange(buf)
	return err
}

// publishedColumns is logicalrep_should_publish_column over rel's columns
// (no column lists yet): nil when every column is published, else a mask
// that drops virtual generated columns and, unless the publications
// publish them, stored ones.
func (p *PgOutput) publishedColumns(rel *RelationDef) []bool {
	if cf, ok := p.filter.(ColumnListFilter); ok {
		if list, has := cf.ColumnList(rel); has {
			// A column list takes precedence over
			// publish_generated_columns: exactly its columns.
			want := make(map[string]bool, len(list))
			for _, c := range list {
				want[c] = true
			}
			include := make([]bool, len(rel.Columns))
			for i, col := range rel.Columns {
				include[i] = want[col.Name] && !col.Dropped
			}
			return include
		}
	}
	stored := false
	if gf, ok := p.filter.(GenColsFilter); ok {
		stored = gf.PublishesStoredGenerated(rel)
	}
	var include []bool
	for i, col := range rel.Columns {
		// A dropped column is never published (logicalrep_write_attrs).
		if !col.Dropped && (col.Generated == 0 || (col.Generated == 's' && stored)) {
			continue
		}
		if include == nil {
			include = make([]bool, len(rel.Columns))
			for j := range include {
				include[j] = true
			}
		}
		include[i] = false
	}
	return include
}

// countPublished is the number of columns include keeps (all when nil).
func countPublished(cols []ColumnDef, include []bool) int {
	if include == nil {
		return len(cols)
	}
	n := 0
	for _, ok := range include {
		if ok {
			n++
		}
	}
	return n
}

func (p *PgOutput) writeInsert(rel *RelationDef, tuple []byte, ext externalFunc) error {
	body, err := p.encodeNewTuple(rel, tuple, p.publishedColumns(rel), ext)
	if err != nil {
		return fmt.Errorf("pgoutput: encode insert tuple for %q: %w", rel.Name, err)
	}
	buf := make([]byte, 0, 6+len(body))
	buf = append(buf, pgoInsert)
	buf = appendUint32(buf, rel.OID)
	buf = append(buf, 'N')
	buf = append(buf, body...)
	_, err = p.writeChange(buf)
	return err
}

func (p *PgOutput) writeDelete(rel *RelationDef, oldTuple []byte) error {
	buf := make([]byte, 0, 64)
	buf = append(buf, pgoDelete)
	buf = appendUint32(buf, rel.OID)
	kind, body, err := p.encodeOldTuple(rel, oldTuple, p.publishedColumns(rel))
	if err != nil {
		return fmt.Errorf("pgoutput: encode delete old-tuple for %q: %w", rel.Name, err)
	}
	buf = append(buf, kind)
	buf = append(buf, body...)
	_, err = p.writeChange(buf)
	return err
}

func (p *PgOutput) writeUpdate(rel *RelationDef, oldTuple, newTuple []byte, ext externalFunc) error {
	// 'U' | rel_oid(4) | ['K'|'O' + OldTupleData]? | 'N' | NewTupleData
	//
	// Upstream `logicalrep_write_update` (proto.c) emits the K/O block
	// only when the old slot is non-NULL. With REPLICA IDENTITY DEFAULT
	// and no replica-identity column modified, the byte after rel_oid
	// is 'N' directly — there is NO 'K' + natts=0 placeholder. Emitting
	// one (the goopg pre-2026-05-14 behaviour) was rejected by libpq
	// subscribers as malformed since natts=0 violates the relation's
	// declared column count.
	include := p.publishedColumns(rel)
	newBody, err := p.encodeNewTuple(rel, newTuple, include, ext)
	if err != nil {
		return fmt.Errorf("pgoutput: encode update new-tuple for %q: %w", rel.Name, err)
	}
	buf := make([]byte, 0, 6+len(newBody)+64)
	buf = append(buf, pgoUpdate)
	buf = appendUint32(buf, rel.OID)
	if len(oldTuple) > 0 {
		kind, oldBody, err := p.encodeOldTuple(rel, oldTuple, p.publishedColumns(rel))
		if err != nil {
			return fmt.Errorf("pgoutput: encode update old-tuple for %q: %w", rel.Name, err)
		}
		buf = append(buf, kind)
		buf = append(buf, oldBody...)
	}
	buf = append(buf, 'N')
	buf = append(buf, newBody...)
	_, err = p.writeChange(buf)
	return err
}

// encodePgoTuple parses a heap-tuple body and re-emits each column in
// upstream's pgoutput tuple format (`logicalrep_write_tuple`). The codec is
// intentionally duplicated rather than imported from `executor` because that
// package depends on `wal` and inverting the import direction would create a
// cycle. See docs/design/0008-0002-pgoutput-plugin.md.
//
// M0111-0002: goopg has a single on-disk heap-tuple format (PG-physical); the
// legacy [flag][value] walk was removed. Decode uses the tuple header (natts +
// null bitmap).
func encodePgoTuple(cols []ColumnDef, raw []byte, regOut func(string, uint32) string) ([]byte, error) {
	return encodePgoTupleMasked(cols, raw, regOut, nil, nil)
}

// encodePgoTupleMasked is encodePgoTuple emitting only the columns include
// keeps (every column when include is nil); ext handles out-of-line values.
func encodePgoTupleMasked(cols []ColumnDef, raw []byte, regOut func(string, uint32) string, include []bool, ext externalFunc) ([]byte, error) {
	tup, err := storage.ParseHeapTuple(raw)
	if err != nil {
		return nil, err
	}
	natts := int(tup.Header.Infomask2 & storage.HeapNattsMask)
	return encodePgoTuplePhysicalMasked(cols, tup.Data, tup.Bitmap, natts, regOut, false, include, ext)
}

// encodePgoOldTuple is the old-tuple half of logicalrep_write_update /
// logicalrep_write_delete (proto.c): under REPLICA IDENTITY FULL the
// whole old row goes out as 'O'; otherwise the old key goes out as 'K' —
// the tuple heap_update / heap_delete log for the replica identity
// (ExtractReplicaIdentity), whose non-identity columns are NULL. A
// subscriber locates the row by those key columns alone, so a row whose
// other columns differ locally is still found. A relation with no
// identity columns keeps 'O' (PG refuses to publish UPDATE/DELETE there
// at all). M0149-0040d.
func encodePgoOldTuple(rel *RelationDef, raw []byte, regOut func(string, uint32) string, include []bool) (byte, []byte, error) {
	keyOnly := rel.ReplIdent != 'f'
	if keyOnly {
		hasKey := false
		for _, c := range rel.Columns {
			if c.ReplIdent {
				hasKey = true
				break
			}
		}
		keyOnly = hasKey
	}
	tup, err := storage.ParseHeapTuple(raw)
	if err != nil {
		return 0, nil, err
	}
	natts := int(tup.Header.Infomask2 & storage.HeapNattsMask)
	body, err := encodePgoTuplePhysicalMasked(rel.Columns, tup.Data, tup.Bitmap, natts, regOut, keyOnly, include, oldTupleExternal(keyOnly))
	if err != nil {
		return 0, nil, err
	}
	if keyOnly {
		return 'K', body, nil
	}
	return 'O', body, nil
}

// encodePgoTuplePhysical walks a PG-physical body using the null bitmap and
// per-type alignment, re-emitting each column as the canonical pgoutput text
// the subscriber's apply worker parses. M0111-0002.
//
// keyOnly emits every column outside the replica identity as NULL (the 'K'
// old-key tuple); the walk still decodes it so later offsets stay right.
func encodePgoTuplePhysical(cols []ColumnDef, body, bitmap []byte, storedNatts int, regOut func(string, uint32) string, keyOnly bool) ([]byte, error) {
	return encodePgoTuplePhysicalMasked(cols, body, bitmap, storedNatts, regOut, keyOnly, nil, nil)
}

// encodePgoTuplePhysicalMasked is encodePgoTuplePhysical writing only the
// columns include keeps (logicalrep_write_tuple's
// logicalrep_should_publish_column); the walk still decodes every stored
// column so later offsets stay right. An out-of-line value goes out as ext
// decides; a nil ext makes it an error.
func encodePgoTuplePhysicalMasked(cols []ColumnDef, body, bitmap []byte, storedNatts int, regOut func(string, uint32) string, keyOnly bool, include []bool, ext externalFunc) ([]byte, error) {
	out := make([]byte, 0, 2+len(cols)*8)
	out = appendUint16(out, uint16(countPublished(cols, include)))

	off := 0
	for i, col := range cols {
		skip := include != nil && !include[i]
		// Columns beyond stored natts were added via ALTER TABLE ADD COLUMN.
		// The tuple reads their attmissingval (heap_getattr →
		// getmissingattr), NULL only when there is none: with REPLICA
		// IDENTITY FULL the old tuple of such a row used to go out with NULL,
		// and a PG subscriber found no row to update (100_bugs.pl).
		// M0149-0073d.
		if i >= storedNatts {
			if skip {
				continue
			}
			if col.HasMissing && !(keyOnly && !col.ReplIdent) {
				out = append(out, pgoColText)
				out = appendUint32(out, uint32(len(col.Missing)))
				out = append(out, col.Missing...)
				continue
			}
			out = append(out, pgoColNull)
			continue
		}
		// Null bitmap: bit i = 0 means column i is NULL.
		if len(bitmap) > 0 && (bitmap[i/8]>>(uint(i)%8))&1 == 0 {
			if !skip {
				out = append(out, pgoColNull)
			}
			continue
		}
		// D-09 att_align_pointer (shared rule: catalog.AttAlignPointer):
		// a packed short varlena no longer desynchronises this walk.
		off = catalog.AttAlignPointer(body, off, catalog.PhysicalTypeAlignName(col.Type), catalog.PhysicalTypeIsVarlena(col.Type))
		if off >= len(body) {
			out = append(out, pgoColNull)
			continue
		}
		if ext != nil && body[off] == 0x01 && catalog.PhysicalTypeIsVarlena(col.Type) {
			ptr, perr := varatt.ParsePointer(body[off:])
			if perr != nil {
				return nil, fmt.Errorf("col %q: %w", col.Name, perr)
			}
			off += varatt.PointerSize
			if skip {
				continue
			}
			if keyOnly && !col.ReplIdent {
				out = append(out, pgoColNull)
				continue
			}
			status, text, xerr := ext(col, ptr)
			if xerr != nil {
				return nil, fmt.Errorf("col %q: %w", col.Name, xerr)
			}
			out = append(out, status)
			if status == pgoColText {
				out = appendUint32(out, uint32(len(text)))
				out = append(out, text...)
			}
			continue
		}
		val, n, derr := columnText(&col, body[off:], regOut)
		if derr != nil {
			return nil, fmt.Errorf("col %q: %w", col.Name, derr)
		}
		off += n
		if skip {
			continue
		}
		if keyOnly && !col.ReplIdent {
			out = append(out, pgoColNull)
			continue
		}
		out = append(out, pgoColText)
		out = appendUint32(out, uint32(len(val)))
		out = append(out, val...)
	}
	return out, nil
}

// columnText reads a stored value of the column: its text, and the bytes it takes.
func columnText(col *ColumnDef, data []byte, regOut func(string, uint32) string) ([]byte, int, error) {
	if col.Type.Class != 0 {
		return decodeEnumColumn(col, data)
	}
	return pgoDecodePhysicalValue(col.Type, data, regOut)
}

// decodeEnumColumn is pgoDecodePhysicalValue for a column of an enum type.
func decodeEnumColumn(col *ColumnDef, data []byte) (text []byte, n int, err error) {
	payload := data
	if n = 4; col.Type.IsArray {
		if payload, n, err = pgoDecodePhysicalVarlena(data); err != nil {
			return nil, 0, err
		}
	}
	switch {
	case col.Dropped:
		return nil, n, nil
	case len(data) < n:
		return nil, 0, fmt.Errorf("enum: short read")
	}
	text, err = enumText(col, payload)
	return text, n, err
}

// enumText is the text of a value: the bytes of an array begin after its length.
func enumText(col *ColumnDef, payload []byte) ([]byte, error) {
	label := func(oid uint32) (string, error) {
		if col.Enum != nil {
			if v := col.Enum.ByOID(oid); v != nil {
				return v.Label, nil
			}
		}
		return "", fmt.Errorf("invalid internal value for enum: %d", oid)
	}
	if col.Type.IsArray {
		s, err := array.RenderTextStyled(col.Type.Name, payload, array.OutputStyle{EnumOut: label})
		return []byte(s), err
	}
	s, err := label(binary.LittleEndian.Uint32(payload))
	return []byte(s), err
}

// pgoPhysicalAlign rounds off up to the PG storage alignment for t's physical
// type. The alignment table is catalog.PhysicalTypeAlignName, shared with the
// executor's decoder (executor.physicalPGTypeAlignLowered): this used to be a
// hand-copied subset that had drifted from it, mis-aligning pg_lsn / xid8 /
// smallserial / serial8 / anyarray columns on the replication wire.
// Nominal rule only, kept for its unit pins: varlena positions on the live
// walk use catalog.AttAlignPointer (D-09 packed shorts).
func pgoPhysicalAlign(off int, t catalog.Type) int {
	align := catalog.PhysicalTypeAlignName(t)
	if align <= 1 {
		return off
	}
	mask := align - 1
	return (off + mask) &^ mask
}

// pgoDecodePhysicalValue decodes one PG-physical column value and returns its
// pgoutput text form. Mirrors executor.decodePhysicalPGValueMctx, producing the
// same text pgoDecodeValue would for the same logical value so the subscriber's
// apply worker parses it identically. M0111-0002.
func pgoDecodePhysicalValue(t catalog.Type, data []byte, regOut func(string, uint32) string) ([]byte, int, error) {
	// Array columns FIRST, for the reason spelled out in pgoPhysicalAlign: Name
	// holds the ELEMENT type, so the switch below would decode a `uuid[]`
	// column's ArrayType blob as a bare 16-byte pg_uuid_t — emitting garbage to
	// the subscriber AND mis-advancing the offset of every following column in
	// the tuple. The blob is a varlena; the text rendering is the very same
	// internal/pgarray.RenderTextStyled the heap decoder
	// (executor.decodeArrayValuePG) uses, so a replicated array reaches the
	// subscriber spelled exactly as a local SELECT spells it. regOut threads the
	// reg* element name renderer (PG's text-mode pgoutput emits a reg* element
	// as its typoutput name, proto.c:848); nil keeps the numeric-OID fallback.
	// M0119-0006.
	if t.IsArray {
		payload, n, err := pgoDecodePhysicalVarlena(data)
		if err != nil {
			return nil, 0, err
		}
		text, err := array.RenderTextStyled(t.Name, payload, array.OutputStyle{RegOut: regOut})
		if err != nil {
			return nil, 0, err
		}
		return []byte(text), n, nil
	}
	switch t.Name {
	case "bool", "boolean":
		if len(data) < 1 {
			return nil, 0, fmt.Errorf("bool: short read")
		}
		if data[0] != 0 {
			return []byte("t"), 1, nil
		}
		return []byte("f"), 1, nil
	case "int2", "smallint":
		if len(data) < 2 {
			return nil, 0, fmt.Errorf("int2: short read")
		}
		return []byte(strconv.FormatInt(int64(int16(binary.LittleEndian.Uint16(data[:2]))), 10)), 2, nil
	case "int4", "integer", "int", "serial":
		if len(data) < 4 {
			return nil, 0, fmt.Errorf("int4: short read")
		}
		return []byte(strconv.FormatInt(int64(int32(binary.LittleEndian.Uint32(data[:4]))), 10)), 4, nil
	case "int8", "bigint", "bigserial":
		if len(data) < 8 {
			return nil, 0, fmt.Errorf("int8: short read")
		}
		return []byte(strconv.FormatInt(int64(binary.LittleEndian.Uint64(data[:8])), 10)), 8, nil
	case "oid", "cid", "xid":
		// Sibling of executor.encodeValuePG's oid arm: cidsend is oidsend
		// upstream — pq_sendint32 over the 4-byte OID (oid.c, command.c), and
		// oid/cid/xid have no name form in TEXT-mode pgoutput either, so these
		// three stay numeric even when a regOut renderer is present. Before the
		// M0119-0006 (reg* + cid 4-byte storage) heap change these columns were
		// varlena text and the fall-through below returned the stored text; the
		// heap image is now 4 fixed bytes, so that fall-through would read a
		// varlena header off the OID and emit garbage. Hard-won Rule #2.
		if len(data) < 4 {
			return nil, 0, fmt.Errorf("oid: short read")
		}
		return []byte(strconv.FormatUint(uint64(binary.LittleEndian.Uint32(data[:4])), 10)), 4, nil
	case "regproc", "regprocedure", "regclass", "regtype", "regrole", "regcollation":
		// Sibling of executor.encodeValuePG's reg* arm. regclasssend/regtypesend/
		// regproceduresend/regprocsend/regrolesend/regcollationsend are ALL
		// oidsend upstream (regproc.c) — pq_sendint32 over the 4-byte OID — which
		// is the BINARY-mode image. TEXT-mode pgoutput serializes a reg* column
		// through its typoutput (OidOutputFunctionCall, proto.c:848), and
		// regclassout/regprocout/... convert the OID to a NAME (regproc.c:940).
		// regOut — threaded from p.snap.RegOut, which the walsender binds to
		// executor.RegOutRenderer — reproduces that name rendering; nil (tests,
		// callers with no catalog) keeps the numeric fallback. M0119-0006
		// (deferral row 1353).
		if len(data) < 4 {
			return nil, 0, fmt.Errorf("reg*: short read")
		}
		oid := binary.LittleEndian.Uint32(data[:4])
		if regOut != nil {
			return []byte(regOut(t.Name, oid)), 4, nil
		}
		return []byte(strconv.FormatUint(uint64(oid), 10)), 4, nil
	case "xid8":
		// M0119-0006 (54th slice): xid8 rode the 4-byte oid/xid arm here too.
		// pg_type OID 5069 is typlen 8 (typalign 'd'), so this decoder read half
		// a FullTransactionId and then handed the next column a 4-byte-short
		// offset. Third twin of the heap encode/decode pair in
		// internal/executor/codec.go — Hard-won Rule #2 (encode↔decode, and every
		// decoder that walks the same physical tuple).
		if len(data) < 8 {
			return nil, 0, fmt.Errorf("xid8: short read")
		}
		return []byte(strconv.FormatUint(binary.LittleEndian.Uint64(data[:8]), 10)), 8, nil
	case "float4", "real":
		// M0111-0002: fixed 4-byte IEEE-754 LE (was varlena text).
		if len(data) < 4 {
			return nil, 0, fmt.Errorf("float4: short read")
		}
		f := float64(math.Float32frombits(binary.LittleEndian.Uint32(data[:4])))
		return []byte(catalog.PGFloatOut(f, 32)), 4, nil
	case "float8", "double precision", "double":
		if len(data) < 8 {
			return nil, 0, fmt.Errorf("float8: short read")
		}
		f := math.Float64frombits(binary.LittleEndian.Uint64(data[:8]))
		return []byte(catalog.PGFloatOut(f, 64)), 8, nil
	case "name":
		if len(data) < 64 {
			return nil, 0, fmt.Errorf("name: short read")
		}
		end := 64
		for i := 0; i < 64; i++ {
			if data[i] == 0 {
				end = i
				break
			}
		}
		return append([]byte(nil), data[:end]...), 64, nil
	case "timestamp", "timestamptz":
		if len(data) < 8 {
			return nil, 0, fmt.Errorf("timestamp: short read")
		}
		micros := int64(binary.LittleEndian.Uint64(data[:8]))
		if t.Name == "timestamptz" { // the zone of the subscriber can be another
			return []byte(datetime.FormatTimestampTZUTC(micros)), 8, nil
		}
		return []byte(datetime.FormatTimestamp(micros)), 8, nil
	case "date":
		if len(data) < 4 {
			return nil, 0, fmt.Errorf("date: short read")
		}
		days := int32(binary.LittleEndian.Uint32(data[:4]))
		return []byte(datetime.FormatDate(days)), 4, nil
	case "time":
		if len(data) < 8 {
			return nil, 0, fmt.Errorf("time: short read")
		}
		micros := int64(binary.LittleEndian.Uint64(data[:8]))
		return []byte(datetime.FormatTime(micros)), 8, nil
	case "timetz":
		if len(data) < 12 {
			return nil, 0, fmt.Errorf("timetz: short read")
		}
		micros := int64(binary.LittleEndian.Uint64(data[:8]))
		return []byte(datetime.FormatTimeTZ(micros, int32(binary.LittleEndian.Uint32(data[8:12])))), 12, nil
	case "interval":
		// Sibling of executor.encodeValuePG's "interval" arm: PG's fixed
		// 16-byte {time int64, day int32, month int32}. Before interval columns
		// gained that layout the varlena fall-through below returned the stored
		// text and happened to be right; it would now emit 16 raw bytes read as
		// a varlena header. The text is rendered by the same
		// pgdatetime.FormatInterval the executor's Datum.Format calls, so a
		// replicated interval reaches the subscriber spelled exactly as a local
		// SELECT spells it.
		if len(data) < 16 {
			return nil, 0, fmt.Errorf("interval: short read")
		}
		micros := int64(binary.LittleEndian.Uint64(data[:8]))
		days := int32(binary.LittleEndian.Uint32(data[8:12]))
		months := int32(binary.LittleEndian.Uint32(data[12:16]))
		return []byte(datetime.FormatInterval(months, days, micros)), 16, nil
	case "uuid":
		// Sibling of executor.encodeValuePG's "uuid" arm: PG's fixed 16-byte
		// pg_uuid_t. Before uuid columns gained that layout the varlena
		// fall-through below returned the stored 36-char text and happened to
		// be right; it would now read the first raw byte as a varlena header.
		// Rendered by uuid_out's rule (lowercase hex, hyphens after bytes
		// 4/6/8/10) so the subscriber sees exactly what a local SELECT prints.
		// M0119-0006.
		if len(data) < 16 {
			return nil, 0, fmt.Errorf("uuid: short read")
		}
		const hexdigits = "0123456789abcdef"
		out := make([]byte, 0, 36)
		for i := 0; i < 16; i++ {
			if i == 4 || i == 6 || i == 8 || i == 10 {
				out = append(out, '-')
			}
			out = append(out, hexdigits[data[i]>>4], hexdigits[data[i]&0x0f])
		}
		return out, 16, nil
	case "numeric", "decimal":
		// Sibling of executor.encodeValuePG's "numeric" arm: PG's base-10000
		// NumericData behind a varlena header. Before numeric columns gained
		// that layout the varlena fall-through below returned the stored
		// decimal string and happened to be right; it would now ship the raw
		// digit array to the subscriber as if it were text, WITHOUT erroring —
		// the same silent-garbage shape the uuid slice found here.
		// pgnodes.NumericTextFromStoredPayload renders numeric_out's text and
		// also accepts the pre-flip payload, so replication out of a cluster
		// that predates the flip keeps working. M0119-0006.
		payload, n, err := pgoDecodePhysicalVarlena(data)
		if err != nil {
			return nil, 0, err
		}
		s, err := nodes.NumericTextFromStoredPayload(payload)
		if err != nil {
			return nil, 0, err
		}
		return []byte(s), n, nil
	}
	// Sibling of the executor heap codec's fixed-length geometric / tid arm:
	// in a fixed_length_geometric_tid cluster these are PG's struct images,
	// rendered back to the same canonical text. M0149-0001k.
	if catalog.FixedLengthAclItem() && strings.EqualFold(t.Name, "aclitem") {
		// Sibling of the heap codec's aclitem arm (aclitemout). M0149-0001k2.
		txt, n, err := aclitem.Decode(data, regOut)
		if err != nil {
			return nil, 0, err
		}
		return []byte(txt), n, nil
	}
	if catalog.FixedLengthMoney() && strings.EqualFold(t.Name, "money") {
		// Sibling of the heap codec's money arm: 8-byte Cash rendered by
		// cash_out. M0149-0001k1.
		if len(data) < 8 {
			return nil, 0, fmt.Errorf("money: short read")
		}
		return []byte(cash.Out(int64(binary.LittleEndian.Uint64(data[:8])))), 8, nil
	}
	if catalog.FixedLengthGeoTid() {
		if _, _, ok := fixedgeo.Width(t.Name); ok {
			txt, n, err := fixedgeo.Decode(t.Name, data)
			if err != nil {
				return nil, 0, err
			}
			return []byte(txt), n, nil
		}
	}
	// External on-disk TOAST pointer: logical replication of toasted values is
	// not supported in v0 — fail loudly rather than emit a garbled value.
	// The marker is VARATT_IS_1B_E's 0x01, the heap codec's (executor
	// codec.go). This sibling still tested the old 0x1B marker, which is
	// also the 1-byte header of every 12-byte value — so a goopg publisher
	// refused any 12-character text, e.g. 002_types.pl's
	// '"zzz"=>"foo"' hstore (M0149-0046h).
	if len(data) >= 1 && data[0] == 0x01 {
		return nil, 0, fmt.Errorf("%s: external TOAST pointer in logical change not supported", t.Name)
	}
	// Varlena types (text / varchar / bpchar / char / numeric / decimal /
	// float4 / float8 / bytea / unknown). goopg stores numeric and float as
	// varlena text, so the payload bytes are already the canonical text.
	payload, n, err := pgoDecodePhysicalVarlena(data)
	if err != nil {
		return nil, 0, err
	}
	// bytea's text form is byteaout's (bytea_output = hex, the default):
	// "\x" and two hex digits per byte. The raw bytes used to go out as
	// the "text" value, which a subscriber's byteain rejected or misread
	// (015_stream.pl). M0149-0063a.
	if strings.EqualFold(t.Name, "bytea") {
		out := make([]byte, 2+2*len(payload))
		out[0], out[1] = '\\', 'x'
		hex.Encode(out[2:], payload)
		return out, n, nil
	}
	// These are stored as the digits of the OID.
	switch t.Name {
	case "regnamespace", "regoper", "regoperator", "regconfig", "regdictionary":
		if oid, err := strconv.ParseUint(string(payload), 10, 32); err == nil && regOut != nil {
			return []byte(regOut(t.Name, uint32(oid))), n, nil
		}
	}
	// A real PG publisher emits all N characters of a bpchar in the change
	// message. Since M0143-0007b goopg's own heap image is padded too, so this
	// call is a no-op on newly written rows — but rows written BEFORE that
	// change are trimmed on disk and still need the padding put back here, so
	// the call stays. Same catalog.PadBpchar the DataRow and COPY renderers
	// use, so the four boundaries cannot drift (Hard-won Rule #2). No-op for
	// every other varlena type. M0119-0006 (57th slice).
	return []byte(catalog.PadBpchar(t, string(payload))), n, nil
}

// pgoDecodePhysicalVarlena reads a PG varlena (short 1-byte or 4-byte header)
// and returns the payload bytes. Mirrors executor.decodePhysicalPGVarlena.
func pgoDecodePhysicalVarlena(data []byte) ([]byte, int, error) {
	if len(data) == 0 {
		return nil, 0, fmt.Errorf("truncated varlena")
	}
	header := data[0]
	if header&0x01 == 0x01 {
		if header == 0x01 {
			return nil, 0, fmt.Errorf("external varlena not supported")
		}
		total := int(header >> 1)
		if total < 1 || total > len(data) {
			return nil, 0, fmt.Errorf("truncated short varlena")
		}
		return data[1:total], total, nil
	}
	if len(data) < 4 {
		return nil, 0, fmt.Errorf("truncated 4-byte varlena header")
	}
	if header&0x03 == 0x02 {
		// VARATT_IS_4B_C: inline PGLZ-compressed varlena. Decompress to the
		// original payload (mirrors executor.decodePhysicalPGVarlena).
		return pglz.DecodeInlineCompressed(data)
	}
	total := int(binary.LittleEndian.Uint32(data[:4]) >> 2)
	if total < 4 || total > len(data) {
		return nil, 0, fmt.Errorf("truncated 4-byte varlena")
	}
	return data[4:total], total, nil
}

// pgoPhysEpoch is the PostgreSQL epoch (2000-01-01 UTC) used to reconstruct
// absolute instants from PG-physical micros/days offsets.
// pgoEpoch is PostgreSQL's timestamp epoch (2000-01-01 UTC). review/260831
// XL-25: pgoPhysEpoch built this time.Time on every call, and it is called per
// decoded timestamp column.
var pgoEpoch = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)

func pgoPhysEpoch() time.Time { return pgoEpoch }

// pgoTypeOIDFor maps a v0 catalog type name to the upstream PostgreSQL type
// OID used in pgoutput Relation messages. Delegates to catalog.TypeNameToOID
// (M0030-0005) so the mapping is authoritative and in sync with pg_type.
// Unknown types fall back to 25 (text) — the apply worker still gets a string.
func pgoTypeOIDFor(name string) uint32 {
	return catalog.TypeNameToOID(name)
}

// pgoColumnTypeOID resolves the pg_type OID a Relation message must advertise
// for a column. An array column is catalog.Type{Name:<ELEMENT>, IsArray:true},
// so Name alone yields the ELEMENT OID (23 for `int4[]`) and the subscriber is
// told the column is a plain int4 while the values on the wire are array text
// like "{1,2}". Fold through the element→array map for the real OID (_int4 =
// 1007). M0119-0006.
func pgoColumnTypeOID(t catalog.Type) uint32 {
	base := pgoTypeOIDFor(t.Name)
	if !t.IsArray {
		return base
	}
	if arr := catalog.ArrayOIDForBase(base); arr != 0 {
		return arr
	}
	return base
}

// pgoTimestamp returns upstream's "Postgres epoch microseconds"
// representation of t. Postgres counts microseconds from
// 2000-01-01 UTC.
func pgoTimestamp(t time.Time) uint64 {
	pgEpoch := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	return uint64(t.Sub(pgEpoch).Microseconds())
}

func appendUint16(b []byte, v uint16) []byte {
	var tmp [2]byte
	binary.BigEndian.PutUint16(tmp[:], v)
	return append(b, tmp[:]...)
}

func appendUint32(b []byte, v uint32) []byte {
	var tmp [4]byte
	binary.BigEndian.PutUint32(tmp[:], v)
	return append(b, tmp[:]...)
}

func appendUint64(b []byte, v uint64) []byte {
	var tmp [8]byte
	binary.BigEndian.PutUint64(tmp[:], v)
	return append(b, tmp[:]...)
}

func appendCString(b []byte, s string) []byte {
	b = append(b, []byte(s)...)
	return append(b, 0)
}

// ViaRootFilter is implemented by a publication filter that knows which
// partitions are published through an ancestor (publish_via_partition_root):
// PublishAsAncestor returns that ancestor's OID.
type ViaRootFilter interface {
	PublishAsAncestor(rel *RelationDef) (uint32, bool)
}

// sameTupleLayout reports whether a and b decode the same tuple bytes alike:
// the same columns, in the same order, with the same types.
// tupleConv is a leaf-to-root attribute map (build_attrmap_by_name): perm[i]
// is the leaf column holding the root's column i.
type tupleConv struct {
	leaf *RelationDef
	perm []int
}

// newTupleConv maps leaf's columns onto root's by name; ok is false when a
// root column has no same-named, same-typed leaf column.
func newTupleConv(leaf, root *RelationDef) (*tupleConv, bool) {
	if len(leaf.Columns) != len(root.Columns) {
		return nil, false
	}
	perm := make([]int, len(root.Columns))
	for i, rc := range root.Columns {
		perm[i] = -1
		for j, lc := range leaf.Columns {
			if lc.Name == rc.Name && lc.Type.IsArray == rc.Type.IsArray && lc.Type.Name == rc.Type.Name {
				perm[i] = j
				break
			}
		}
		if perm[i] < 0 {
			return nil, false
		}
	}
	return &tupleConv{leaf: leaf, perm: perm}, true
}

// rootColumns decodes a leaf heap tuple and returns its columns in the
// root's order.
func (p *PgOutput) rootColumns(raw []byte, ext externalFunc) ([]DecodedColumn, error) {
	body, err := encodePgoTupleMasked(p.conv.leaf.Columns, raw, p.snap.RegOut, nil, ext)
	if err != nil {
		return nil, err
	}
	cols, err := decodeTupleBody(&reader{buf: body})
	if err != nil {
		return nil, err
	}
	out := make([]DecodedColumn, len(p.conv.perm))
	for i, j := range p.conv.perm {
		if j < len(cols) {
			out[i] = cols[j]
		} else {
			out[i] = DecodedColumn{Status: pgoColNull}
		}
	}
	return out, nil
}

// encodeDecodedColumns writes decoded columns as a TupleData body, keeping
// the ones include keeps; keyOnly nulls the non-identity columns of rel.
func encodeDecodedColumns(rel *RelationDef, cols []DecodedColumn, include []bool, keyOnly bool) []byte {
	out := appendUint16(nil, uint16(countPublished(rel.Columns, include)))
	for i, c := range cols {
		if include != nil && !include[i] {
			continue
		}
		if c.Status == pgoColNull || (keyOnly && !rel.Columns[i].ReplIdent) {
			out = append(out, pgoColNull)
			continue
		}
		out = append(out, c.Status)
		if c.Status != 'u' {
			out = appendUint32(out, uint32(len(c.Bytes)))
			out = append(out, c.Bytes...)
		}
	}
	return out
}

// encodeNewTuple is encodePgoTupleMasked through the leaf-to-root map.
func (p *PgOutput) encodeNewTuple(rel *RelationDef, raw []byte, include []bool, ext externalFunc) ([]byte, error) {
	if p.conv == nil {
		return encodePgoTupleMasked(rel.Columns, raw, p.snap.RegOut, include, ext)
	}
	cols, err := p.rootColumns(raw, ext)
	if err != nil {
		return nil, err
	}
	return encodeDecodedColumns(rel, cols, include, false), nil
}

// encodeOldTuple is encodePgoOldTuple through the leaf-to-root map.
func (p *PgOutput) encodeOldTuple(rel *RelationDef, raw []byte, include []bool) (byte, []byte, error) {
	if p.conv == nil {
		return encodePgoOldTuple(rel, raw, p.snap.RegOut, include)
	}
	keyOnly := false
	if rel.ReplIdent != 'f' {
		for _, c := range rel.Columns {
			if c.ReplIdent {
				keyOnly = true
				break
			}
		}
	}
	cols, err := p.rootColumns(raw, oldTupleExternal(keyOnly))
	if err != nil {
		return 0, nil, err
	}
	kind := byte('O')
	if keyOnly {
		kind = 'K'
	}
	return kind, encodeDecodedColumns(rel, cols, include, keyOnly), nil
}

func sameTupleLayout(a, b *RelationDef) bool {
	if len(a.Columns) != len(b.Columns) {
		return false
	}
	for i := range a.Columns {
		x, y := a.Columns[i], b.Columns[i]
		if x.Name != y.Name || x.Dropped != y.Dropped || x.Typmod != y.Typmod || x.Type.IsArray != y.Type.IsArray || x.Type.Name != y.Type.Name {
			return false
		}
	}
	return true
}
