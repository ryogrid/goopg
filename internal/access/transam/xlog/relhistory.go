package xlog

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage"
)

// DecodingHistory has the former definitions of the relations and publications
// for logical decoding (M0149-0073c, P14-54).
//
// PG decodes each change against the catalog as of that change: the reorder
// buffer installs a historic snapshot that includes the transaction's own catalog
// changes up to the change's command id (reorderbuffer.c ReorderBufferProcessTXN,
// SnapBuildProcessChange), so a row inserted into sch1.t1 before `ALTER SCHEMA
// sch1 RENAME TO sch2` in the same transaction is still published as sch1.t1
// (100_bugs.pl).
//
// goopg's catalog is not versioned, and a transaction is decoded after it commits,
// when the catalog already carries every later DDL. At wal_level logical, each DDL
// statement therefore stores the definitions that it replaced, with the end of the
// WAL as the boundary. A change whose record ends at or before a boundary is
// decoded with the definition that the boundary replaced; a later one uses the next
// one, or the live catalog.
//
// The entries go into the WAL, as logical messages without a database. PostgreSQL
// ignores these: their redo does nothing, and its decoding skips messages of other
// databases (logicalmsg_decode). A slot retains the WAL that it may still decode,
// so the entries that it needs are there after a restart or a crash, and a standby
// gets them too. In memory are those since `from`, while a logical slot exists;
// Load reads older ones.
//
// A DDL that is rolled back, also by a crash, leaves its entries behind. They stay
// correct: the changes after it are rolled back too, and a change made after the
// rollback lies past the boundary and reads the restored live definition. Not
// covered: a concurrent transaction's change made between another transaction's
// uncommitted DDL and its commit (PG decodes it with the old definition; goopg
// with the new one).
type DecodingHistory struct {
	cat   *catalog.InMemory
	pubs  *catalog.PubSub
	wal   *Writer
	slots *Slots

	load sync.Mutex // one Load at a time

	mu      sync.Mutex
	started bool
	standby func() bool
	from    uint64 // the entries after this position are in memory
	rels    map[relHistoryKey][]relDefVersion
}

type relHistoryKey struct{ db, oid uint32 }

type relDefVersion struct {
	// until is the WAL position of the DDL that replaced def: def
	// describes the relation for changes ending at or before it.
	until uint64
	def   *RelationDef
}

// historyEntry is the content of a history message.
type historyEntry struct {
	Until        uint64
	DB           uint32                          `json:",omitempty"`
	Relations    []*RelationDef                  `json:",omitempty"`
	Publications map[string]*catalog.Publication `json:",omitempty"`
}

// historyPrefix is the prefix of the messages.
const historyPrefix = "goopg.decoding_history"

// NewDecodingHistory returns the history of a server and attaches it to its WAL
// writer. It stores nothing before Start.
func NewDecodingHistory(cat *catalog.InMemory, pubs *catalog.PubSub, wal *Writer, slots *Slots) *DecodingHistory {
	h := &DecodingHistory{cat: cat, pubs: pubs, wal: wal, slots: slots, from: wal.WrittenLSN()}
	wal.history.Store(h)
	return h
}

// DecodingHistory is the history attached to w, or nil.
func (w *Writer) DecodingHistory() *DecodingHistory {
	if w == nil {
		return nil
	}
	return w.history.Load()
}

// Start begins to store the changes. Recovery from an archive has ended;
// standby says whether the server follows a primary, whose entries it takes from
// the WAL (Replayed).
func (h *DecodingHistory) Start(standby func() bool) {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.started, h.standby = true, standby
	if !h.onStandby() {
		h.from, h.rels = h.wal.WrittenLSN(), nil
	}
	h.mu.Unlock()
	if h.pubs != nil {
		h.pubs.SetPublicationHistorySource(h.publicationsChange)
	}
}

func (h *DecodingHistory) onStandby() bool { return h.standby != nil && h.standby() }

// records reports whether DDL on this server has to store what it replaces.
func (h *DecodingHistory) records() bool {
	if h == nil || !logicalWAL.Load() {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.started && !h.onStandby()
}

// needed says whether something can be decoded, and from where.
func (h *DecodingHistory) needed() (oldest uint64, ok bool) {
	if h.slots == nil {
		return 0, false
	}
	for _, sl := range h.slots.List() {
		if sl.Kind == SlotLogical {
			return h.slots.MinRestartLSN(), true
		}
	}
	return 0, false
}

func (h *DecodingHistory) write(e historyEntry) error {
	content, err := json.Marshal(e)
	if err != nil {
		return fmt.Errorf("wal: decoding history: %w", err)
	}
	framed, err := EncodeLogicalMessagePG(storage.InvalidTransactionID, LogicalMessage{Prefix: historyPrefix, Content: content})
	if err != nil {
		return err
	}
	_, _, err = h.wal.Append(framed)
	return err
}

// BeginDDL is called before a DDL statement of database dbOid. The function that
// it returns stores the definitions that the statement changed; call it after the
// statement succeeded and before its transaction commits.
func (h *DecodingHistory) BeginDDL(dbOid uint32) (end func() error) {
	if !h.records() {
		return func() error { return nil }
	}
	before := h.capture(dbOid)
	return func() error {
		after := h.capture(dbOid)
		e := historyEntry{Until: h.wal.WrittenLSN(), DB: dbOid}
		for oid, old := range before {
			if now, ok := after[oid]; !ok || !relationDefsEqual(old, now) {
				e.Relations = append(e.Relations, old)
			}
		}
		if len(e.Relations) == 0 {
			return nil
		}
		if err := h.write(e); err != nil {
			return err
		}
		h.remember(e)
		return nil
	}
}

// capture returns the current definition of every table of database dbOid.
func (h *DecodingHistory) capture(dbOid uint32) map[uint32]*RelationDef {
	tables := h.cat.AllTables(dbOid)
	out := make(map[uint32]*RelationDef, len(tables))
	for _, t := range tables {
		if t.OID >= catalog.FirstNormalObjectId {
			out[t.OID] = relationDefFor(h.cat, t, dbOid)
		}
	}
	return out
}

// publicationsChange is the registry's history source; pubs is the state that a
// change is about to replace.
func (h *DecodingHistory) publicationsChange(pubs map[string]*catalog.Publication) (v catalog.PublicationVersion, oldest uint64, keep, ok bool) {
	if !h.records() {
		return v, 0, false, false
	}
	v = catalog.PublicationVersion{Until: h.wal.WrittenLSN(), Publications: pubs}
	if err := h.write(historyEntry{Until: v.Until, Publications: pubs}); err != nil {
		slog.Error("could not store the publications for logical decoding", "err", err)
	}
	if oldest, keep = h.needed(); !keep {
		h.forget()
	}
	return v, oldest, keep, true
}

// forget drops the entries in memory. Nobody can decode the WAL up to now, unless
// a slot is just being created; that one loads what it needs.
func (h *DecodingHistory) forget() {
	h.mu.Lock()
	h.from, h.rels = h.wal.WrittenLSN(), nil
	h.mu.Unlock()
}

// remember adds the relations of new entries.
func (h *DecodingHistory) remember(es ...historyEntry) {
	oldest, keep := h.needed()
	if !keep {
		h.forget()
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.addRelations(oldest, es)
}

func (h *DecodingHistory) addRelations(oldest uint64, es []historyEntry) {
	if h.rels == nil {
		h.rels = map[relHistoryKey][]relDefVersion{}
	}
	for _, e := range es {
		for _, def := range e.Relations {
			k := relHistoryKey{e.DB, def.OID}
			h.rels[k] = append(h.rels[k], relDefVersion{until: e.Until, def: def})
		}
	}
	for k, vs := range h.rels {
		vs = slices.DeleteFunc(vs, func(v relDefVersion) bool { return v.until < oldest })
		if len(vs) == 0 {
			delete(h.rels, k)
			continue
		}
		slices.SortStableFunc(vs, func(a, b relDefVersion) int { return cmp.Compare(a.until, b.until) })
		h.rels[k] = vs
	}
}

// historyMessage returns the entry of a history record.
func historyMessage(rec Record) (e historyEntry, ok bool, err error) {
	if rec.XLog == nil || rec.XLog.Header.Rmid != RmgrLogicalMessage {
		return e, false, nil
	}
	m, err := DecodeLogicalMessage(rec.XLog.MainData)
	if err != nil || m.DBOid != 0 || m.Prefix != historyPrefix {
		return e, false, err
	}
	if err := json.Unmarshal(m.Content, &e); err != nil {
		return e, false, fmt.Errorf("wal: decoding history: %w", err)
	}
	return e, true, nil
}

// Replayed takes the entry of a record that a standby replayed.
func (h *DecodingHistory) Replayed(rec Record) error {
	if h == nil || rec.XLog == nil || rec.XLog.Header.Rmid != RmgrLogicalMessage {
		return nil
	}
	oldest, keep := h.needed()
	if !keep {
		h.mu.Lock()
		h.from, h.rels = max(h.from, rec.EndLSN), nil
		h.mu.Unlock()
		return nil
	}
	e, ok, err := historyMessage(rec)
	if !ok {
		return err
	}
	h.add(oldest, []historyEntry{e})
	return nil
}

func (h *DecodingHistory) add(oldest uint64, es []historyEntry) {
	h.mu.Lock()
	h.addRelations(oldest, es)
	h.mu.Unlock()
	var pubs []catalog.PublicationVersion
	for _, e := range es {
		if e.Publications != nil || len(e.Relations) == 0 {
			pubs = append(pubs, catalog.PublicationVersion{Until: e.Until, Publications: e.Publications})
		}
	}
	if h.pubs != nil && len(pubs) > 0 {
		h.pubs.AddPublicationVersions(oldest, pubs...)
	}
}

// Load reads the entries after restart, where a decoder is about to begin, that
// are not in memory: those from before the start of this server.
func (h *DecodingHistory) Load(ctx context.Context, walDir string, segSize int64, restart uint64) error {
	if h == nil || restart == 0 {
		return nil
	}
	h.load.Lock()
	defer h.load.Unlock()
	h.mu.Lock()
	limit := h.from
	h.mu.Unlock()
	if restart >= limit {
		return nil
	}
	it, err := NewRecordIterator(h.wal, walDir, segSize, restart+1)
	if err != nil {
		return err
	}
	defer it.Close()
	it.SetReadLimit(func() uint64 { return limit })
	var found []historyEntry
	for it.ConsumedThrough() < limit {
		nctx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
		rec, err := it.Next(nctx)
		cancel()
		if err != nil {
			if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
				continue
			}
			return fmt.Errorf("wal: decoding history: %w", err)
		}
		e, ok, err := historyMessage(rec)
		if err != nil {
			return err
		}
		if ok {
			found = append(found, e)
		}
	}
	oldest, _ := h.needed()
	h.add(min(oldest, restart), found)
	h.mu.Lock()
	if h.from == limit {
		h.from = restart
	}
	h.mu.Unlock()
	return nil
}

// relationDefAt is the recorded definition of relation oid for a change whose
// record ends at lsn, or nil when the live catalog describes it.
func (h *DecodingHistory) relationDefAt(db, oid uint32, lsn uint64) *RelationDef {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, v := range h.rels[relHistoryKey{db, oid}] {
		if lsn <= v.until {
			return v.def
		}
	}
	return nil
}

// relationDefsEqual reports whether two definitions would produce the same
// Relation message and publication decision.
func relationDefsEqual(a, b *RelationDef) bool {
	if a.Schema != b.Schema || a.Name != b.Name || a.ReplIdent != b.ReplIdent ||
		a.NotPublishable != b.NotPublishable || len(a.Columns) != len(b.Columns) {
		return false
	}
	for i := range a.Columns {
		x, y := a.Columns[i], b.Columns[i]
		if x.Name != y.Name || x.Dropped != y.Dropped || x.NotNull != y.NotNull || x.Typmod != y.Typmod || x.ReplIdent != y.ReplIdent ||
			x.Generated != y.Generated || x.Type.IsArray != y.Type.IsArray || x.Type.Name != y.Type.Name || !sameLabels(x.Enum, y.Enum) || !sameRow(x.Row, y.Row) {
			return false
		}
	}
	return true
}

// UseHistory makes CurrentAt use the former definitions of h.
func (s *CatalogSnapshot) UseHistory(h *DecodingHistory) { s.history = h }

// CurrentAt is Current for a change whose record ends at lsn: a definition
// a later DDL replaced wins over the live catalog. changed reports that it
// differs from the definition last handed out, so the Relation message
// goes out again.
func (s *CatalogSnapshot) CurrentAt(r storage.RelFileNode, lsn uint64) (def *RelationDef, changed, ok bool) {
	if s.live != nil && lsn != 0 && r.RelOid >= catalog.FirstNormalObjectId {
		relid := s.live.RelidByRelfilenumber(r)
		if h := s.history.relationDefAt(s.db(), relid, lsn); h != nil {
			s.mu.Lock()
			prev := s.rels[relid]
			s.rels[relid] = h
			s.mu.Unlock()
			return h, prev == nil || !relationDefsEqual(prev, h), true
		}
	}
	return s.Current(r)
}

// db is the namespace of the snapshot's relations.
func (s *CatalogSnapshot) db() uint32 {
	if len(s.dbOid) > 0 {
		return s.dbOid[0]
	}
	return catalog.DefaultDBOid
}
