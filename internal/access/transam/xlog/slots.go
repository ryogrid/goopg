// Replication-slot store for streaming replication.
//
// A physical replication slot tracks one connected (or potentially
// reconnecting) standby's position in the WAL stream. The slot's
// `RestartLSN` is the oldest WAL byte position the standby may need
// to resume from after a reconnect; the WAL retention path consults
// `min(RestartLSN ∀ active slots)` to decide what's safe to recycle.
// `ConfirmedFlushLSN` tracks the last LSN the standby confirmed it
// has durably persisted (advances on each standby-status update).
//
// Slots persist to `<DataDir>/pg_replslot/<slot_name>/state` as a
// 200-byte PG-compatible binary file (see slots_pg.go), mirroring
// upstream's per-slot directory layout. Logical slots append a 64-byte
// goopg extension for the database name. The file is rewritten via
// tempfile + rename so a crash mid-update can't leave a torn record.
//
// See docs/design/0005-0001-streaming-replication-architecture.md.
package xlog

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/goopg/goopg/internal/common/fileperm"
	"github.com/goopg/goopg/internal/storage/file"
)

// SlotKind narrows what a slot is for. Physical slots support
// streaming replication (M0005); logical slots support
// logical-decoding-based replication (M0008). The shape is shared
// to keep retention paths uniform — `MinRestartLSN` /
// `InvalidateWALRemoved` work the same for both kinds.
type SlotKind string

const (
	SlotPhysical SlotKind = "physical"
	SlotLogical  SlotKind = "logical"
)

// Slot is the in-memory image of one replication slot.
type Slot struct {
	Name              string   `json:"name"`
	Kind              SlotKind `json:"kind"`
	RestartLSN        uint64   `json:"restart_lsn"`
	ConfirmedFlushLSN uint64   `json:"confirmed_flush_lsn"`
	// Invalidated, when true, marks the slot as no longer usable
	// because the WAL it was holding back was removed (the
	// standby's lag exceeded `max_slot_wal_keep_size`). An
	// invalidated slot persists so operators can `pg_drop_replication_slot`
	// it explicitly, but the retention path stops honouring its
	// RestartLSN and a reconnecting walsender will refuse to start
	// streaming. Mirrors upstream's "invalidated" state in
	// postgres/src/backend/replication/slot.c. See
	// docs/design/0005-0001-streaming-replication-architecture.md
	// (§ Replication slot retention semantics).
	Invalidated bool `json:"invalidated"`
	// InvalidationCause is GetSlotInvalidationCauseName of the reason the
	// slot was invalidated ("wal_removed", "idle_timeout"); empty while it is
	// valid. pg_replication_slots.invalidation_reason. M0149-0037.
	InvalidationCause string `json:"-"`

	// Plugin names the output plugin a logical slot drives
	// (e.g. "pgoutput"). Empty for physical slots. Maps to
	// upstream's pg_replication_slots.plugin column. See
	// docs/design/0008-0001-logical-decoding-pipeline.md.
	Plugin string `json:"plugin,omitempty"`
	// LegacyDatabase is the database name from a state file an older goopg
	// wrote, which had no database OID. ResolveLegacyDatabases turns it
	// into DatabaseOID and clears it. It is never written. M0149-0125.
	LegacyDatabase string `json:"database,omitempty"`
	// CatalogXmin is the oldest transaction id whose catalog row
	// versions a logical slot may still need to reconstruct
	// historic snapshots for. Zero for physical slots and for
	// freshly created logical slots; populated by the decoder as
	// it advances. Maps to upstream's
	// pg_replication_slots.catalog_xmin.
	CatalogXmin uint64 `json:"catalog_xmin,omitempty"`

	// Xmin is a physical slot's data xmin: the oldest xid the standby
	// streaming from it still needs, set from its hot_standby_feedback
	// messages (PhysicalReplicationSlotNewXmin). Zero is
	// InvalidTransactionId. Maps to pg_replication_slots.xmin and holds the
	// vacuum horizon back, as PG's replication_slot_xmin does. M0149-0077i.
	Xmin uint64 `json:"xmin,omitempty"`

	// TwoPhase is a logical slot's two-phase decoding flag and TwoPhaseAt
	// the LSN from which prepared transactions are decoded at their
	// PREPARE (pg_replication_slots.two_phase / two_phase_at,
	// ReplicationSlotPersistentData). M0149-0068a.
	TwoPhase   bool   `json:"two_phase,omitempty"`
	TwoPhaseAt uint64 `json:"two_phase_at,omitempty"`

	// DatabaseOID is the pg_database.oid of the database a logical slot
	// belongs to, and 0 for a physical slot: PG tells the two apart by it
	// (SlotIsLogical, slot.h). pg_replication_slots.database is this
	// database's current name.
	DatabaseOID uint32 `json:"-"`

	// ActivePID is ReplicationSlot.active_pid: the pid of the backend that
	// holds the slot, or 0 when nobody does. It is in-memory only, so every
	// slot is free after a restart. M0149-0082b.
	ActivePID int32 `json:"-"`

	// dirty is ReplicationSlot.dirty: a confirmation moved only
	// confirmed_flush_lsn, which stays in memory until the next checkpoint
	// saves the slot (SaveDirty). M0149-0083b item 1.
	dirty bool

	// Temporary is persistency RS_TEMPORARY (RS_PERSISTENT when false):
	// such a slot is not restored at startup (RestoreSlotFromDisk drops
	// it). Failover is the slot's failover flag (synchronized to standbys
	// by the slot sync worker); Synced marks a standby slot the worker
	// created and keeps in step with the primary's. M0149-0038.
	Temporary bool `json:"-"`
	Failover  bool `json:"-"`
	Synced    bool `json:"-"`

	// InactiveSince is ReplicationSlot.inactive_since: when the slot was last
	// released, zero (NULL) while a backend holds it. Like PG it is not
	// saved: a slot loaded at startup gets its load time
	// (RestoreSlotFromDisk). M0149-0078d.
	InactiveSince time.Time `json:"-"`
}

// Active reports whether a backend holds the slot.
func (s *Slot) Active() bool { return s.ActivePID != 0 }

// SlotInUseError is ReplicationSlotAcquire's refusal of a slot another
// backend holds. It matches ErrSlotInUse. M0149-0082b.
type SlotInUseError struct {
	Name string
	PID  int32
}

func (e *SlotInUseError) Error() string {
	return fmt.Sprintf("replication slot \"%s\" is active for PID %d", e.Name, e.PID)
}

func (e *SlotInUseError) Is(target error) bool { return target == ErrSlotInUse }

// SlotInvalidatedError is ReplicationSlotAcquire's error_if_invalid error
// (slot.c): the slot exists and is free, but it has been invalidated, so it
// can no longer be used to stream or decode. It matches ErrSlotInvalidated.
// M0149-0078o.
type SlotInvalidatedError struct {
	Name string
	// Cause is the invalidation cause's name (GetSlotInvalidationCauseName);
	// goopg invalidates only for removed WAL, so it is "wal_removed".
	Cause string
}

func (e *SlotInvalidatedError) Error() string {
	return fmt.Sprintf("can no longer access replication slot \"%s\"", e.Name)
}

// Detail is the error's DETAIL line.
func (e *SlotInvalidatedError) Detail() string {
	return fmt.Sprintf("This replication slot has been invalidated due to \"%s\".", e.Cause)
}

func (e *SlotInvalidatedError) Is(target error) bool { return target == ErrSlotInvalidated }

// slotInvalidationCause is GetSlotInvalidationCauseName for
// RS_INVAL_WAL_REMOVED, and SlotInvalidationCauseIdle for
// RS_INVAL_IDLE_TIMEOUT.
const (
	slotInvalidationCause     = "wal_removed"
	SlotInvalidationCauseIdle = "idle_timeout"
	// SlotInvalidationCauseHorizon is RS_INVAL_HORIZON's name. M0149-0039.
	SlotInvalidationCauseHorizon = "rows_removed"
	// SlotInvalidationCauseWalLevel is RS_INVAL_WAL_LEVEL's name. M0149-0039.
	SlotInvalidationCauseWalLevel = "wal_level_insufficient"
)

// causeOf is the slot's invalidation cause name (wal_removed for a slot
// invalidated before causes were recorded).
func causeOf(slot *Slot) string {
	if slot.InvalidationCause != "" {
		return slot.InvalidationCause
	}
	return slotInvalidationCause
}

// Slots is the process-wide registry. v0 keeps slots in a Go map
// guarded by a single RWMutex — the cardinality is small (default
// `max_replication_slots = 10`).
type Slots struct {
	dir string
	mu  sync.RWMutex
	m   map[string]*Slot

	// shutdownLSN is where the shutdown checkpoint record starts, once
	// there is one (LimitSavedLSNs).
	shutdownLSN uint64

	// keep holds the settings in force that decide how much WAL is kept.
	keep atomic.Pointer[KeepSettings]
	// oldestSafeXid is GetOldestSafeDecodingTransactionId
	// (SetOldestSafeXidSource): where a logical slot's catalog_xmin moves
	// once decoding has confirmed everything (M0149-0036).
	oldestSafeXid atomic.Pointer[func() uint64]
}

// SetKeepSettings records max_wal_size, wal_keep_size and
// max_slot_wal_keep_size as they are now, at startup and on every reload.
// pg_replication_slots and the WAL retention read them. M0149-0078a/b.
func (s *Slots) SetKeepSettings(set KeepSettings) { s.keep.Store(&set) }

// KeepSettings returns what SetKeepSettings recorded last, or PG's defaults.
func (s *Slots) KeepSettings() KeepSettings {
	if p := s.keep.Load(); p != nil {
		return *p
	}
	return DefaultKeepSettings
}

var (
	ErrSlotExists       = errors.New("replication slot already exists")
	ErrSlotNotFound     = errors.New("replication slot does not exist")
	ErrSlotInUse        = errors.New("replication slot is active")
	ErrSlotInvalidated  = errors.New("replication slot has been invalidated") // SlotInvalidatedError, M0149-0078o
	ErrSlotInvalidName  = errors.New("invalid replication slot name")
	ErrSlotMaxExceeded  = errors.New("max_replication_slots exceeded")
	ErrSlotKindMismatch = errors.New("replication slot kind mismatch")
)

// slotExistsError is ReplicationSlotCreate's duplicate-name error, which
// names the slot (`replication slot "%s" already exists`); it matches
// ErrSlotExists under errors.Is. M0149-0069a1.
func slotExistsError(name string) error {
	return &namedSlotError{msg: fmt.Sprintf("replication slot \"%s\" already exists", name), base: ErrSlotExists}
}

type namedSlotError struct {
	msg  string
	base error
}

func (e *namedSlotError) Error() string { return e.msg }
func (e *namedSlotError) Unwrap() error { return e.base }

// OpenSlots constructs a Slots registry rooted at `<DataDir>/pg_replslot/`.
// On startup it walks the directory and rehydrates every slot whose
// `state` file deserialises cleanly. Missing directories are created
// at mode 0700 (matches upstream's `pg_replslot/` permissions).
func OpenSlots(dataDir string) (*Slots, error) {
	root := filepath.Join(dataDir, "pg_replslot")
	if err := os.MkdirAll(root, fileperm.Dir()); err != nil {
		return nil, fmt.Errorf("slots: mkdir %s: %w", root, err)
	}
	s := &Slots{dir: root, m: make(map[string]*Slot)}
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, fmt.Errorf("slots: readdir %s: %w", root, err)
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		slot, err := readSlotFile(filepath.Join(root, e.Name()))
		if err != nil {
			// Surface load errors instead of silently dropping the
			// slot — a corrupted slot file means WAL retention may
			// have lost the standby's anchor, and the operator
			// must decide how to recover.
			return nil, fmt.Errorf("slots: load %q: %w", e.Name(), err)
		}
		// RestoreSlotFromDisk: a slot that is not RS_PERSISTENT does not
		// survive a restart — its directory is removed. M0149-0038.
		if slot.Temporary {
			if err := os.RemoveAll(filepath.Join(root, e.Name())); err != nil {
				return nil, fmt.Errorf("slots: remove non-persistent slot %q: %w", e.Name(), err)
			}
			continue
		}
		// RestoreSlotFromDisk stamps each slot when it loads it (its now
		// is local to the call, so every slot gets its own time).
		slot.InactiveSince = slotsNow()
		s.m[slot.Name] = slot
	}
	return s, nil
}

// SlotStartupError is one of RestoreSlotFromDisk's startup FATALs: a slot
// left on disk that the server's configuration cannot honour.
type SlotStartupError struct {
	Msg  string
	Hint string
}

func (e *SlotStartupError) Error() string { return e.Msg }

// CheckStartupRequirements is the per-slot configuration check
// RestoreSlotFromDisk (slot.c) makes while loading pg_replslot: a logical
// slot needs wal_level logical and, in standby mode, hot_standby on (else a primary that lowers wal_level could leave the standby's logical slots valid
// after promotion). The first offending slot, in name order, is reported.
// M0149-0039.
func (s *Slots) CheckStartupRequirements(walLevel string, standbyMode, hotStandby bool) error {
	s.mu.Lock()
	names := make([]string, 0, len(s.m))
	for n := range s.m {
		names = append(names, n)
	}
	s.mu.Unlock()
	sort.Strings(names)
	for _, n := range names {
		s.mu.Lock()
		kind := s.m[n].Kind
		s.mu.Unlock()
		if kind == SlotLogical {
			// The WAL written without logical information lacks what the slot
			// needs: resumed later, it would leave out changes.
			if !strings.EqualFold(walLevel, "logical") {
				return &SlotStartupError{
					Msg:  fmt.Sprintf(`logical replication slot "%s" exists, but "wal_level" < "logical"`, n),
					Hint: `Change "wal_level" to be "logical" or higher.`,
				}
			}
			if standbyMode && !hotStandby {
				return &SlotStartupError{
					Msg:  fmt.Sprintf(`logical replication slot "%s" exists on the standby, but "hot_standby" = "off"`, n),
					Hint: `Change "hot_standby" to be "on".`,
				}
			}
		}
		// PG's physical-slot check (wal_level < replica) is deferred too:
		// goopg's walsender keeps pg_basebackup's TEMPORARY slot as a
		// persistent one (M0149-0138), so the check would refuse the restart
		// to wal_level minimal that 024 makes after a base backup.
	}
	return nil
}

// Create persists a new physical slot (CreateLogical makes logical ones,
// which need a plugin and a database). Returns ErrSlotExists if a slot with
// that name already exists. The new slot starts with RestartLSN =
// ConfirmedFlushLSN = startLSN. Callers pass the current write position to
// reserve WAL from there on, or 0 (InvalidXLogRecPtr) to reserve none: such a
// slot holds back no WAL until its first standby reply sets restart_lsn
// (PhysicalConfirmReceivedLocation, walsender.c). M0149-0078a.
func (s *Slots) Create(name string, kind SlotKind, startLSN uint64) (*Slot, error) {
	if !validSlotName(name) {
		return nil, ErrSlotInvalidName
	}
	if kind != SlotPhysical {
		return nil, fmt.Errorf("%w: Create makes physical slots, not %q",
			ErrSlotKindMismatch, kind)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.m[name]; exists {
		return nil, slotExistsError(name)
	}
	slot := &Slot{
		Name:              name,
		Kind:              kind,
		RestartLSN:        startLSN,
		ConfirmedFlushLSN: startLSN,
		// ReplicationSlotCreate leaves the new slot acquired by its creator;
		// the release at the end of the command stamps it.
		InactiveSince: slotsNow(),
	}
	if err := s.writeSlotLocked(slot); err != nil {
		return nil, err
	}
	s.m[name] = slot
	// Return a copy so callers can't mutate the stored entry.
	out := *slot
	return &out, nil
}

// CreateLogical persists a new logical-decoding slot that belongs to the
// database with the given pg_database.oid and is driven by the named output
// plugin. The slot
// participates in WAL retention via `MinRestartLSN` exactly the same
// way a physical slot does. Returns ErrSlotExists if a slot with
// `name` already exists. See
// docs/design/0008-0001-logical-decoding-pipeline.md.
func (s *Slots) CreateLogical(name, plugin string, dbOID uint32, startLSN uint64) (*Slot, error) {
	if !validSlotName(name) {
		return nil, ErrSlotInvalidName
	}
	if plugin == "" {
		return nil, fmt.Errorf("%w: plugin is required for logical slots",
			ErrSlotKindMismatch)
	}
	if dbOID == 0 {
		return nil, fmt.Errorf("%w: database is required for logical slots",
			ErrSlotKindMismatch)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.m[name]; exists {
		return nil, slotExistsError(name)
	}
	slot := &Slot{
		Name:              name,
		Kind:              SlotLogical,
		RestartLSN:        startLSN,
		ConfirmedFlushLSN: startLSN,
		Plugin:            plugin,
		DatabaseOID:       dbOID,
		InactiveSince:     slotsNow(),
	}
	if err := s.writeSlotLocked(slot); err != nil {
		return nil, err
	}
	s.m[name] = slot
	out := *slot
	return &out, nil
}

// CopySlotError is one of copy_replication_slot's refusals (slotfuncs.c),
// with its SQLSTATE. M0149-0039.
type CopySlotError struct {
	Code, Msg, Hint string
}

func (e *CopySlotError) Error() string { return e.Msg }

// Copy is copy_replication_slot (slotfuncs.c) for a persistent copy: dst is
// created with src's kind, restart_lsn, confirmed_flush, xmin and
// catalog_xmin (and, for a logical slot, its database and plugin, or plugin
// when non-empty). The source must exist, be of the requested kind
// (logical), reserve WAL, be valid, and, if logical, have a confirmed flush
// position. M0149-0039.
func (s *Slots) Copy(src, dst string, logical bool, plugin string) (*Slot, error) {
	if !validSlotName(dst) {
		return nil, ErrSlotInvalidName
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	from, ok := s.m[src]
	if !ok {
		return nil, &CopySlotError{Code: "42704", Msg: fmt.Sprintf("replication slot \"%s\" does not exist", src)}
	}
	if isLogical := from.Kind == SlotLogical; isLogical != logical {
		msg := fmt.Sprintf("cannot copy logical replication slot \"%s\" as a physical replication slot", src)
		if !isLogical {
			msg = fmt.Sprintf("cannot copy physical replication slot \"%s\" as a logical replication slot", src)
		}
		return nil, &CopySlotError{Code: "0A000", Msg: msg}
	}
	if from.RestartLSN == 0 {
		return nil, &CopySlotError{Code: "55000", Msg: "cannot copy a replication slot that doesn't reserve WAL"}
	}
	if from.Invalidated {
		return nil, &CopySlotError{Code: "55000", Msg: fmt.Sprintf("cannot copy invalidated replication slot \"%s\"", src)}
	}
	if logical && from.ConfirmedFlushLSN == 0 {
		return nil, &CopySlotError{Code: "0A000",
			Msg:  fmt.Sprintf("cannot copy unfinished logical replication slot \"%s\"", src),
			Hint: "Retry when the source replication slot's confirmed_flush_lsn is valid."}
	}
	if _, exists := s.m[dst]; exists {
		return nil, slotExistsError(dst)
	}
	slot := &Slot{
		Name:              dst,
		Kind:              from.Kind,
		RestartLSN:        from.RestartLSN,
		ConfirmedFlushLSN: from.ConfirmedFlushLSN,
		Xmin:              from.Xmin,
		CatalogXmin:       from.CatalogXmin,
		Plugin:            from.Plugin,
		DatabaseOID:       from.DatabaseOID,
		InactiveSince:     slotsNow(),
	}
	if logical && plugin != "" {
		slot.Plugin = plugin
	}
	if err := s.writeSlotLocked(slot); err != nil {
		return nil, err
	}
	s.m[dst] = slot
	out := *slot
	return &out, nil
}

// ResolveLegacyDatabases rewrites the state files an older goopg wrote for
// logical slots, which held the database's name and no OID, in PG's format.
// lookup returns a database's pg_database.oid. It must run before anything
// else saves a slot, because a saved file has no name. A slot whose database
// is gone keeps OID 0. It returns the names of those slots. M0149-0125.
func (s *Slots) ResolveLegacyDatabases(lookup func(name string) (uint32, bool)) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var unresolved []string
	for _, slot := range s.m {
		if slot.Kind != SlotLogical || slot.DatabaseOID != 0 {
			slot.LegacyDatabase = ""
			continue
		}
		oid, ok := uint32(0), false
		if slot.LegacyDatabase != "" {
			oid, ok = lookup(slot.LegacyDatabase)
		}
		if !ok || oid == 0 {
			unresolved = append(unresolved, slot.Name)
			continue
		}
		slot.DatabaseOID = oid
		if err := s.writeSlotLocked(slot); err != nil {
			slot.DatabaseOID = 0
			return unresolved, err
		}
		slot.LegacyDatabase = ""
	}
	sort.Strings(unresolved)
	return unresolved, nil
}

// Drop removes a slot. Returns ErrSlotNotFound if it does not exist
// and a SlotInUseError if a backend currently holds it.
func (s *Slots) Drop(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	slot, ok := s.m[name]
	if !ok {
		return ErrSlotNotFound
	}
	if slot.Active() {
		return &SlotInUseError{Name: name, PID: slot.ActivePID}
	}
	if err := os.RemoveAll(filepath.Join(s.dir, name)); err != nil {
		return fmt.Errorf("slots: remove %q: %w", name, err)
	}
	delete(s.m, name)
	return nil
}

// Get returns a copy of the named slot or ErrSlotNotFound.
func (s *Slots) Get(name string) (Slot, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	slot, ok := s.m[name]
	if !ok {
		return Slot{}, ErrSlotNotFound
	}
	return *slot, nil
}

// List returns all slots in deterministic name order, copies of the
// stored values.
func (s *Slots) List() []Slot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	names := make([]string, 0, len(s.m))
	for name := range s.m {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]Slot, 0, len(names))
	for _, n := range names {
		out = append(out, *s.m[n])
	}
	return out
}

// SetOldestSafeXidSource installs GetOldestSafeDecodingTransactionId for
// catalog_xmin advancement.
func (s *Slots) SetOldestSafeXidSource(fn func() uint64) { s.oldestSafeXid.Store(&fn) }

// advanceCatalogXminLocked is LogicalIncreaseXminForSlot at a point with no
// transaction in flight: when the slot's restart_lsn has caught up with its
// confirmed_flush, no decoding restart needs older catalog rows, so
// catalog_xmin moves to the oldest xid still running. Without it a logical
// slot would pin the (goopg-global) vacuum horizon at its creation xid
// forever. Reports whether the value moved.
func (s *Slots) advanceCatalogXminLocked(slot *Slot) bool {
	if slot.Kind != SlotLogical || slot.CatalogXmin == 0 || slot.RestartLSN < slot.ConfirmedFlushLSN {
		return false
	}
	fn := s.oldestSafeXid.Load()
	if fn == nil {
		return false
	}
	if x := (*fn)(); x > slot.CatalogXmin {
		slot.CatalogXmin = x
		return true
	}
	return false
}

// AdvanceConfirmedFlushLSN updates the slot's ConfirmedFlushLSN to
// max(current, lsn). Callers (walsender on each standby status
// update) drive this. RestartLSN is also advanced to the same value
// for now; a fancier policy that lags RestartLSN behind by a
// configured retention would slot in here once max_slot_wal_keep_size
// enforcement lands.
func (s *Slots) AdvanceConfirmedFlushLSN(name string, lsn uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	slot, ok := s.m[name]
	if !ok {
		return ErrSlotNotFound
	}
	changed := false
	if lsn > slot.ConfirmedFlushLSN {
		slot.ConfirmedFlushLSN = lsn
		changed = true
	}
	if lsn > slot.RestartLSN {
		slot.RestartLSN = lsn
		changed = true
	}
	if s.advanceCatalogXminLocked(slot) {
		changed = true
	}
	if !changed {
		return nil
	}
	return s.writeSlotLocked(slot)
}

// SetTwoPhase sets a logical slot's two_phase flag; turning it on records
// at as two_phase_at (CreateDecodingContext enabling two_phase on a slot
// created without it; ALTER_REPLICATION_SLOT (TWO_PHASE)). Turning it off
// clears two_phase_at. M0149-0068a.
func (s *Slots) SetTwoPhase(name string, on bool, at uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	slot, ok := s.m[name]
	if !ok {
		return ErrSlotNotFound
	}
	if slot.TwoPhase == on && (!on || slot.TwoPhaseAt != 0) {
		return nil
	}
	slot.TwoPhase = on
	if on {
		slot.TwoPhaseAt = at
	} else {
		slot.TwoPhaseAt = 0
	}
	return s.writeSlotLocked(slot)
}

// AdvanceLogicalFeedback is LogicalConfirmReceivedLocation: the
// subscriber's flushed position becomes confirmed_flush_lsn, and
// restart_lsn follows it only as far as restartCap — the point a decoding
// restart must begin at to see every transaction not yet committed (PG's
// candidate_restart_lsn from running transactions). restartCap 0 means
// unknown: restart_lsn does not move. Neither value moves backwards.
// M0149-0057c.
func (s *Slots) AdvanceLogicalFeedback(name string, flush, restartCap uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	slot, ok := s.m[name]
	if !ok {
		return ErrSlotNotFound
	}
	changed := false
	if flush > slot.ConfirmedFlushLSN {
		slot.ConfirmedFlushLSN = flush
		// LogicalConfirmReceivedLocation: a confirmation alone changes
		// memory and marks the slot dirty; the slot is saved now only
		// when restart_lsn or catalog_xmin moves, else at the next
		// checkpoint. Saving (with an fsync) on each of a subscriber's
		// replies held a PG subscriber's catch-up back by tens of seconds
		// (AI-20270102-000001-005).
		slot.dirty = true
	}
	restart := flush
	if restartCap < restart {
		restart = restartCap
	}
	if restart > slot.RestartLSN {
		slot.RestartLSN = restart
		changed = true
	}
	if s.advanceCatalogXminLocked(slot) {
		changed = true
	}
	if !changed {
		return nil
	}
	return s.writeSlotLocked(slot)
}

// SaveDirty is CheckPointReplicationSlots: every slot whose in-memory state
// has changed since it was last saved is written out. Each checkpoint calls
// it; the shutdown checkpoint after LimitSavedLSNs, so no saved position
// passes its record. M0149-0083b item 1.
func (s *Slots) SaveDirty() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var firstErr error
	for _, slot := range s.m {
		if !slot.dirty {
			continue
		}
		if err := s.writeSlotLocked(slot); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// ErrSlotNotReserved is pg_replication_slot_advance's "cannot be advanced":
// the slot never reserved WAL or has been invalidated.
var ErrSlotNotReserved = errors.New("replication slot cannot be advanced")

// SlotAdvanceBelowMinimumError is pg_replication_slot_advance's refusal to
// move a slot backward ("cannot advance replication slot to X, minimum is Y").
type SlotAdvanceBelowMinimumError struct {
	Target, Minimum uint64
}

func (e *SlotAdvanceBelowMinimumError) Error() string {
	return fmt.Sprintf("cannot advance replication slot to %X/%X, minimum is %X/%X",
		uint32(e.Target>>32), uint32(e.Target), uint32(e.Minimum>>32), uint32(e.Minimum))
}

// AdvancePhysical is pg_physical_replication_slot_advance under
// pg_replication_slot_advance's checks (slotfuncs.c): the slot must exist,
// be physical, not be held by a walsender (ReplicationSlotAcquire), and have
// reserved WAL; moveto below restart_lsn is an error; otherwise restart_lsn
// moves forward to moveto (staying put when it is already there). Returns
// the slot's restart_lsn afterwards — the function's end_lsn. The new
// position is persisted at once (PG marks the slot dirty and the next
// checkpoint writes it; a clean shutdown always does). M0149-0077j.
func (s *Slots) AdvancePhysical(name string, moveto uint64) (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	slot, ok := s.m[name]
	if !ok {
		return 0, ErrSlotNotFound
	}
	if slot.Kind != SlotPhysical {
		return 0, ErrSlotKindMismatch
	}
	if slot.Active() {
		return 0, &SlotInUseError{Name: name, PID: slot.ActivePID}
	}
	// pg_replication_slot_advance holds the slot for the call and releases
	// it at the end, on success or error, which stamps inactive_since.
	slot.InactiveSince = slotsNow()
	// pg_replication_slot_advance acquires the slot with error_if_invalid
	// before it looks at restart_lsn (slotfuncs.c), so an invalidated slot
	// is "can no longer access", not "cannot be advanced".
	if slot.Invalidated {
		return 0, &SlotInvalidatedError{Name: name, Cause: causeOf(slot)}
	}
	if slot.RestartLSN == 0 {
		return 0, ErrSlotNotReserved
	}
	if moveto < slot.RestartLSN {
		return 0, &SlotAdvanceBelowMinimumError{Target: moveto, Minimum: slot.RestartLSN}
	}
	if moveto == slot.RestartLSN {
		return moveto, nil
	}
	slot.RestartLSN = moveto
	if err := s.writeSlotLocked(slot); err != nil {
		return 0, err
	}
	return moveto, nil
}

// Acquire is ReplicationSlotAcquire with nowait: it records pid, the calling
// backend's pid, as the slot's holder. It returns ErrSlotNotFound for an
// unknown slot and a SlotInUseError naming the holder when the slot is taken.
// Every successful Acquire needs one Release. M0149-0082b.
func (s *Slots) Acquire(name string, pid int32) error {
	if pid <= 0 {
		// 0 means "not held", so such a holder would not protect the slot.
		return fmt.Errorf("slots: invalid pid %d acquiring %q", pid, name)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	slot, ok := s.m[name]
	if !ok {
		return ErrSlotNotFound
	}
	if slot.Active() {
		return &SlotInUseError{Name: name, PID: slot.ActivePID}
	}
	// error_if_invalid: every caller that acquires a slot to use it
	// (START_REPLICATION, the SQL decoding functions) refuses an invalidated
	// one. PG raises the error after taking the slot and frees it again on
	// the error path, so the net effect is a slot that stays free.
	if slot.Invalidated {
		// The release on the error path stamps inactive_since.
		slot.InactiveSince = slotsNow()
		return &SlotInvalidatedError{Name: name, Cause: causeOf(slot)}
	}
	slot.ActivePID = pid
	slot.InactiveSince = time.Time{}
	return nil
}

// Release is ReplicationSlotRelease: it frees the slot if pid holds it, and
// does nothing otherwise.
func (s *Slots) Release(name string, pid int32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if slot, ok := s.m[name]; ok && slot.ActivePID == pid {
		slot.ActivePID = 0
		slot.InactiveSince = slotsNow()
	}
}

// slotsNow is GetCurrentTimestamp for inactive_since; PG's timestamps have
// microsecond resolution. A variable so tests can pin it.
var slotsNow = func() time.Time { return time.Now().Truncate(time.Microsecond) }

// MinRestartLSN returns the smallest RestartLSN across all slots that
// are still usable for WAL retention. Invalidated slots are skipped:
// the operator already accepted the lag-based eviction, so their
// stale RestartLSN must not pin WAL anymore. Slots that have not reserved
// WAL (RestartLSN 0) are skipped too, as in ReplicationSlotsComputeRequiredLSN
// (slot.c): counting one would return 0 and so release the WAL every other
// slot needs. M0149-0078a. Returns 0 when no slot holds back WAL — the WAL
// retention path then degenerates to "checkpoint horizon only".
func (s *Slots) MinRestartLSN() uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var min uint64
	for _, slot := range s.m {
		if slot.Invalidated || slot.RestartLSN == 0 {
			continue
		}
		if min == 0 || slot.RestartLSN < min {
			min = slot.RestartLSN
		}
	}
	return min
}

// MinCatalogXmin returns the smallest non-zero catalog_xmin pinned by
// any non-invalidated slot, or 0 when no slot currently pins a catalog
// horizon. A logical slot's catalog_xmin is the oldest transaction whose
// catalog row versions its decoder may still need to reconstruct a
// historic snapshot; the vacuum / opportunistic-prune horizon must not
// advance past it or catalog tuples could be reclaimed out from under an
// in-flight decode. Physical slots and freshly created logical slots have
// CatalogXmin==0 and are skipped, so they never pin the catalog horizon.
// Mirrors the catalog_xmin aggregation in upstream
// ReplicationSlotsComputeRequiredXmin (postgres/src/backend/replication/slot.c).
func (s *Slots) MinCatalogXmin() uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var min uint64
	for _, slot := range s.m {
		if slot.Invalidated || slot.CatalogXmin == 0 {
			continue
		}
		if min == 0 || slot.CatalogXmin < min {
			min = slot.CatalogXmin
		}
	}
	return min
}

// MinXmin returns the oldest data xmin any valid slot holds (0 = none):
// PG's ReplicationSlotsComputeRequiredXmin over effective_xmin, which
// ProcArraySetReplicationSlotXmin folds into every xid horizon.
func (s *Slots) MinXmin() uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var min uint64
	for _, slot := range s.m {
		if slot.Invalidated || slot.Xmin == 0 {
			continue
		}
		if min == 0 || slot.Xmin < min {
			min = slot.Xmin
		}
	}
	return min
}

// SetPhysicalXmins applies a standby's hot_standby_feedback to the physical
// slot it streams from: PhysicalReplicationSlotNewXmin replaces both
// data.xmin and data.catalog_xmin with the reported values (0 clears them,
// which is what a standby sends after hot_standby_feedback is turned off).
// Unlike the logical catalog_xmin, the values may move backward — the
// standby reports its current horizon. The state file is rewritten only
// when a value changes. Returns ErrSlotNotFound for an unknown slot.
func (s *Slots) SetPhysicalXmins(name string, xmin, catalogXmin uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	slot, ok := s.m[name]
	if !ok {
		return ErrSlotNotFound
	}
	if slot.Kind != SlotPhysical {
		return ErrSlotKindMismatch
	}
	if slot.Xmin == xmin && slot.CatalogXmin == catalogXmin {
		return nil
	}
	slot.Xmin = xmin
	slot.CatalogXmin = catalogXmin
	return s.writeSlotLocked(slot)
}

// AdvanceCatalogXmin pins (or advances) the named slot's catalog_xmin to
// xid and durably persists it. The value only moves forward — a smaller or
// equal xid is ignored — mirroring upstream's monotonic
// LogicalIncreaseXminForSlot (catalog_xmin is reserved at slot creation and
// then advanced as decoding confirms it no longer needs older catalog tuple
// versions; it never moves backward). xid==0 is a no-op. Returns
// ErrSlotNotFound for an unknown slot. Persisting the value means the horizon
// survives a restart, so catalog tuples a not-yet-reconnected logical decoder
// still needs are not pruned in the gap. Used by the logical-decoding pipeline
// to feed MinCatalogXmin, which the vacuum/prune horizon consults via
// mvcc.Manager.SetCatalogXminSource.
func (s *Slots) AdvanceCatalogXmin(name string, xid uint64) error {
	if xid == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	slot, ok := s.m[name]
	if !ok {
		return ErrSlotNotFound
	}
	if xid <= slot.CatalogXmin {
		return nil
	}
	slot.CatalogXmin = xid
	return s.writeSlotLocked(slot)
}

// InvalidateWALRemoved is InvalidateObsoleteReplicationSlots with
// RS_INVAL_WAL_REMOVED (slot.c): every valid slot whose restart_lsn is before
// oldestLSN, the first byte of the oldest segment the checkpoint keeps, is
// invalidated, and its restart_lsn becomes InvalidXLogRecPtr
// (InvalidatePossiblyObsoleteSlot). A slot that reserves no WAL is left alone.
// It returns the slots it invalidated, with the restart_lsn each had, for the
// caller's log (ReportSlotInvalidation). M0149-0078b, M0149-0078h.
//
// Not ported (M0149-0078l): PG also terminates a walsender that holds the
// slot.
func (s *Slots) InvalidateWALRemoved(oldestLSN uint64) ([]InvalidatedSlot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var invalidated []InvalidatedSlot
	for _, slot := range s.m {
		if slot.Invalidated || slot.RestartLSN == 0 || slot.RestartLSN >= oldestLSN {
			continue
		}
		restart := slot.RestartLSN
		slot.Invalidated, slot.RestartLSN, slot.InvalidationCause = true, 0, slotInvalidationCause
		if err := s.writeSlotLocked(slot); err != nil {
			// Roll back the in-memory flip so a transient I/O failure
			// does not strand the slot "logically invalidated, durably
			// alive".
			slot.Invalidated, slot.RestartLSN, slot.InvalidationCause = false, restart, ""
			return invalidated, err
		}
		invalidated = append(invalidated, InvalidatedSlot{Name: slot.Name, RestartLSN: restart})
	}
	sort.Slice(invalidated, func(i, j int) bool { return invalidated[i].Name < invalidated[j].Name })
	return invalidated, nil
}

// InvalidateIdle is InvalidateObsoleteReplicationSlots with
// RS_INVAL_IDLE_TIMEOUT (slot.c CanInvalidateIdleSlot /
// DetermineSlotInvalidationCause): a valid slot that reserves WAL, is not in
// use, and has been inactive longer than timeoutSec seconds is invalidated;
// its restart_lsn is kept (only RS_INVAL_WAL_REMOVED clears it). force is
// the "slot-timeout-inval" injection point: every eligible slot counts as
// idle since the beginning of time. timeoutSec 0 disables the check, as
// idle_replication_slot_timeout = 0 does. M0149-0037.
func (s *Slots) InvalidateIdle(timeoutSec int64, force bool, now time.Time) ([]InvalidatedSlot, error) {
	if timeoutSec <= 0 {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var invalidated []InvalidatedSlot
	for _, slot := range s.m {
		if slot.Invalidated || slot.RestartLSN == 0 || slot.ActivePID != 0 || slot.InactiveSince.IsZero() {
			continue
		}
		idle := now.Sub(slot.InactiveSince)
		if force {
			idle = now.Sub(time.Unix(946684800, 0)) // since the PG epoch, as inactive_since = 0
		} else if idle < time.Duration(timeoutSec)*time.Second {
			continue
		}
		slot.Invalidated, slot.InvalidationCause = true, SlotInvalidationCauseIdle
		if err := s.writeSlotLocked(slot); err != nil {
			slot.Invalidated, slot.InvalidationCause = false, ""
			return invalidated, err
		}
		invalidated = append(invalidated, InvalidatedSlot{Name: slot.Name, RestartLSN: slot.RestartLSN, IdleSeconds: int64(idle / time.Second)})
	}
	sort.Slice(invalidated, func(i, j int) bool { return invalidated[i].Name < invalidated[j].Name })
	return invalidated, nil
}

// HorizonConflicts is DetermineSlotInvalidationCause's RS_INVAL_HORIZON test
// for every slot: the valid logical slots of database dbOid (0 = a shared
// relation, which conflicts with every database) whose xmin or catalog_xmin
// precedes or equals horizon. It returns copies; the caller terminates an
// active slot's process before InvalidateHorizon marks it. M0149-0039.
func (s *Slots) HorizonConflicts(dbOid, horizon uint32) []Slot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []Slot
	for _, slot := range s.m {
		if slot.Invalidated || slot.Kind != SlotLogical || (dbOid != 0 && slot.DatabaseOID != dbOid) {
			continue
		}
		if (slot.Xmin != 0 && xidPrecedesOrEquals(uint32(slot.Xmin), horizon)) ||
			(slot.CatalogXmin != 0 && xidPrecedesOrEquals(uint32(slot.CatalogXmin), horizon)) {
			out = append(out, *slot)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// InvalidateHorizon marks an inactive slot invalidated by RS_INVAL_HORIZON
// and saves it (InvalidatePossiblyObsoleteSlot's active_pid == 0 arm). It
// reports false when the slot is gone, already invalid, or in use again.
// M0149-0039.
func (s *Slots) InvalidateHorizon(name string) (bool, error) {
	return s.InvalidateLogical(name, SlotInvalidationCauseHorizon)
}

// LogicalConflicts is DetermineSlotInvalidationCause's RS_INVAL_WAL_LEVEL
// test: every valid logical slot. M0149-0039.
func (s *Slots) LogicalConflicts() []Slot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []Slot
	for _, slot := range s.m {
		if !slot.Invalidated && slot.Kind == SlotLogical {
			out = append(out, *slot)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// InvalidateLogical marks an inactive slot invalidated with cause (a
// GetSlotInvalidationCauseName) and saves it; false when the slot is gone,
// already invalid, or in use again. M0149-0039.
func (s *Slots) InvalidateLogical(name, cause string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	slot, ok := s.m[name]
	if !ok || slot.Invalidated || slot.ActivePID != 0 {
		return false, nil
	}
	slot.Invalidated, slot.InvalidationCause = true, cause
	if err := s.writeSlotLocked(slot); err != nil {
		slot.Invalidated, slot.InvalidationCause = false, ""
		return false, err
	}
	return true, nil
}

// xidPrecedesOrEquals is TransactionIdPrecedesOrEquals: modulo-2^32
// comparison for normal xids.
func xidPrecedesOrEquals(a, b uint32) bool {
	if a < 3 || b < 3 {
		return a <= b
	}
	return int32(a-b) <= 0
}

// InvalidatedSlot is a slot that InvalidateWALRemoved has just invalidated,
// with the restart_lsn it had: ReportSlotInvalidation (slot.c) reports it.
type InvalidatedSlot struct {
	Name       string
	RestartLSN uint64
	// IdleSeconds is the slot's idle time, for an idle_timeout invalidation.
	IdleSeconds int64
}

// validSlotName mirrors upstream's check in
// postgres/src/backend/replication/slot.c (ReplicationSlotValidateName):
// non-empty, ≤63 bytes, only [a-z0-9_].
func validSlotName(name string) bool {
	if name == "" || len(name) > 63 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		ok := (c >= 'a' && c <= 'z') ||
			(c >= '0' && c <= '9') ||
			c == '_'
		if !ok {
			return false
		}
	}
	return true
}

// LimitSavedLSNs is called by the shutdown checkpoint with the position its
// record will start at, before the record is written: from then on, a
// logical slot is saved with no position past it. Walsenders stay connected
// to send the checkpoint record, and a subscriber that confirms it would
// otherwise move the saved confirmed_flush_lsn past the latest checkpoint.
//
// PG gets there another way: CheckPointReplicationSlots saves the slots
// before the record is written, and a later confirmation stays in memory
// (LogicalConfirmReceivedLocation). goopg still saves each confirmation up
// to the limit. Before M0149-0056d its subscribers kept no durable origin
// progress, so a lost confirmation could make one apply a transaction twice;
// they now start from their origin's remote_lsn, which unblocks the port of
// PG's lazy saves (M0149-0083b ledger item 1). Nothing decodable can follow
// the limit, so this loses no confirmed transaction. M0149-0083b.
func (s *Slots) LimitSavedLSNs(lsn uint64) {
	s.mu.Lock()
	s.shutdownLSN = lsn
	s.mu.Unlock()
}

// writeSlotLocked persists slot to <dir>/<slot.Name>/state via a
// tempfile + rename. Caller must hold s.mu.
func (s *Slots) writeSlotLocked(slot *Slot) error {
	slotDir := filepath.Join(s.dir, slot.Name)
	if err := os.MkdirAll(slotDir, fileperm.Dir()); err != nil {
		return fmt.Errorf("slots: mkdir %s: %w", slotDir, err)
	}
	saved := *slot
	if s.shutdownLSN != 0 && slot.Kind == SlotLogical {
		saved.ConfirmedFlushLSN = min(saved.ConfirmedFlushLSN, s.shutdownLSN)
		saved.RestartLSN = min(saved.RestartLSN, s.shutdownLSN)
	}
	data := marshalSlotBinary(&saved)
	tmp, err := os.CreateTemp(slotDir, "state.tmp-*")
	if err != nil {
		return fmt.Errorf("slots: tempfile: %w", err)
	}
	tmpName := tmp.Name()
	// CreateTemp makes the file 0600; give it pg_file_create_mode.
	if err := tmp.Chmod(fileperm.File()); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return fmt.Errorf("slots: tempfile: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return fmt.Errorf("slots: write %q: %w", slot.Name, err)
	}
	if err := file.Sync(tmp); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return fmt.Errorf("slots: sync %q: %w", slot.Name, err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("slots: close %q: %w", slot.Name, err)
	}
	finalName := filepath.Join(slotDir, "state")
	if err := os.Rename(tmpName, finalName); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("slots: rename %q: %w", slot.Name, err)
	}
	// Fsync state file and slot directory to make the rename durable,
	// mirroring upstream's SaveSlotToPath fsync sequence.
	if f, err := os.Open(finalName); err == nil {
		_ = file.Sync(f)
		_ = f.Close()
	}
	if d, err := os.Open(slotDir); err == nil {
		_ = file.Sync(d)
		_ = d.Close()
	}
	slot.dirty = false
	return nil
}

func readSlotFile(slotDir string) (*Slot, error) {
	statePath := filepath.Join(slotDir, "state")
	body, err := os.ReadFile(statePath)
	if err != nil {
		return nil, err
	}
	// Binary format: first byte is 0xA1 (low byte of slotMagic 0x01051CA1,
	// little-endian). JSON files start with '{' (0x7B).
	if len(body) >= slotOnDiskSize && body[0] != '{' {
		slot, err := unmarshalSlotBinary(body, filepath.Base(slotDir))
		if err != nil {
			return nil, fmt.Errorf("decode binary: %w", err)
		}
		return slot, nil
	}
	// JSON fallback for files written by older goopg versions.
	body = []byte(strings.TrimSpace(string(body)))
	var slot Slot
	if err := json.Unmarshal(body, &slot); err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}
	if slot.Name == "" {
		slot.Name = filepath.Base(slotDir)
	}
	if slot.Kind == "" {
		slot.Kind = SlotPhysical
	}
	return &slot, nil
}

// PhysicalSlotReserveLSN is the restart_lsn ReplicationSlotReserveWal
// (slot.c) gives a physical slot that reserves WAL: the redo pointer of the
// last checkpoint (GetRedoRecPtr), where a base backup taken now starts
// replay — not the end of WAL, so pg_replication_slot_advance to
// pg_current_wal_lsn() right after creation succeeds. redo1 is the
// checkpointer's 1-based redo LSN (0 = no checkpoint yet), and the result
// is a PG byte LSN; without a checkpoint it falls back to the end of WAL,
// writtenLSN. An empty WAL (no position at all, only in unit fixtures; a
// server always has its initdb checkpoint) reserves LSN 1, since 0 is
// InvalidXLogRecPtr and would read as "not reserved". M0149-0079b.
func PhysicalSlotReserveLSN(redo1, writtenLSN uint64) uint64 {
	if redo1 > 1 && redo1-1 <= writtenLSN {
		return redo1 - 1
	}
	if writtenLSN == 0 {
		return 1
	}
	return writtenLSN
}

