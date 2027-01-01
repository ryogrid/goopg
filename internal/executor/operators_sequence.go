package executor

// operators_sequence.go — PostgreSQL sequence implementation.
//
// Implements the process-global sequence registry and the sequence
// manipulation functions (nextval, currval, setval, lastval).
//
// Sequences are named objects with an auto-incrementing int64 counter.
// The registry is shared across connections (process-global) because
// sequences are database objects, not session-local objects. Per-session
// state (currval / lastval) is stored in the executor Context.
//
// M0097-0009.

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/access/transam/xlog"
)

// seqState holds the mutable state of one sequence.
type seqState struct {
	current   atomic.Int64
	start     int64
	increment int64
	min       int64
	max       int64
	cache     int64 // CACHE n (preallocation size); PG default 1
	cycle     bool
	called    atomic.Bool // true after first nextval or setval
	owner     seqOwner    // the column it belongs to
	schema    string      // schema name (default "public")
	seqName   string      // bare sequence name (no schema prefix)
	dataType  string      // "smallint", "integer", or "bigint" (default)
	temporary bool        // true for TEMPORARY sequences (allowed in READ ONLY txns)
	dbOid     uint32      // owning database oid (M0122-0007 4e); immutable after creation
	mu        sync.Mutex  // serialises nextval

	// Restart persistence (RecordKindSequenceState — see wal/recovery.go).
	// colSpelling is the serial spelling ("bigserial", ...) when this
	// sequence backs a SERIAL column; identityKind is 1/2 for GENERATED
	// BY DEFAULT/ALWAYS identity columns. Both ride the WAL record so
	// startup replay can restore the owning column's catalog markers.
	// logHorizon is the highest (lowest, for descending sequences) value
	// covered by a WAL record: nextval pre-logs 32 values ahead (upstream
	// SEQ_LOG_VALS, postgres/src/backend/commands/sequence.c) and only
	// re-logs when a fetched value crosses the horizon. Guarded by mu.
	colSpelling  string
	identityKind byte
	logHorizon   int64
	hasLogged    bool

	// logMu is held while the counter is written to the WAL, so that a value
	// counts as covered only after its record is there. Taken before mu.
	logMu sync.Mutex

	// pageLogCnt is the on-page log_cnt, valid while hasPageLogCnt: after
	// the counter was restored from the sequence page (startup reload, or
	// a standby replaying XLOG_SEQ_LOG) SELECT * FROM seq shows the page
	// as PG's read_seq_tuple does, until this server advances or sets the
	// sequence itself. Guarded by mu. M0149-0077a.
	pageLogCnt    int64
	hasPageLogCnt bool

	// fromColumn: the counter is not known and starts after the largest value
	// of the column (AdoptColumnSequences). adopt serialises that.
	fromColumn atomic.Bool
	adopt      sync.Mutex
}

// nextVal atomically advances the sequence and returns the new value.
func (s *seqState) nextVal() (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hasPageLogCnt = false
	cur := s.current.Load()
	// current is the sequence page's last_value and called its is_called,
	// as in PG (M0149-0003): a sequence not yet called hands out
	// last_value itself (nextval_internal's `if (!is_called)` branch).
	if !s.called.Load() {
		s.called.Store(true)
		return cur, nil
	}
	next := cur + s.increment
	// review/260831-2 EO2-2: int64 addition wraps silently, so a large
	// increment near the ceiling produced a NEGATIVE "next" that passed the
	// `next > s.max` test and was handed out as a sequence value. PG detects
	// the overflow before comparing (sequence.c nextval_internal:
	// `(maxv >= 0 && next > maxv - incby) || (maxv < 0 && next + incby > maxv)`)
	// and reports the same "reached maximum value" error, verified on PG 18.3.
	overflowed := (s.increment > 0 && next < cur) || (s.increment < 0 && next > cur)
	seqName := s.schema + "." + s.seqName
	if s.schema == "" || s.schema == "public" {
		seqName = s.seqName
	}
	if s.increment > 0 {
		if overflowed || next > s.max {
			if s.cycle {
				next = s.min
				s.hasLogged = false // the horizon was for the last round
			} else {
				return 0, fmt.Errorf("nextval: reached maximum value of sequence %q (%d)", seqName, s.max)
			}
		}
	} else {
		if overflowed || next < s.min {
			if s.cycle {
				next = s.max
				s.hasLogged = false
			} else {
				return 0, fmt.Errorf("nextval: reached minimum value of sequence %q (%d)", seqName, s.min)
			}
		}
	}
	s.current.Store(next)
	s.called.Store(true)
	return next, nil
}

// seqRegistry is the process-global sequence store, namespaced by dbOid
// (M0122-0007 4e) — the key is "<dbOid>:<normalised name>" so that two
// distinct databases can each have their own same-named sequence without
// aliasing onto one shared counter.
var seqRegistry sync.Map // map[string]*seqState

// seqKey normalises a sequence name and dbOid to a registry key.
func seqKey(name string, dbOid uint32) string {
	return fmt.Sprintf("%d:%s", dbOid, localSeqName(name))
}

// localSeqName is the name of a sequence without the schema public.
func localSeqName(name string) string {
	return strings.TrimPrefix(strings.TrimSpace(name), "public.")
}

// resolveSeqDBOid returns the target dbOid for a seqRegistry entry point: the
// first element of dbOid if the caller supplied one, else DefaultDBOid —
// mirrors catalog.resolveDBOid's trailing-variadic convention (M0122-0007
// slice 4b-ii) so every pre-4e call site (which passes none) keeps resolving
// to exactly the DefaultDBOid it implicitly used before this namespacing.
func resolveSeqDBOid(dbOid []uint32) uint32 {
	if len(dbOid) > 0 {
		return dbOid[0]
	}
	return catalog.DefaultDBOid
}

// RegisterSequence creates or replaces a sequence in the registry.
// Called by CREATE SEQUENCE and by SERIAL column initialisation.
func RegisterSequence(name string, start, increment, min, max int64, cycle bool, dbOid ...uint32) {
	oid := resolveSeqDBOid(dbOid)
	schema, bare := splitSeqName(localSeqName(name))
	s := &seqState{
		start:     start,
		increment: increment,
		min:       min,
		max:       max,
		cache:     1, // PG default; overridden by SetSequenceCache for CACHE n
		cycle:     cycle,
		schema:    schema,
		seqName:   bare,
		dataType:  "bigint",
		dbOid:     oid,
	}
	// A new sequence's page holds last_value = start, is_called = false
	// (DefineSequence), so the first nextval returns start.
	s.current.Store(start)
	seqRegistry.Store(seqKey(name, oid), s)
}

// SetSequenceDataType records the declared data type of a sequence (e.g. from
// CREATE SEQUENCE ... AS smallint). M0097-0068.
func SetSequenceDataType(name, dataType string, dbOid ...uint32) {
	v, ok := seqRegistry.Load(seqKey(name, resolveSeqDBOid(dbOid)))
	if !ok {
		return
	}
	s := v.(*seqState)
	s.mu.Lock()
	s.dataType = dataType
	s.mu.Unlock()
}

// SetSequenceCache records the declared CACHE size of a sequence (e.g. from
// CREATE/ALTER SEQUENCE ... CACHE n). Values < 1 are clamped to 1, matching PG's
// minimum. DU-002 slice 130.
func SetSequenceCache(name string, cache int64, dbOid ...uint32) {
	v, ok := seqRegistry.Load(seqKey(name, resolveSeqDBOid(dbOid)))
	if !ok {
		return
	}
	if cache < 1 {
		cache = 1
	}
	s := v.(*seqState)
	s.mu.Lock()
	s.cache = cache
	s.mu.Unlock()
}

// SetSequenceTemporary marks a sequence as temporary (allowed in READ ONLY txns).
// M0097-0024.
func SetSequenceTemporary(name string, tmp bool, dbOid ...uint32) {
	v, ok := seqRegistry.Load(seqKey(name, resolveSeqDBOid(dbOid)))
	if !ok {
		return
	}
	s := v.(*seqState)
	s.mu.Lock()
	s.temporary = tmp
	s.mu.Unlock()
}

// IsSequenceTemporary returns true if the named sequence is temporary.
func IsSequenceTemporary(name string, dbOid ...uint32) bool {
	v, ok := seqRegistry.Load(seqKey(name, resolveSeqDBOid(dbOid)))
	if !ok {
		return false
	}
	s := v.(*seqState)
	s.mu.Lock()
	tmp := s.temporary
	s.mu.Unlock()
	return tmp
}

// splitSeqName splits "schema.name" into (schema, name).
// If no schema prefix is present, schema defaults to "public".
func splitSeqName(name string) (schema, bare string) {
	if i := strings.Index(name, "."); i >= 0 {
		return name[:i], name[i+1:]
	}
	return "public", name
}

// LookupSequence returns the seqState for name, or nil if not found.
func LookupSequence(name string, dbOid ...uint32) *seqState {
	return loadSequence(name, resolveSeqDBOid(dbOid))
}

// DropSequence removes a sequence from the registry. M0097-0038.
func DropSequence(name string, dbOid ...uint32) bool {
	_, loaded := seqRegistry.LoadAndDelete(seqKey(name, resolveSeqDBOid(dbOid)))
	return loaded
}

// RenameSequence moves a sequence from oldName to newName in the registry.
// Updates the internal schema/seqName fields. Returns false if oldName is not found.
// M0097-0024.
func RenameSequence(oldName, newName string, dbOid ...uint32) bool {
	oid := resolveSeqDBOid(dbOid)
	v, loaded := seqRegistry.LoadAndDelete(seqKey(oldName, oid))
	if !loaded {
		return false
	}
	s := v.(*seqState)
	s.mu.Lock()
	schema, bare := splitSeqName(localSeqName(newName))
	s.schema = schema
	s.seqName = bare
	s.mu.Unlock()
	seqRegistry.Store(seqKey(newName, oid), s)
	return true
}

// SequenceRowData returns (lastValue, logCnt, isCalled) for SELECT * FROM seq.
// lastValue is the last returned value when called; when not yet called it is
// the value the next nextval will return (start for a fresh sequence, or N
// after setval(N,false) / RESTART WITH N) — i.e. the on-disk last_value pg_dump
// reads from the sequence relation.
// logCnt is the number of values that the WAL already covers after lastValue.
// Returns ok=false if the sequence does not exist. M0097-0024.
func SequenceRowData(name string, dbOid ...uint32) (lastValue int64, logCnt int64, isCalled bool, ok bool) {
	v, exists := seqRegistry.Load(seqKey(name, resolveSeqDBOid(dbOid)))
	if !exists {
		return 0, 0, false, false
	}
	s := v.(*seqState)
	s.mu.Lock()
	isCalled = s.called.Load()
	// current is last_value in both states (M0149-0003): for a sequence
	// not yet called it is the value the next nextval returns (start, or N
	// after setval(N, false) / RESTART WITH N), as pg_dump reads it.
	lastValue = s.current.Load()
	logCnt = s.logCntLocked()
	s.mu.Unlock()
	return lastValue, logCnt, isCalled, true
}

// logCntLocked is log_cnt of the sequence page. Caller must hold s.mu.
func (s *seqState) logCntLocked() int64 {
	switch {
	case s.hasPageLogCnt:
		return s.pageLogCnt
	case !s.called.Load():
		return 0
	case !s.hasLogged || s.increment == 0:
		return seqLogVals
	}
	if n := (s.logHorizon - s.current.Load()) / s.increment; n >= 0 {
		return n
	}
	return seqLogVals // nextval is about to log
}

// ResetSequence resets a sequence to its start value (equivalent to TRUNCATE ... RESTART IDENTITY).
// Returns false if the sequence does not exist.
func ResetSequence(name string, dbOid ...uint32) bool {
	v, ok := seqRegistry.Load(seqKey(name, resolveSeqDBOid(dbOid)))
	if !ok {
		return false
	}
	s := v.(*seqState)
	s.mu.Lock()
	defer s.mu.Unlock()
	// ResetSequence: last_value = start, is_called = false.
	s.fromColumn.Store(false)
	s.current.Store(s.start)
	s.called.Store(false)
	return true
}

// GetSequenceCurrentValue returns the sequence's last_value and is_called.
// Returns ok=false if not found.
func GetSequenceCurrentValue(name string, dbOid ...uint32) (int64, bool, bool) {
	v, ok := seqRegistry.Load(seqKey(name, resolveSeqDBOid(dbOid)))
	if !ok {
		return 0, false, false
	}
	s := v.(*seqState)
	return s.current.Load(), s.called.Load(), true
}

// ─── Restart persistence (RecordKindSequenceState / RecordKindDropSequence) ───
//
// goopg's sequence registry is in-memory only, so every state change that must
// survive a restart is WAL-logged as a full-state snapshot and re-applied by
// internal/initdb/sequence_ddl_recovery.go. nextval pre-logs 32 values ahead
// (upstream SEQ_LOG_VALS, postgres/src/backend/commands/sequence.c) so an
// insert-heavy workload pays one tiny record per 32 fetches; a crash loses at
// most the pre-logged gap, exactly like PostgreSQL.

// SetSequenceColumnMarker records that the sequence backs a SERIAL column
// (spelling = "serial"/"bigserial"/... as stored in the column's catalog
// type) or an identity column (identityKind 1 = BY DEFAULT, 2 = ALWAYS).
// The marker rides the sequence's WAL state record so startup replay can
// restore the owning column's catalog markers, which the INSERT
// auto-increment path keys on.
func SetSequenceColumnMarker(name, spelling string, identityKind byte, dbOid ...uint32) {
	v, ok := seqRegistry.Load(seqKey(name, resolveSeqDBOid(dbOid)))
	if !ok {
		return
	}
	s := v.(*seqState)
	s.mu.Lock()
	s.colSpelling = spelling
	s.identityKind = identityKind
	s.mu.Unlock()
}

// payloadLocked builds the WAL snapshot for s with the given counter state.
// Caller must hold s.mu.
func (s *seqState) payloadLocked(current int64, called bool) xlog.SequenceStatePayload {
	name := s.seqName
	if s.schema != "" && s.schema != "public" {
		name = s.schema + "." + s.seqName
	}
	return xlog.SequenceStatePayload{
		Name:         name,
		Start:        s.start,
		Increment:    s.increment,
		Min:          s.min,
		Max:          s.max,
		Cache:        s.cache,
		Current:      current,
		Cycle:        s.cycle,
		Called:       called,
		DataType:     s.dataType,
		OwnerTable:   s.owner.table,
		OwnerColumn:  s.owner.column,
		ColSpelling:  s.colSpelling,
		IdentityKind: s.identityKind,
		DBOid:        s.dbOid,
	}
}

// WALLogSequenceState snapshots the sequence's exact live state and appends a
// RecordKindSequenceState record. Called after any definition-level mutation
// (CREATE TABLE with SERIAL/IDENTITY, CREATE/ALTER SEQUENCE, setval, TRUNCATE
// ... RESTART IDENTITY). Temporary sequences are session-scoped and never
// logged. A nil ctx/WAL (tests, WAL-less servers) is a no-op.
func WALLogSequenceState(ctx *Context, name string) {
	walLogSequenceState(ctx, name, true)
}

// walLogSequenceStateInPlace is WALLogSequenceState for setval, which PG
// applies to the main fork's page in place (do_setval): an unlogged
// sequence's init fork keeps the state of its last definition rewrite.
func walLogSequenceStateInPlace(ctx *Context, name string) {
	walLogSequenceState(ctx, name, false)
}

func walLogSequenceState(ctx *Context, name string, rewriteInit bool) {
	if p, ok := writeSequenceCounter(ctx, name, rewriteInit); ok {
		// B1.3 (doc 02c §3): the DEFINITION journals as a real pg_sequence heap
		// row (INSERT/UPDATE via the fingerprint-gated upsert; counter-only
		// snapshots skip).
		syncSequenceDefinitionToCatalogHeap(ctx, name, p)
	}
}

// writeSequenceCounter writes the sequence's live counter to its page. ok is
// false when there is nothing to write.
func writeSequenceCounter(ctx *Context, name string, rewriteInit bool) (p xlog.SequenceStatePayload, ok bool) {
	if ctx == nil || ctx.WAL == nil {
		return p, false
	}
	s := LookupSequence(name, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid))
	if s == nil {
		return p, false
	}
	s.logMu.Lock()
	defer s.logMu.Unlock()
	s.mu.Lock()
	if s.temporary {
		s.mu.Unlock()
		return p, false
	}
	cur := s.current.Load()
	called := s.called.Load()
	p = s.payloadLocked(cur, called)
	s.logHorizon = s.loggedHorizonLocked(cur, called)
	s.hasLogged = true
	s.mu.Unlock()
	assignXIDForSequenceWAL(ctx, name, p.DBOid)
	// B1.3b: the COUNTER journals as XLOG_SEQ_LOG — a rewrite of the
	// sequence relation's single physical page (replacing the retired
	// RecordKindSequenceState). Best-effort like the walLog* helpers.
	WriteSequencePageAndLog(ctx, name, p.DBOid, p.Current, 0, p.Called)
	// An unlogged sequence's definition rewrite (DefineSequence,
	// AlterSequence, ResetSequence) fills its init fork too
	// (fill_seq_with_data). M0149-0003.
	if rewriteInit && sequenceIsUnlogged(ctx, name, p.DBOid) {
		writeSequenceInitFork(ctx, name, p.DBOid, p.Current, p.Called)
	}
	return p, true
}

// SnapshotSequenceState returns the sequence's exact live definitional state
// (start/increment/bounds/cache/cycle/current counter/called flag/ownership
// markers), or ok=false if no such non-temporary sequence exists under dbOid.
// Used by CREATE DATABASE ... TEMPLATE's sequence-clone path
// (internal/server/database_ddl.go) to capture a template sequence's state
// without exposing the unexported seqState type across the package boundary.
// A temporary sequence (session-scoped) is never a valid clone source —
// resolveCreateDatabaseTemplate rejects any template containing one before
// this is ever called, so ok=false here would only mean a concurrent DROP
// SEQUENCE raced the clone (the source-database busy guard makes this rare
// in practice, but the caller must still handle it explicitly).
func SnapshotSequenceState(name string, dbOid uint32) (xlog.SequenceStatePayload, bool) {
	v, ok := seqRegistry.Load(seqKey(name, dbOid))
	if !ok {
		return xlog.SequenceStatePayload{}, false
	}
	s := v.(*seqState)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.temporary {
		return xlog.SequenceStatePayload{}, false
	}
	return s.payloadLocked(s.current.Load(), s.called.Load()), true
}

// assignXIDForSequenceWAL gives the transaction an xid before it logs a
// sequence change, as nextval_internal, do_setval and AlterSequence do
// (sequence.c): its commit then flushes the WAL and waits for the synchronous
// standbys. Without one a crash could hand out the same value twice. A context
// with no transaction manager (an undo) has nothing to commit. M0149-0111.
func assignXIDForSequenceWAL(ctx *Context, name string, dbOid uint32) {
	if ctx.TxnMgr != nil && !sequenceIsUnlogged(ctx, name, dbOid) {
		_ = ctx.MaterializeWriterXID()
	}
}

// seqLogVals is SEQ_LOG_VALS (sequence.c).
const seqLogVals = 32

// maybePreLogNextval WAL-logs the sequence state with the counter advanced
// SEQ_LOG_VALS (32) values ahead of the just-fetched v, when v has crossed the
// previously logged horizon. Mirrors upstream sequence.c: replaying the
// pre-logged horizon never repeats a handed-out value; a crash wastes at most
// the 32-value gap. Cycled sequences may repeat values after a crash within
// the wrapped range (same caveat as PG's unlogged gap semantics; v0 accepts it).
func (s *seqState) maybePreLogNextval(ctx *Context, v int64) {
	if ctx == nil || ctx.WAL == nil {
		return
	}
	if s.coversValue(v) {
		return
	}
	s.logMu.Lock()
	defer s.logMu.Unlock()
	if s.coversValue(v) {
		return
	}
	s.mu.Lock()
	horizon := v + seqLogVals*s.increment
	if s.increment > 0 && (horizon > s.max || horizon < v) {
		horizon = s.max
	} else if s.increment < 0 && (horizon < s.min || horizon > v) {
		horizon = s.min
	}
	p := s.payloadLocked(horizon, true)
	s.mu.Unlock()
	assignXIDForSequenceWAL(ctx, p.Name, p.DBOid)
	// B1.3b: the pre-log horizon rides XLOG_SEQ_LOG (crash restarts at the
	// horizon, skipping ≤ SEQ_LOG_VALS values — PG-identical).
	WriteSequencePageAndLog(ctx, p.Name, p.DBOid, p.Current, 0, p.Called)
	s.mu.Lock()
	s.logHorizon = horizon
	s.hasLogged = true
	s.mu.Unlock()
}

// coversValue reports whether v needs no WAL record: a temporary sequence is
// not logged, and the WAL may already hold a later value.
func (s *seqState) coversValue(v int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.temporary || s.hasLogged &&
		((s.increment > 0 && v <= s.logHorizon) || (s.increment < 0 && v >= s.logHorizon))
}

// WriteSequenceCounters gives the pages of all sequences their true counters
// before the shutdown checkpoint. While the server runs, a page holds the
// value logged ahead, for a crash; PostgreSQL's page always holds the true
// one, so its sequences go on without a gap after a clean stop. The change is
// logged because the page may be torn if the machine fails before the
// checkpoint. ctx needs the pool, the catalog and the WAL; no session may use
// a sequence any more.
func WriteSequenceCounters(ctx *Context) {
	seqRegistry.Range(func(_, v any) bool {
		s := v.(*seqState)
		s.logMu.Lock()
		defer s.logMu.Unlock()
		s.mu.Lock()
		cur, called := s.current.Load(), s.called.Load()
		if s.temporary || !s.hasLogged || !called || s.fromColumn.Load() || s.logHorizon == cur {
			s.mu.Unlock()
			return true
		}
		p, logCnt := s.payloadLocked(cur, called), s.logCntLocked()
		s.logHorizon = cur
		s.pageLogCnt, s.hasPageLogCnt = logCnt, true
		s.mu.Unlock()
		c := *ctx
		c.CurrentDatabaseOid = p.DBOid
		WriteSequencePageAndLog(&c, p.Name, p.DBOid, p.Current, logCnt, p.Called)
		return true
	})
}

// autoGenerateSerialValues fills nextval() values for SERIAL/BIGSERIAL/
// SMALLSERIAL and IDENTITY columns whose slot is still NULL and was NOT
// explicitly supplied by the INSERT (an explicit NULL must fall through to
// the NOT NULL check, mirroring PG). Shared by the plain-insert path
// (operators_storage.go) and the upsert path (operators_upsert.go) — the two
// are sibling paths and previously diverged: INSERT ... ON CONFLICT skipped
// auto-generation entirely, leaving NULL bigserial ids (surfaced by
// WordPress's option upserts writing 34 NULL wp_options.option_id rows).
// M0097-0009 / root-0020.
func autoGenerateSerialValues(ctx *Context, tbl *catalog.Table, cols []catalog.Column, row Row, missing []bool) error {
	for i, col := range cols {
		if !row[i].IsNull() || !missing[i] {
			continue
		}
		if !col.IdentityColumn && !catalog.IsSerialTypeName(col.Type.Name) {
			continue
		}
		seq := columnSequence(ctx.Catalog, tbl, col.Name, ctxSeqDBOid(ctx))
		if seq == "" {
			continue
		}
		v, err := nextSequenceValue(ctx, seq, !col.IdentityColumn)
		if err != nil {
			return err
		}
		row[i] = v
	}
	return nil
}

// RestoreSequenceFromWAL re-registers a sequence from a replayed
// RecordKindSequenceState record (last record wins). Counter state is
// restored exactly as logged: Current is the pre-logged horizon for records
// emitted by nextval, or the exact value for create/alter/setval snapshots.
func RestoreSequenceFromWAL(p xlog.SequenceStatePayload) {
	dbOid := catalog.NamespaceDBOid(p.DBOid)
	RegisterSequence(p.Name, p.Start, p.Increment, p.Min, p.Max, p.Cycle, dbOid)
	if p.Cache > 1 {
		SetSequenceCache(p.Name, p.Cache, dbOid)
	}
	if p.DataType != "" {
		SetSequenceDataType(p.Name, p.DataType, dbOid)
	}
	SetSequenceOwner(p.Name, p.OwnerTable, p.OwnerColumn, dbOid)
	SetSequenceColumnMarker(p.Name, p.ColSpelling, p.IdentityKind, dbOid)
	s := LookupSequence(p.Name, dbOid)
	if s == nil {
		return
	}
	s.current.Store(p.Current)
	s.called.Store(p.Called)
	s.mu.Lock()
	s.logHorizon = s.loggedHorizonLocked(p.Current, p.Called)
	s.hasLogged = true
	s.mu.Unlock()
}

// HasSequence reports whether the registry has the sequence of p, with the same
// definition; the counter may differ.
func HasSequence(p xlog.SequenceStatePayload) bool {
	s := LookupSequence(p.Name, p.DBOid)
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	have := s.payloadLocked(p.Current, p.Called)
	p.Cache = max(p.Cache, 1)
	p.DBOid = have.DBOid
	return have == p
}

// RetainSequences drops the sequences of all databases that are not in keep, by
// database and name.
func RetainSequences(keep map[uint32]map[string]bool) {
	seqRegistry.Range(func(key, v any) bool {
		s := v.(*seqState)
		s.mu.Lock()
		name := s.payloadLocked(0, false).Name
		s.mu.Unlock()
		if !keep[s.dbOid][name] {
			seqRegistry.CompareAndDelete(key, v)
		}
		return true
	})
}

// loggedHorizonLocked is the last value a logged page state covers. A page
// that is not yet called covers nothing: its last_value is the value the
// next nextval hands out, which must still be logged as called (or a crash
// or restart would hand it out again).
func (s *seqState) loggedHorizonLocked(lastValue int64, called bool) int64 {
	if called {
		return lastValue
	}
	return lastValue - s.increment
}

// SetSequenceCurrentValue restores last_value and is_called (ROLLBACK of
// RESTART IDENTITY).
func SetSequenceCurrentValue(name string, val int64, called bool, dbOid ...uint32) bool {
	v, ok := seqRegistry.Load(seqKey(name, resolveSeqDBOid(dbOid)))
	if !ok {
		return false
	}
	s := v.(*seqState)
	s.mu.Lock()
	s.hasPageLogCnt = false
	s.mu.Unlock()
	s.current.Store(val)
	s.called.Store(called)
	return true
}

// SetSequencePageState sets a sequence's counter from its on-disk page
// tuple (last_value, log_cnt, is_called), as the startup reload and a
// standby's XLOG_SEQ_LOG replay see it. SELECT * FROM seq then shows the
// page, the way PG reads the sequence buffer (read_seq_tuple). It returns
// false when the sequence is not registered. M0149-0077a.
func SetSequencePageState(name string, lastValue, logCnt int64, called bool, dbOid ...uint32) bool {
	v, ok := seqRegistry.Load(seqKey(name, resolveSeqDBOid(dbOid)))
	if !ok {
		return false
	}
	s := v.(*seqState)
	s.mu.Lock()
	s.current.Store(lastValue)
	s.called.Store(called)
	s.pageLogCnt, s.hasPageLogCnt = logCnt, true
	s.logHorizon = s.loggedHorizonLocked(lastValue, called)
	s.hasLogged = true
	s.mu.Unlock()
	return true
}

// sequenceName is the name under which the registry knows a sequence relation.
func sequenceName(tbl *catalog.Table) string {
	if tbl.Schema == "" || tbl.Schema == "public" {
		return tbl.Name
	}
	return tbl.Schema + "." + tbl.Name
}

// seqNameFromDatum resolves a sequence name from a Datum argument.
// When the caller uses 'seqname'::regclass, the cast produces a KindInt OID;
// we resolve it back to a name via the catalog. Plain text args go through
// StringValue as before.
func seqNameFromDatum(d Datum, ctx *Context) string {
	if d.Kind == KindInt && ctx != nil && ctx.Catalog != nil {
		if im, ok := underlyingInMemory(ctx.Catalog); ok {
			if tbl, found := im.LookupTableByOID(uint32(d.Int), ctxSeqDBOid(ctx)); found && tbl != nil {
				return sequenceName(tbl)
			}
		}
	}
	name := d.StringValue()
	// As regclassin reads it. A name it does not find stays for the message.
	if schema, bare, ok := splitRegQualifiedName(name); ok {
		if tbl, found := lookupTableOnSearchPath(ctx, parser.ObjectName{Schema: schema, Name: bare}, ctxSeqDBOid(ctx)); found && tbl.IsSequence {
			return sequenceName(tbl)
		}
	}
	return name
}

// ctxSeqDBOid resolves the seqRegistry dbOid for a Context, defaulting to
// DefaultDBOid when ctx is nil (e.g. a test calling an eval* function
// directly with no session).
func ctxSeqDBOid(ctx *Context) uint32 {
	if ctx == nil {
		return catalog.DefaultDBOid
	}
	return catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)
}

// resolveSeqCatalogTable resolves the *catalog.Table for a sequence name
// (bare or schema-qualified), used by the nextval/currval/setval/lastval ACL
// checks below. Mirrors the name-splitting evalNextval already did for its
// lock lookup (M0134-0069 bucket 5). Returns nil if ctx/catalog is unset or
// the sequence isn't found in the catalog (e.g. a not-yet-flushed test
// registry entry) — callers treat a nil table as "no ACL to enforce",
// matching goopg's existing catalog-optional test-harness convention.
func resolveSeqCatalogTable(ctx *Context, name string, dbOid uint32) *catalog.Table {
	if ctx == nil || ctx.Catalog == nil {
		return nil
	}
	schema, bare := splitSeqName(name) // as the registry has it
	if tbl, ok := ctx.Catalog.LookupTable(parser.ObjectName{Schema: schema, Name: bare}, dbOid); ok {
		return tbl
	}
	if tbl, ok := ctx.Catalog.LookupTable(parser.ObjectName{Name: name}, dbOid); ok {
		return tbl
	}
	return nil
}

// seqWrongRelkindError returns the 42809 error PG raises when a
// nextval/currval/setval/lastval/ALTER SEQUENCE target resolves to a catalog
// relation that exists but is NOT a sequence. Mirrors PG's sequence_open ->
// validate_relation_kind (postgres/src/backend/access/sequence/sequence.c:37-46,
// 66-77): ERRCODE_WRONG_OBJECT_TYPE (42809), errmsg("cannot open relation
// \"%s\"", name), errdetail_relkind_not_supported(relkind) for DETAIL
// (postgres/src/backend/catalog/pg_class.c:24-52).
//
// Returns nil when name doesn't resolve to any catalog relation at all (the
// caller falls through to its own not-found handling) or when it resolves to
// a genuine sequence.
func seqWrongRelkindError(ctx *Context, name string, dbOid uint32) *ExecError {
	tbl := resolveSeqCatalogTable(ctx, name, dbOid)
	if tbl == nil || tbl.IsSequence {
		return nil
	}
	return &ExecError{
		Code:    "42809",
		Message: fmt.Sprintf("cannot open relation %q", name),
		Detail:  relkindNotSupportedDetail(tbl),
	}
}

// evalNextval implements nextval(sequence_name text) → int8.
// Advances the sequence and returns the new value. Also stores the
// value in ctx.LastSeqVal and ctx.CurrSeqVals for currval/lastval.
func evalNextval(args []Datum, ctx *Context) (Datum, error) {
	if len(args) == 0 {
		return NullDatum, nil
	}
	if args[0].IsNull() {
		return NullDatum, nil
	}
	return nextSequenceValue(ctx, seqNameFromDatum(args[0], ctx), true)
}

// openSequence is init_sequence. Its lock waits for a transaction that has
// altered or dropped the sequence, which may have another name after that.
// Without a catalog (tests) tbl is nil and there is no lock.
func openSequence(ctx *Context, name string, dbOid uint32) (s *seqState, tbl *catalog.Table, newName string, err error) {
	if tbl = resolveSeqCatalogTable(ctx, name, dbOid); tbl != nil && tbl.IsSequence {
		if err := ctx.acquireSequenceLockTxn(ctx.Catalog.RelFileNode(tbl)); err != nil {
			return nil, nil, "", err
		}
		if im, ok := underlyingInMemory(ctx.Catalog); ok {
			locked, ok := im.LookupTableByOID(tbl.OID, dbOid)
			if !ok {
				return nil, nil, "", &ExecError{Code: "XX000", Message: fmt.Sprintf("could not open relation with OID %d", tbl.OID)}
			}
			tbl, name = locked, sequenceName(locked)
		}
	}
	if tbl != nil || ctx == nil || ctx.Catalog == nil {
		if s = LookupSequence(name, dbOid); s != nil {
			return s, tbl, name, nil
		}
	}
	if err := seqWrongRelkindError(ctx, name, dbOid); err != nil {
		return nil, nil, "", err
	}
	return nil, nil, "", &ExecError{Code: "42P01", Message: fmt.Sprintf("relation %q does not exist", name)}
}

// nextSequenceValue is nextval_internal; checkACL is check_permissions.
func nextSequenceValue(ctx *Context, name string, checkACL bool) (Datum, error) {
	dbOid := ctxSeqDBOid(ctx)
	// Read-only transaction guard: non-temp sequences cannot be advanced.
	if XactReadOnly(ctx) && !IsSequenceTemporary(name, dbOid) {
		return Datum{}, &ExecError{Code: "25006", Message: "cannot execute nextval() in a read-only transaction"}
	}
	s, tbl, name, err := openSequence(ctx, name, dbOid)
	if err != nil {
		return Datum{}, err
	}
	// nextval requires USAGE or UPDATE (sequence.c nextval_internal ~649-655).
	if tbl != nil && checkACL && !dmlPrivilegePermittedAsAny(ctx, tbl, privilegeRole(ctx), "USAGE", "UPDATE") {
		return Datum{}, &ExecError{Code: "42501", Message: fmt.Sprintf("permission denied for sequence %s", tbl.Name)}
	}
	if err := s.startAfterColumn(ctx); err != nil {
		return Datum{}, err
	}
	v, err := s.nextVal()
	if err != nil {
		return Datum{}, &ExecError{Code: "2200H", Message: err.Error()}
	}
	// Restart persistence: pre-log the counter 32 values ahead when v crosses
	// the logged horizon (SEQ_LOG_VALS semantics, sequence.c).
	s.maybePreLogNextval(ctx, v)
	// Store for currval / lastval.
	if ctx != nil {
		if ctx.CurrSeqVals == nil {
			ctx.CurrSeqVals = make(map[string]int64)
		}
		ctx.CurrSeqVals[seqKey(name, dbOid)] = v
		ctx.LastSeqVal = v
		ctx.LastSeqSet = true
		ctx.LastSeqName = name
	}
	return Datum{Kind: KindInt, Int: v}, nil
}

// evalCurrval implements currval(sequence_name text) → int8.
// Returns the most recent value returned by nextval for this sequence
// in the current session. Errors if nextval has not been called.
func evalCurrval(args []Datum, ctx *Context) (Datum, error) {
	if len(args) == 0 {
		return NullDatum, nil
	}
	if args[0].IsNull() {
		return NullDatum, nil
	}
	name := seqNameFromDatum(args[0], ctx)
	dbOid := ctxSeqDBOid(ctx)
	if rkErr := seqWrongRelkindError(ctx, name, dbOid); rkErr != nil {
		return Datum{}, rkErr
	}
	if tbl := resolveSeqCatalogTable(ctx, name, dbOid); tbl != nil {
		// currval requires SELECT or USAGE (sequence.c currval_oid ~876-881).
		if !dmlPrivilegePermittedAsAny(ctx, tbl, privilegeRole(ctx), "SELECT", "USAGE") {
			return Datum{}, &ExecError{Code: "42501", Message: fmt.Sprintf("permission denied for sequence %s", tbl.Name)}
		}
	}
	if ctx == nil || ctx.CurrSeqVals == nil {
		return Datum{}, &ExecError{Code: "55000", Message: fmt.Sprintf("currval of sequence %q is not yet defined in this session", name)}
	}
	v, ok := ctx.CurrSeqVals[seqKey(name, dbOid)]
	if !ok {
		return Datum{}, &ExecError{Code: "55000", Message: fmt.Sprintf("currval of sequence %q is not yet defined in this session", name)}
	}
	return Datum{Kind: KindInt, Int: v}, nil
}

// evalSetval implements setval(sequence_name text, value int8 [, is_called bool]) → int8.
// Sets the current value of the sequence. If is_called is true (default),
// the next nextval will return value+increment. If false, nextval returns value.
func evalSetval(args []Datum, ctx *Context) (Datum, error) {
	if len(args) < 2 {
		return NullDatum, nil
	}
	if args[0].IsNull() || args[1].IsNull() {
		return NullDatum, nil
	}
	name := seqNameFromDatum(args[0], ctx)
	dbOid := ctxSeqDBOid(ctx)
	// Read-only transaction guard: non-temp sequences cannot be set.
	if XactReadOnly(ctx) && !IsSequenceTemporary(name, dbOid) {
		return Datum{}, &ExecError{Code: "25006", Message: "cannot execute setval() in a read-only transaction"}
	}
	value := args[1].Int
	isCalled := true
	if len(args) >= 3 && !args[2].IsNull() && args[2].Kind == KindBool {
		isCalled = args[2].BoolValue()
	}

	s, tbl, name, err := openSequence(ctx, name, dbOid)
	if err != nil {
		return Datum{}, err
	}
	// setval requires UPDATE only (sequence.c do_setval ~960-964).
	if tbl != nil && !dmlPrivilegePermittedAs(ctx, tbl, "UPDATE", privilegeRole(ctx)) {
		return Datum{}, &ExecError{Code: "42501", Message: fmt.Sprintf("permission denied for sequence %s", tbl.Name)}
	}
	// Validate value is within sequence bounds.
	s.mu.Lock()
	seqMin, seqMax := s.min, s.max
	s.mu.Unlock()
	if value < seqMin || value > seqMax {
		return Datum{}, &ExecError{Code: "22003",
			Message: fmt.Sprintf("setval: value %d is out of bounds for sequence \"%s\" (%d..%d)", value, name, seqMin, seqMax)}
	}
	// do_setval: last_value = value, is_called as given; the next nextval
	// returns value+increment when called, value itself otherwise.
	s.fromColumn.Store(false)
	s.current.Store(value)
	s.called.Store(isCalled)
	// Restart persistence: setval is a definition-level counter change —
	// log the exact new state (mirrors sequence.c do_setval's XLogInsert).
	walLogSequenceStateInPlace(ctx, name)
	// Update session state.
	if ctx != nil {
		if ctx.CurrSeqVals == nil {
			ctx.CurrSeqVals = make(map[string]int64)
		}
		ctx.CurrSeqVals[seqKey(name, dbOid)] = value
		ctx.LastSeqVal = value
		ctx.LastSeqSet = true
		ctx.LastSeqName = name
	}
	return Datum{Kind: KindInt, Int: value}, nil
}

// evalLastval implements lastval() → int8.
// Returns the most recent value returned by nextval in the current session.
func evalLastval(ctx *Context) (Datum, error) {
	if ctx == nil || !ctx.LastSeqSet {
		return Datum{}, &ExecError{Code: "55000", Message: "lastval is not yet defined in this session"}
	}
	// If the last-used sequence was dropped, lastval() must error.
	dbOid := ctxSeqDBOid(ctx)
	if ctx.LastSeqName != "" && LookupSequence(ctx.LastSeqName, dbOid) == nil {
		ctx.LastSeqSet = false
		return Datum{}, &ExecError{Code: "55000", Message: "lastval is not yet defined in this session"}
	}
	// lastval() operates on "the last sequence used by nextval in this
	// session" (sequence.c lastval ~918-923) — the ACL check (SELECT or
	// USAGE) still applies to that resolved sequence.
	if tbl := resolveSeqCatalogTable(ctx, ctx.LastSeqName, dbOid); tbl != nil {
		if !dmlPrivilegePermittedAsAny(ctx, tbl, privilegeRole(ctx), "SELECT", "USAGE") {
			return Datum{}, &ExecError{Code: "42501", Message: fmt.Sprintf("permission denied for sequence %s", tbl.Name)}
		}
	}
	return Datum{Kind: KindInt, Int: ctx.LastSeqVal}, nil
}

// SeqInfo is a snapshot of a single sequence's state, used by pg_sequences.
type SeqInfo struct {
	Schema    string
	Name      string
	DataType  string // "smallint", "integer", or "bigint"
	Start     int64
	Min       int64
	Max       int64
	Increment int64
	Cycle     bool
	LastValue int64
	Called    bool // false → last_value is NULL in pg_sequences
	Cache     int64
}

// AllSequenceInfos returns a snapshot of all registered sequences.
// Called by the pg_sequences virtual table VirtualRows callback.
func AllSequenceInfos(dbOid ...uint32) []SeqInfo {
	oid := resolveSeqDBOid(dbOid)
	var out []SeqInfo
	seqRegistry.Range(func(_, v any) bool {
		s := v.(*seqState)
		if s.dbOid != oid {
			return true
		}
		s.mu.Lock()
		dt := s.dataType
		if dt == "" {
			dt = "bigint"
		}
		info := SeqInfo{
			Schema:    s.schema,
			Name:      s.seqName,
			DataType:  dt,
			Start:     s.start,
			Min:       s.min,
			Max:       s.max,
			Increment: s.increment,
			Cycle:     s.cycle,
			Called:    s.called.Load(),
			LastValue: s.current.Load(),
			Cache:     max(s.cache, 1),
		}
		s.mu.Unlock()
		out = append(out, info)
		return true
	})
	return out
}

// sortedSequenceInfos leaves out the sequences that a session of seenBy does
// not see.
func sortedSequenceInfos(dbOid uint32, seenBy []catalog.Catalog) []SeqInfo {
	infos := AllSequenceInfos(dbOid)
	for _, cat := range seenBy {
		infos = slices.DeleteFunc(infos, func(i SeqInfo) bool {
			_, ok := cat.LookupTable(parser.ObjectName{Schema: i.Schema, Name: i.Name}, dbOid)
			return !ok
		})
	}
	sort.Slice(infos, func(i, j int) bool {
		if infos[i].Schema != infos[j].Schema {
			return infos[i].Schema < infos[j].Schema
		}
		return infos[i].Name < infos[j].Name
	})
	return infos
}

// PGSequencesRows builds dbOid's own row-set for the pg_catalog.pg_sequences
// virtual view (registered by internal/initdb's registerPgSequencesView,
// which calls this with catalog.DefaultDBOid for the unwired/test-fixture
// default path — a per-connection dbOid is wired in via
// internal/server/dispatch.go's wireExtensionRows, consumed by
// internal/executor/operators.go's valuesOp.Open). Unlike pg_sequence
// (singular, a real catalog.InMemory-backed table needing the
// PGSequenceRowsForDBOid cross-package interface), pg_sequences reads
// straight from this package's own seqRegistry via AllSequenceInfos, so no
// catalog indirection is needed. M0122-0007 4e follow-up 35 (deferred by
// follow-up 34).
func PGSequencesRows(dbOid uint32, seenBy ...catalog.Catalog) [][]string {
	infos := sortedSequenceInfos(dbOid, seenBy)
	rows := make([][]string, len(infos))
	for i, seq := range infos {
		base := []string{
			seq.Schema,
			seq.Name,
			sequenceOwnerName(dbOid, seq, seenBy), // pg_get_userbyid(c.relowner)
			seq.DataType,
			fmt.Sprintf("%d", seq.Start),
			fmt.Sprintf("%d", seq.Min),
			fmt.Sprintf("%d", seq.Max),
			fmt.Sprintf("%d", seq.Increment),
			boolTextSeq(seq.Cycle),
			fmt.Sprintf("%d", seq.Cache), // s.seqcache
		}
		if seq.Called {
			// Append last_value; omitting it leaves last_value as NULL.
			base = append(base, fmt.Sprintf("%d", seq.LastValue))
		}
		rows[i] = base
	}
	return rows
}

// sequenceOwnerName is pg_sequences.sequenceowner: the name of the
// sequence relation's owner, or "" (NULL) where no catalog is at hand.
// M0150-0036.
func sequenceOwnerName(dbOid uint32, seq SeqInfo, seenBy []catalog.Catalog) string {
	for _, cat := range seenBy {
		im, ok := underlyingInMemory(cat)
		if !ok {
			continue
		}
		if tbl, ok := cat.LookupTable(parser.ObjectName{Schema: seq.Schema, Name: seq.Name}, dbOid); ok && tbl != nil {
			return im.RoleNameForOID(tbl.OwnerOID())
		}
	}
	return ""
}

// InformationSchemaSequencesRows builds dbOid's own row-set for the
// information_schema.sequences virtual view (registered by
// internal/initdb's registerInformationSchemaSequencesView). Mirrors
// PGSequencesRows above. M0122-0007 4e follow-up 35.
func InformationSchemaSequencesRows(dbOid uint32, seenBy ...catalog.Catalog) [][]string {
	infos := sortedSequenceInfos(dbOid, seenBy)
	rows := make([][]string, len(infos))
	for i, seq := range infos {
		dt, prec := seqDataTypePrecision(seq.DataType)
		cycleOpt := "NO"
		if seq.Cycle {
			cycleOpt = "YES"
		}
		rows[i] = []string{
			"postgres", // sequence_catalog = current database
			seq.Schema,
			seq.Name,
			dt,
			fmt.Sprintf("%d", prec),
			"2", // numeric_precision_radix — always binary
			"0", // numeric_scale — always 0 for integer types
			fmt.Sprintf("%d", seq.Start),
			fmt.Sprintf("%d", seq.Min),
			fmt.Sprintf("%d", seq.Max),
			fmt.Sprintf("%d", seq.Increment),
			cycleOpt,
		}
	}
	return rows
}

// seqDataTypePrecision maps a sequence data type name to the canonical
// PostgreSQL type name and its numeric_precision value. Moved from
// internal/initdb's information_schema_sequences_view.go when its row
// building moved here (M0122-0007 4e follow-up 35).
func seqDataTypePrecision(dt string) (typeName string, precision int) {
	switch dt {
	case "smallint", "int2":
		return "smallint", 16
	case "integer", "int4", "int":
		return "integer", 32
	default: // bigint / int8 (default)
		return "bigint", 64
	}
}

// boolTextSeq formats a bool as PostgreSQL's text-mode boolean output ("t"/"f").
// Local to avoid depending on internal/initdb's boolText helper (executor
// cannot import initdb — would create an import cycle).
func boolTextSeq(b bool) string {
	if b {
		return "t"
	}
	return "f"
}

// init wires the catalog's pg_sequence (singular) row builder to the executor's
// sequence registry. The catalog owns OID resolution (seqrelid); the executor
// owns the per-sequence parameters. M0110-0001 (DU-002 slice 115).
func init() {
	catalog.SequenceParamsFunc = sequenceParamsForCatalog
	catalog.ColumnSequenceFunc = func(c *catalog.InMemory, tbl *catalog.Table, column string, dbOid uint32) *catalog.Table {
		dbOid = catalog.NamespaceDBOid(dbOid) // 0 in a table loaded at start
		return sequenceRelation(c, columnSequence(c, tbl, column, dbOid), dbOid)
	}
}

// sequenceParamsForCatalog returns the pg_sequence parameter row for the named
// sequence in dbOid's registry, or ok=false if no such sequence is
// registered there. Called by the catalog's PGSequenceRowsForDBOid/
// PGDependRowsForDBOid for each IsSequence relation. M0122-0007 4e follow-up
// 34 added the dbOid parameter (previously implicitly DefaultDBOid via
// LookupSequence's zero-value variadic).
func sequenceParamsForCatalog(qualifiedName string, dbOid uint32) (catalog.SeqParams, bool) {
	s := LookupSequence(qualifiedName, dbOid)
	if s == nil {
		return catalog.SeqParams{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	dt := s.dataType
	if dt == "" {
		dt = "bigint"
	}
	cache := s.cache
	if cache < 1 {
		cache = 1 // PG default; guards sequences registered before cache tracking
	}
	return catalog.SeqParams{
		TypeOID:   seqTypeOID(dt),
		Start:     s.start,
		Increment: s.increment,
		Max:       s.max,
		Min:       s.min,
		Cache:     cache,
		Cycle:     s.cycle,
		OwnerTable:  s.owner.table,
		OwnerColumn: s.owner.column,
		Implicit:    s.colSpelling != "" || s.identityKind != 0,
	}, true
}

// seqTypeOID maps a sequence's declared data type to its pg_type OID, which
// pg_dump renders via format_type(seqtypid, NULL). bigint is the default.
func seqTypeOID(dataType string) uint32 {
	switch dataType {
	case "smallint", "int2":
		return 21
	case "integer", "int", "int4":
		return 23
	default: // "bigint", "int8"
		return 20
	}
}

// sequenceIsUnlogged reports whether the sequence's relation is UNLOGGED.
func sequenceIsUnlogged(ctx *Context, name string, dbOid uint32) bool {
	if ctx == nil || ctx.Catalog == nil {
		return false
	}
	schema, bare := splitSeqName(name)
	tbl, ok := ctx.Catalog.LookupTable(parser.ObjectName{Schema: schema, Name: bare}, dbOid)
	return ok && tbl != nil && tbl.Unlogged
}
