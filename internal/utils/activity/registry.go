// Package-level ActivityRegistry — per-backend 64B slot array.
// M0107-0005: replaces Registry's single RWMutex hot path with
// per-slot atomic stores.  WaitEventStart / WaitEventEnd become
// O(1) atomic uint32 stores with no global mutex.
package activity

import (
	"context"
	"fmt"
	"runtime/pprof"
	"slices"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/goopg/goopg/internal/port/gls"
	"github.com/goopg/goopg/internal/port/runtimeshim"
)

// BackgroundWorkerSlots is the number of extra slots reserved beyond the
// regular-backend range for system background workers (WAL writer, etc.).
const BackgroundWorkerSlots = 16

// LogicalWorkerSlots is the number of slots for logical replication workers,
// which come after those of the system background workers.
const LogicalWorkerSlots = 256

// Background worker slot indices (relative to bgBase).
const (
	WalWriterIdx    = 0
	CheckpointerIdx = 1
	AutovacuumIdx   = 2
	BgwriterIdx     = 3
	// WalSummarizerIdx is the WAL summarizer's slot, held while it runs
	// (summarize_wal on). M0122-0009.
	WalSummarizerIdx = 4
	// ArchiverIdx is the WAL archiver's slot, held while archiving is
	// allowed (archive_mode = on outside recovery, or always). M0149-0027.
	ArchiverIdx = 5
	// WalReceiverIdx is the standby's walreceiver, held while it streams.
	// M0149-0078f.
	WalReceiverIdx = 6
	// StartupIdx is the standby's startup process, held while it replays.
	StartupIdx = 7
	// Indices 8–15 available for future workers.
)

// activitySlot is a 64-byte cache-line-aligned per-backend state block.
// Index in the slots array is the backend's procNum.
//
// Layout (verified by the compile-time assertion below):
//
//	offset  0: waitInfo    (4 B)
//	offset  4: _pad0       (4 B)
//	offset  8: stateChange (8 B)
//	offset 16: cold        (8 B)
//	offset 24: _pad1       (40 B)
//	total:                 64 B
type activitySlot struct {
	waitInfo    atomic.Uint32 // packed (typeCode<<16)|eventCode; 0 = no wait
	_pad0       [4]byte       //nolint:structcheck // explicit alignment padding
	stateChange atomic.Int64  // unix nanos; updated on every WaitEvent* call
	// cold is an atomic pointer (C3-S5 fix): connection proc slots are
	// now RECYCLED on disconnect (mvcc.AcquireConnSlot), so a re-acquire
	// of a just-freed slot races concurrent registry scans
	// (CountByDatName / Snapshot) on this field — plain pointer accesses
	// were only quiet under the old never-reused modulo procNums.
	cold  atomic.Pointer[coldActivity] // set at acquire; nil when slot is free
	_pad1 [40]byte                     //nolint:structcheck // pad to 64 B
}

// Compile-time assertion: activitySlot must be exactly 64 bytes.
var _ [0]struct{} = [unsafe.Sizeof(activitySlot{}) - 64]struct{}{}
var _ [0]struct{} = [64 - unsafe.Sizeof(activitySlot{})]struct{}{}

// coldActivity holds infrequently-updated backend fields.
// Immutable fields (PID, DatName, etc.) are set once at Register/Acquire and
// never modified; they are safe to read without the mutex.
// Mutable cold fields (XactStart, QueryStart, State, BackendXID/XMin, Query)
// are accessed via their own atomic types so pg_stat_activity readers never
// block query execution.
type coldActivity struct {
	// Immutable after Acquire.
	PID        string
	DatName    string
	UserName   string
	ClientAddr string
	// ApplicationName is mutable: SET application_name updates it via
	// UpdateApplicationName. Use atomic.Pointer so Snapshot readers never block.
	ApplicationName atomic.Pointer[string]
	ClientPort      string
	ServerAddr      string
	ServerPort      string
	BackendStart    int64 // unix nanos; 0 = not set
	BackendType     string

	// Mutable; updated at transaction / query boundaries by the owning backend.
	// Atomic so Snapshot() readers see consistent values without taking a lock.
	XactStart   atomic.Int64  // unix nanos; 0 = not in transaction
	QueryStart  atomic.Int64  // unix nanos; 0 = no active query
	State       atomic.Uint32 // backendStateCode
	BackendXID  atomic.Uint64
	BackendXMin atomic.Uint64
	Query       atomic.Pointer[string] // nil = no active query

	// TrackIOTimingOn is this backend's effective track_io_timing
	// setting. Seeded at connection setup from the session's boot-time
	// value and updated live by the GUC OnChange hook on `SET
	// track_io_timing` (M0122-0003 runtime-SET follow-up). Zero value
	// (false) matches the GUC's "off" bootval.
	TrackIOTimingOn atomic.Bool

	// BackendFlushAfterBlocks is this backend's effective
	// backend_flush_after setting (in BLCKSZ-page units), mirrored the
	// same way as TrackIOTimingOn: seeded at connection setup from the
	// session's boot-time value, updated live by the GUC OnChange hook on
	// `SET backend_flush_after` (upstream's GUC is PGC_USERSET, so it is
	// independently settable per session — M0122-0003 writeback
	// follow-up, closes the "applied process-wide, not per-session"
	// simplification). Zero value (0) matches the GUC's "disabled"
	// bootval.
	BackendFlushAfterBlocks atomic.Int32
}

// backendStateCode enumerates the pg_stat_activity state values.
type backendStateCode uint32

const (
	bsIdle        backendStateCode = 0
	bsActive      backendStateCode = 1
	bsIdleInTxn   backendStateCode = 2
	bsIdleAborted backendStateCode = 3
	// bsUndefined is PG's STATE_UNDEFINED: an auxiliary process such as
	// the walreceiver has no state, so state and state_change are NULL.
	bsUndefined backendStateCode = 4
)

// StateUndefined is the Backend.State of a process with no
// pg_stat_activity state (STATE_UNDEFINED, backend_status.h). M0149-0078f.
const StateUndefined = "undefined"

func (s backendStateCode) String() string {
	switch s {
	case bsActive:
		return "active"
	case bsIdleInTxn:
		return "idle in transaction"
	case bsIdleAborted:
		return "idle in transaction (aborted)"
	case bsUndefined:
		return ""
	default:
		return "idle"
	}
}

func parseBackendState(s string) backendStateCode {
	switch s {
	case "active":
		return bsActive
	case "idle in transaction":
		return bsIdleInTxn
	case "idle in transaction (aborted)":
		return bsIdleAborted
	case StateUndefined:
		return bsUndefined
	default:
		return bsIdle
	}
}

// ActivityRegistry is the per-backend wait-event registry.
// Hot-path WaitEventStart / WaitEventEnd are O(1) atomic stores with
// no global mutex — they write to the owning backend's private slot.
//
// This type replaces the old Registry (which serialised all WaitEvent* calls
// on a single sync.RWMutex and accounted for ~91 % of mutex delay at c=100).
// The old exported name Registry is kept as a type alias for backward compat.
type ActivityRegistry struct {
	slots  []activitySlot // len = nReg + BackgroundWorkerSlots
	nReg   int            // number of regular backend slots
	bgBase int32          // first background-worker slot index

	// logicalMu guards the choice of a free logical replication worker slot.
	logicalMu sync.Mutex

	// pid → procNum mapping; updated only at Register / Unregister (rare).
	// Hot-path WaitEventStart callers that already hold procNum bypass this.
	pidMu  sync.RWMutex
	pidMap map[string]int32

	// Monotonic↔wall conversion epoch. All slot timestamps
	// (stateChange, XactStart, QueryStart) are stored as
	// runtimeshim.Nanotime() readings — monotonic since the
	// runtime started, which is ~10× cheaper than time.Now() on the
	// per-frame WaitEvent path. Snapshot() converts each stored
	// reading to a wall-clock nanos value via wallOffset + mono
	// for wire-format output (pg_stat_activity expects wall-clock
	// timestamps).
	//
	// wallOffset follows the wall clock (see followClock).
	wallOffset atomic.Int64

	// trackIOTimingFastPath gates LookupTrackedGoroutine's expensive
	// goroutine-map lookup. It starts false (matching track_io_timing's
	// "off" bootval) and latches true the first time any backend enables
	// track_io_timing (boot-time config or a runtime SET) — see
	// UpdateTrackIOTiming / EnableTrackIOTimingFastPath. It is never reset
	// back to false: reverting would require tracking whether every
	// backend has since turned it back off, which isn't worth the
	// complexity for a rarely-toggled debug GUC.
	trackIOTimingFastPath atomic.Bool
}

// NewActivityRegistry creates an ActivityRegistry with nRegular slots for
// regular backends plus BackgroundWorkerSlots for system background workers.
// nRegular should equal mvcc.DefaultProcArraySize (1024).
func NewActivityRegistry(nRegular int) *ActivityRegistry {
	total := nRegular + BackgroundWorkerSlots + LogicalWorkerSlots
	r := &ActivityRegistry{
		slots:  make([]activitySlot, total),
		nReg:   nRegular,
		bgBase: int32(nRegular),
		pidMap: make(map[string]int32),
	}
	r.followClock(time.Now().UnixNano(), runtimeshim.Nanotime())
	return r
}

// followClock sets the difference between the clocks, both read now, anew when the
// wall clock was set. A smaller deviation is kept, so that the same start time is
// the same in every snapshot.
func (r *ActivityRegistry) followClock(wall, mono int64) {
	if d := wall - mono; max(d-r.wallOffset.Load(), r.wallOffset.Load()-d) > int64(time.Millisecond) {
		r.wallOffset.Store(d)
	}
}

// ——— Background worker lifecycle ————————————————————————————————————————

// RegisterBackground claims a background-worker slot and returns its procNum.
// idx must be in [0, BackgroundWorkerSlots).  Thread-safe.
func (r *ActivityRegistry) RegisterBackground(idx int, b *Backend) int32 {
	procNum := r.bgBase + int32(idx)
	cold := coldFromBackend(b)
	r.acquire(procNum, cold)
	r.pidMu.Lock()
	r.pidMap[b.PID] = procNum
	r.pidMu.Unlock()
	return procNum
}

// ReleaseBackground releases a background-worker slot.
func (r *ActivityRegistry) ReleaseBackground(idx int, pid string) {
	procNum := r.bgBase + int32(idx)
	r.release(procNum)
	r.pidMu.Lock()
	delete(r.pidMap, pid)
	r.pidMu.Unlock()
}

// RegisterLogicalWorker claims a free logical replication worker slot and
// returns its procNum, or false when there is none. Unregister releases it.
func (r *ActivityRegistry) RegisterLogicalWorker(b *Backend) (int32, bool) {
	r.logicalMu.Lock()
	defer r.logicalMu.Unlock()
	for i := int(r.logicalBase()); i < len(r.slots); i++ {
		if r.slots[i].cold.Load() == nil {
			r.RegisterAt(int32(i), b)
			return int32(i), true
		}
	}
	return 0, false
}

func (r *ActivityRegistry) logicalBase() int32 { return r.bgBase + BackgroundWorkerSlots }

// ——— Regular backend lifecycle ——————————————————————————————————————————

// Register adds a backend entry.  procNum is derived from the numeric PID.
// Replaces the old Registry.Register(*Backend) method.
//
// Callers that already hold a stable per-connection procNum (e.g. the
// server's TxnMgr.AcquireConnSlot() slot, which is also used for
// WaitEventStart/UpdateState/PIDForProcNum on the hot path) MUST use
// RegisterAt with that same procNum instead — Register's PID-hash slot is a
// second, independent index space, and every dynamic UpdateState /
// WaitEventStart call keyed off the connection's real procNum would silently
// land on the wrong slot (or an unregistered one) otherwise, freezing
// pg_stat_activity.state/query at their Register-time defaults. Kept for
// callers with no independent procNum of their own (most existing tests).
func (r *ActivityRegistry) Register(b *Backend) {
	r.RegisterAt(r.procNumForPID(b.PID), b)
}

// RegisterAt adds a backend entry at an explicit procNum, chosen by the
// caller (e.g. the server's TxnMgr.AcquireConnSlot() connection-lifetime
// slot). Every later UpdateState/WaitEventStart/WaitEventEnd/PIDForProcNum
// call for this connection must use that SAME procNum — see Register's doc
// comment for why the two index spaces must not diverge.
func (r *ActivityRegistry) RegisterAt(procNum int32, b *Backend) {
	cold := coldFromBackend(b)
	r.acquire(procNum, cold)
	r.pidMu.Lock()
	r.pidMap[b.PID] = procNum
	r.pidMu.Unlock()
}

// Unregister removes a backend entry by PID.
func (r *ActivityRegistry) Unregister(pid string) {
	r.pidMu.Lock()
	procNum, ok := r.pidMap[pid]
	if ok {
		delete(r.pidMap, pid)
	}
	r.pidMu.Unlock()
	if ok {
		r.release(procNum)
	}
}

// ——— Hot-path wait-event methods ————————————————————————————————————————

// WaitEventStart records the start of a wait event for procNum.
// O(1) atomic stores; no mutex.  Called per protocol frame (~c×100k/s).
func (r *ActivityRegistry) WaitEventStart(procNum int32, waitTypeStr, waitEventStr string) {
	if procNum < 0 || int(procNum) >= len(r.slots) {
		return
	}
	s := &r.slots[procNum]
	s.waitInfo.Store(packWaitStrings(waitTypeStr, waitEventStr))
	s.stateChange.Store(runtimeshim.Nanotime())
}

// WaitEventEnd clears the wait event for procNum.
// O(1) atomic stores; no mutex.
// WaitEventEnd clears procNum's current wait and returns the elapsed wall-
// clock duration since the matching WaitEventStart call (by reading the
// mono-clock stateChange stamp WaitEventStart left behind, before
// overwriting it). Callers that don't need the duration (most call sites)
// may discard the return value. Used to back `track_io_timing`-gated
// timing collection (M0122-0003 follow-up) — every caller that wants a real
// duration only invokes WaitEventStart/WaitEventEnd via
// LookupTrackedGoroutine, which already gates on the backend's
// track_io_timing flag, so no separate gate is needed here.
func (r *ActivityRegistry) WaitEventEnd(procNum int32) time.Duration {
	if procNum < 0 || int(procNum) >= len(r.slots) {
		return 0
	}
	s := &r.slots[procNum]
	waitStart := s.stateChange.Load()
	now := runtimeshim.Nanotime()
	s.waitInfo.Store(0)
	s.stateChange.Store(now)
	if waitStart <= 0 || now <= waitStart {
		return 0
	}
	return time.Duration(now - waitStart)
}

// ——— Cold-path update methods ————————————————————————————————————————————

// UpdateState updates state and optionally the active query for procNum.
// Called at statement boundaries (~1/statement, not per-frame).
func (r *ActivityRegistry) UpdateState(procNum int32, state, query string) {
	if procNum < 0 || int(procNum) >= len(r.slots) {
		return
	}
	c := r.slots[procNum].cold.Load()
	if c == nil {
		return
	}
	now := runtimeshim.Nanotime()
	r.slots[procNum].stateChange.Store(now)
	if state != "" {
		bs := parseBackendState(state)
		c.State.Store(uint32(bs))
		// A statement outside of a block has its own transaction.
		if bs == bsIdle {
			c.XactStart.Store(0)
		} else if bs == bsActive && query != "" && c.BackendType != "walsender" {
			c.XactStart.CompareAndSwap(0, now)
		}
	}
	if query != "" {
		c.Query.Store(&query)
		c.QueryStart.Store(now)
	}
	// PG retains the text of the backend's most recent query in ALL
	// non-active states: pg_stat_activity.query "shows the last query that
	// was executed" once a backend goes idle / idle-in-transaction, and only
	// clears to NULL when the backend has never run a statement. Do NOT clear
	// Query on return to idle — an idle-in-transaction backend must keep
	// exposing its last statement so pg_stat_activity joins observe it (the
	// partition-drop-index-locking isolation spec's s3getlocks selects
	// s.query for the idle s1 SELECT backend). M0118-0008, design 0118-0073.
}

// UpdateStateByPID is the backward-compat string-PID variant of UpdateState.
func (r *ActivityRegistry) UpdateStateByPID(pid, state, query string) {
	r.pidMu.RLock()
	procNum, ok := r.pidMap[pid]
	r.pidMu.RUnlock()
	if ok {
		r.UpdateState(procNum, state, query)
	}
}

// BeginTransaction marks the start of a transaction for the given PID.
func (r *ActivityRegistry) BeginTransaction(pid string) {
	r.pidMu.RLock()
	procNum, ok := r.pidMap[pid]
	r.pidMu.RUnlock()
	if !ok {
		return
	}
	if procNum < 0 || int(procNum) >= len(r.slots) {
		return
	}
	c := r.slots[procNum].cold.Load()
	if c == nil {
		return
	}
	now := runtimeshim.Nanotime()
	c.XactStart.Store(now)
	c.State.Store(uint32(bsIdleInTxn))
	r.slots[procNum].stateChange.Store(now)
}

// EndTransaction clears the transaction state for the given PID.
func (r *ActivityRegistry) EndTransaction(pid string) {
	r.pidMu.RLock()
	procNum, ok := r.pidMap[pid]
	r.pidMu.RUnlock()
	if !ok {
		return
	}
	if procNum < 0 || int(procNum) >= len(r.slots) {
		return
	}
	c := r.slots[procNum].cold.Load()
	if c == nil {
		return
	}
	now := runtimeshim.Nanotime()
	c.XactStart.Store(0)
	c.BackendXID.Store(0)
	c.State.Store(uint32(bsIdle))
	r.slots[procNum].stateChange.Store(now)
}

// GetBackendType returns the BackendType for the backend at procNum.
func (r *ActivityRegistry) GetBackendType(procNum int32) string {
	if procNum < 0 || int(procNum) >= len(r.slots) {
		return ""
	}
	c := r.slots[procNum].cold.Load()
	if c == nil {
		return ""
	}
	return c.BackendType
}

// PIDForProcNum returns the backend PID string occupying the given proc slot,
// or "" if the slot is unoccupied or procNum is out of range. Used to stamp
// synthetic pg_locks rows (spectoken / transactionid) with the owning backend's
// PID so they join pg_stat_activity USING (pid). Mirrors GetBackendType's
// lock-free cold-slot read.
func (r *ActivityRegistry) PIDForProcNum(procNum int32) string {
	if procNum < 0 || int(procNum) >= len(r.slots) {
		return ""
	}
	c := r.slots[procNum].cold.Load()
	if c == nil {
		return ""
	}
	return c.PID
}

// GetBackendTypeByPID returns the BackendType for the backend with PID string.
func (r *ActivityRegistry) GetBackendTypeByPID(pid string) string {
	r.pidMu.RLock()
	procNum, ok := r.pidMap[pid]
	r.pidMu.RUnlock()
	if !ok {
		return ""
	}
	return r.GetBackendType(procNum)
}

// Snapshot returns a point-in-time copy of all active backend records.
// WaitEventType and WaitEvent are now populated from the atomic hot-path state.
func (r *ActivityRegistry) Snapshot() []Backend {
	r.followClock(time.Now().UnixNano(), runtimeshim.Nanotime())
	out := make([]Backend, 0, 32)
	for i := range r.slots {
		s := &r.slots[i]
		c := s.cold.Load()
		if c == nil {
			continue
		}
		wInfo := s.waitInfo.Load()
		sc := s.stateChange.Load()

		b := Backend{
			PID:          c.PID,
			DatName:      c.DatName,
			UserName:     c.UserName,
			ClientAddr:   c.ClientAddr,
			ClientPort:   c.ClientPort,
			BackendStart: formatNanos(c.BackendStart),
			BackendType:  c.BackendType,
			State:        backendStateCode(c.State.Load()).String(),
			StateChange:  formatNanos(r.monoToWall(sc)),
		}
		if p := c.ApplicationName.Load(); p != nil {
			b.ApplicationName = *p
		}
		if xs := c.XactStart.Load(); xs != 0 {
			b.XactStart = formatNanos(r.monoToWall(xs))
		}
		if qs := c.QueryStart.Load(); qs != 0 {
			b.QueryStart = formatNanos(r.monoToWall(qs))
		}
		if xid := c.BackendXID.Load(); xid != 0 {
			b.BackendXID = fmt.Sprintf("%d", xid)
		}
		if xmin := c.BackendXMin.Load(); xmin != 0 {
			b.BackendXMin = fmt.Sprintf("%d", xmin)
		}
		if qp := c.Query.Load(); qp != nil {
			b.Query = *qp
		}
		if backendStateCode(c.State.Load()) == bsUndefined {
			b.StateChange = ""
		}
		b.WaitEventType, b.WaitEvent = unpackWaitStrings(wInfo)
		out = append(out, b)
	}
	return out
}

// CountByDatName returns the number of currently registered backend slots
// (regular + background) whose DatName equals name, INCLUDING a backend
// that has already Register()'d itself for this same connection — mirrors
// PG's CountDBConnections (postinit.c / procarray.c), which counts the
// calling backend's own PGPROC alongside every other backend's, unlike its
// self-excluding cousin CountOtherDBBackends (used by DROP DATABASE).
// O(len(slots)); intended for connect-time use (once per TCP connection),
// not the per-frame WaitEvent hot path. M0119-0006 (AC-002 residual #2).
//
// Logical replication workers are not counted: they are no connections for
// datconnlimit, and a database with a subscription is not dropped anyway.
func (r *ActivityRegistry) CountByDatName(name string) int32 {
	var n int32
	for i := range r.slots[:r.logicalBase()] {
		if c := r.slots[i].cold.Load(); c != nil && c.DatName == name {
			n++
		}
	}
	return n
}

// monoToWall converts a runtimeshim.Nanotime() reading taken via this
// registry into a wall-clock nanos value suitable for time.Unix.
// Readings of 0 (uninitialised cold-field XactStart/QueryStart) pass
// through unchanged so formatNanos still emits the empty string.
func (r *ActivityRegistry) monoToWall(mono int64) int64 {
	if mono == 0 {
		return 0
	}
	return r.wallOffset.Load() + mono
}

// ——— Internal helpers ——————————————————————————————————————————————————

func (r *ActivityRegistry) acquire(procNum int32, cold *coldActivity) {
	if procNum < 0 || int(procNum) >= len(r.slots) {
		return
	}
	s := &r.slots[procNum]
	s.cold.Store(cold)
	s.waitInfo.Store(0)
	s.stateChange.Store(runtimeshim.Nanotime())
}

func (r *ActivityRegistry) release(procNum int32) {
	if procNum < 0 || int(procNum) >= len(r.slots) {
		return
	}
	s := &r.slots[procNum]
	s.cold.Store(nil)
	s.waitInfo.Store(0)
}

// procNumForPID computes the slot index for a numeric PID string.
// For non-numeric PIDs (background workers), returns bgBase.
func (r *ActivityRegistry) procNumForPID(pid string) int32 {
	var u uint64
	for i := 0; i < len(pid); i++ {
		c := pid[i]
		if c < '0' || c > '9' {
			return r.bgBase
		}
		u = u*10 + uint64(c-'0')
	}
	if u == 0 {
		return 0
	}
	return int32((u - 1) % uint64(r.nReg))
}

func coldFromBackend(b *Backend) *coldActivity {
	c := &coldActivity{
		PID:         b.PID,
		DatName:     b.DatName,
		UserName:    b.UserName,
		ClientAddr:  b.ClientAddr,
		ClientPort:  b.ClientPort,
		ServerAddr:  b.ServerAddr,
		ServerPort:  b.ServerPort,
		BackendType: b.BackendType,
	}
	// review/260831-2 UT-1: BackendStart arrives as an RFC3339Nano string
	// (server.go stamps it at connection setup) but the slot holds unix
	// nanos — it used not to be copied at all, so every row of
	// pg_stat_activity reported an EMPTY backend_start. PG always has one,
	// so fall back to registration time when the caller left it unset.
	c.BackendStart = parseWallString(b.BackendStart)
	if c.BackendStart == 0 {
		c.BackendStart = time.Now().UnixNano()
	}
	n := b.ApplicationName
	c.ApplicationName.Store(&n)
	c.State.Store(uint32(parseBackendState(b.State)))
	return c
}

// parseWallString converts an RFC3339Nano wall-clock string into unix nanos,
// returning 0 for an empty or unparseable value.
func parseWallString(s string) int64 {
	if s == "" {
		return 0
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return 0
	}
	return t.UnixNano()
}

// UpdateApplicationName atomically updates the ApplicationName for procNum.
// Called from the GUC OnChange hook when SET application_name runs.
func (r *ActivityRegistry) UpdateApplicationName(procNum int32, name string) {
	if procNum < 0 || int(procNum) >= len(r.slots) {
		return
	}
	c := r.slots[procNum].cold.Load()
	if c == nil {
		return
	}
	n := name
	c.ApplicationName.Store(&n)
}

// UpdateTrackIOTiming atomically updates the effective track_io_timing
// setting for procNum. Called once at connection setup to seed the
// session's boot-time value, and again from the GUC OnChange hook
// whenever `SET track_io_timing` runs (M0122-0003 runtime-SET follow-up).
// Turning it on also latches the registry's fast-path flag so
// LookupTrackedGoroutine starts doing the per-backend check for every
// caller, not just this procNum.
func (r *ActivityRegistry) UpdateTrackIOTiming(procNum int32, on bool) {
	if procNum < 0 || int(procNum) >= len(r.slots) {
		return
	}
	c := r.slots[procNum].cold.Load()
	if c == nil {
		return
	}
	c.TrackIOTimingOn.Store(on)
	if on {
		r.trackIOTimingFastPath.Store(true)
	}
}

// TrackIOTiming returns procNum's current effective track_io_timing
// setting (false if procNum is out of range or the slot is unregistered).
func (r *ActivityRegistry) TrackIOTiming(procNum int32) bool {
	if procNum < 0 || int(procNum) >= len(r.slots) {
		return false
	}
	c := r.slots[procNum].cold.Load()
	if c == nil {
		return false
	}
	return c.TrackIOTimingOn.Load()
}

// EnableTrackIOTimingFastPath latches the registry's process-wide
// track_io_timing fast-path flag without touching any specific backend's
// setting. Used to prime the flag from a boot-time config value (before
// any backend has connected to trip it via UpdateTrackIOTiming).
func (r *ActivityRegistry) EnableTrackIOTimingFastPath() {
	r.trackIOTimingFastPath.Store(true)
}

// LookupTrackedGoroutine is like LookupCurrentGoroutine but only reports
// ok=true when the calling goroutine's backend also has track_io_timing
// on. Hot I/O-wait hooks (buffer pin, data-file read/write/extend/sync,
// AIO wait) call this instead of LookupCurrentGoroutine so those hooks
// can stay installed unconditionally — required for a runtime `SET
// track_io_timing` to take effect without reinstalling hooks — while
// keeping the default-off cost down to a single atomic load rather than
// the goroutine-map lookup (mirrors M0092-0005's original perf
// rationale for gating these hooks on track_io_timing at all).
func (r *ActivityRegistry) LookupTrackedGoroutine() (*ActivityRegistry, int32, bool) {
	if r == nil || !r.trackIOTimingFastPath.Load() {
		return nil, 0, false
	}
	reg, procNum, ok := LookupCurrentGoroutine()
	if !ok || reg != r || !reg.TrackIOTiming(procNum) {
		return nil, 0, false
	}
	return reg, procNum, true
}

// UpdateBackendFlushAfter atomically updates procNum's effective
// backend_flush_after setting. Called once at connection setup to seed the
// session's boot-time value, and again from the GUC OnChange hook whenever
// `SET backend_flush_after` runs (M0122-0003 writeback follow-up). Unlike
// UpdateTrackIOTiming there is no fast-path flag to latch: dirty-victim
// eviction (accountBackendWrite's only caller) is far rarer than the
// per-tuple buffer-pin hot path track_io_timing gates, so
// BackendFlushAfterOverride below always does the goroutine-map lookup.
func (r *ActivityRegistry) UpdateBackendFlushAfter(procNum int32, n int32) {
	if procNum < 0 || int(procNum) >= len(r.slots) {
		return
	}
	c := r.slots[procNum].cold.Load()
	if c == nil {
		return
	}
	c.BackendFlushAfterBlocks.Store(n)
}

// BackendFlushAfterOverride returns the calling goroutine's backend's
// current effective backend_flush_after setting. ok is false when the
// caller isn't a registered backend (background goroutines like the
// bgwriter/checkpointer, or a Pool exercised directly in tests without
// server wiring) — storage.Pool.accountBackendWrite falls back to its own
// process-wide default in that case.
func (r *ActivityRegistry) BackendFlushAfterOverride() (int32, bool) {
	if r == nil {
		return 0, false
	}
	reg, procNum, ok := LookupCurrentGoroutine()
	if !ok || reg != r {
		return 0, false
	}
	c := reg.slots[procNum].cold.Load()
	if c == nil {
		return 0, false
	}
	return c.BackendFlushAfterBlocks.Load(), true
}

// formatNanos converts unix nanos to RFC3339Nano string.  0 → "".
func formatNanos(ns int64) string {
	if ns == 0 {
		return ""
	}
	return time.Unix(0, ns).UTC().Format(time.RFC3339Nano)
}

// ——— Wait-event packing ————————————————————————————————————————————————
//
// packed uint32: high 16 bits = wait-type code, low 16 bits = wait-event code.
// String → code maps are read-only after init; no locks needed.

var waitTypeStringCode = map[string]uint32{
	WaitTypeIO:        1 << 16,
	WaitTypeLock:      2 << 16,
	WaitTypeClient:    3 << 16,
	WaitTypeTimeout:   4 << 16,
	WaitTypeActivity:  5 << 16,
	WaitTypeIPC:       6 << 16,
	WaitTypeLWLock:    7 << 16,
	WaitTypeBufferPin: 8 << 16,

	WaitTypeInjectionPoint: 9 << 16,
	WaitTypeExtension:      10 << 16,
}

// waitTypeCodeString maps high-word code back to string (built from waitTypeStringCode).
var waitTypeCodeString [11]string

var waitEventStringCode = map[string]uint32{
	// IO events
	WaitAIO:              1,
	WaitDataFileRead:     2,
	WaitDataFileWrite:    3,
	WaitDataFileExtend:   4,
	WaitDataFileSync:     5,
	WaitDataFileFlush:    6,
	WaitDataFilePrefetch: 7,
	WaitWALRead:          8,
	WaitWALWrite:         9,
	WaitWALSync:          10,
	WaitWALInitWrite:     11,
	WaitWALInitSync:      12,
	WaitControlFileRead:  13,
	WaitControlFileWrite: 14,
	WaitControlFileSync:  15,
	WaitBuffileRead:      16,
	WaitBuffileWrite:     17,
	// Lock events
	WaitRelationLock:  20,
	WaitTupleLock:     21,
	WaitTransactionID: 22,
	WaitPageLock:      23,
	WaitExtendLock:    24,
	WaitAdvisoryLock:  25,
	WaitVirtualXID:    26,
	WaitObjectLock:    27,
	WaitUserLock:      28,
	WaitSpecToken:     29,
	// LWLock tranches surfaced at their named choke points (probe-audit
	// follow-up: WAL commit path).
	WaitWALWriteLock: 33,
	WaitWALInsert:    34,
	// Client events
	WaitClientRead:  30,
	WaitClientWrite: 31,
	// IPC events
	WaitSyncRep:            40,
	WaitCheckpointDone:     41,
	WaitCheckpointStart:    42,
	WaitBufferIO:           43,
	WaitBackendTermination: 44,
	WaitSafeSnapshot:       45,
	// Recovery shell commands
	WaitRestoreCommand:        46,
	WaitRecoveryEndCommand:    47,
	WaitArchiveCleanupCommand: 48,
	// Activity events
	WaitCheckpointerMain:    50,
	WaitWalWriterMain:       51,
	WaitWalSenderMain:       52,
	WaitAutoVacuumMain:      53,
	WaitLogicalApplyMain:    54,
	WaitLogicalLauncherMain: 55,
	WaitBgwriterHibernate:   56,
	WaitWalReceiverMain:     57,
	// Timeout events
	WaitPgSleep:              60,
	WaitCheckpointWriteDelay: 61,
	WaitVacuumDelay:          62,
	// BufferPin
	WaitBufferPin: 70,
}

// waitEventCodeString maps low-word code back to string (built in init).
var waitEventCodeString [71]string

func init() {
	for name, code := range waitTypeStringCode {
		idx := code >> 16
		if int(idx) < len(waitTypeCodeString) {
			waitTypeCodeString[idx] = name
		}
	}
	for name, code := range waitEventStringCode {
		if int(code) < len(waitEventCodeString) {
			waitEventCodeString[code] = name
		}
	}
}

func packWaitStrings(typeStr, eventStr string) uint32 {
	ec, ok := waitEventStringCode[eventStr]
	if !ok && eventStr != "" {
		customWaitMu.RLock()
		ec = customWaitCode[eventStr]
		customWaitMu.RUnlock()
	}
	return waitTypeStringCode[typeStr] | ec
}

func unpackWaitStrings(packed uint32) (typeStr, eventStr string) {
	tc := packed >> 16
	ec := packed & 0xFFFF
	if int(tc) < len(waitTypeCodeString) {
		typeStr = waitTypeCodeString[tc]
	}
	if int(ec) < len(waitEventCodeString) {
		eventStr = waitEventCodeString[ec]
	} else if ec >= customWaitBase {
		customWaitMu.RLock()
		eventStr = customWaitName[ec]
		customWaitMu.RUnlock()
	}
	return
}

// Custom wait events (wait_event.c WaitEventCustomNew, used by
// WaitEventInjectionPointNew): names registered at run time get codes from
// customWaitBase up, past every built-in event code. Like PG's, a
// registration is never released. M0149-0079a.
const customWaitBase = 1000

var (
	customWaitMu   sync.RWMutex
	customWaitCode = map[string]uint32{}
	customWaitName = map[uint32]string{}
	extensionWaits []string // in order of registration
)

// RegisterCustomWaitEvent makes name usable as a wait_event string and
// returns its code; registering an existing name returns the same code.
func RegisterCustomWaitEvent(name string) uint32 {
	customWaitMu.Lock()
	defer customWaitMu.Unlock()
	if c, ok := customWaitCode[name]; ok {
		return c
	}
	c := uint32(customWaitBase + len(customWaitCode))
	if c > 0xFFFF {
		return 0
	}
	customWaitCode[name] = c
	customWaitName[c] = name
	return c
}

// RegisterExtensionWaitEvent is WaitEventExtensionNew: it makes name usable with
// WaitTypeExtension and lists it in pg_wait_events.
func RegisterExtensionWaitEvent(name string) {
	RegisterCustomWaitEvent(name)
	customWaitMu.Lock()
	defer customWaitMu.Unlock()
	if !slices.Contains(extensionWaits, name) {
		extensionWaits = append(extensionWaits, name)
	}
}

// ExtensionWaitEvents is GetWaitEventCustomNames(PG_WAIT_EXTENSION).
func ExtensionWaitEvents() []string {
	customWaitMu.RLock()
	defer customWaitMu.RUnlock()
	return slices.Clone(extensionWaits)
}

// ——— Package-level goroutine → (ActivityRegistry, procNum) map ———————————
//
// Replaces the old goroutine→(Registry,pid) map from activity.go.
// Used by pool/AIO/spill hooks that don't have a direct procNum reference.
// Hot-path client-I/O hooks in serveConn bypass this entirely via closures.

type goroutineActivityEntry struct {
	reg     *ActivityRegistry
	procNum int32
}

var (
	goroutineActivityMu  sync.RWMutex
	goroutineActivityMap = make(map[string]goroutineActivityEntry)
)

// SetCurrentGoroutine records the (registry, procNum) for the calling
// goroutine.  Called once at connection start (serveConn) and at
// background-worker goroutine start.
func SetCurrentGoroutine(reg *ActivityRegistry, procNum int32) {
	id := goroutineID()
	goroutineActivityMu.Lock()
	goroutineActivityMap[id] = goroutineActivityEntry{reg: reg, procNum: procNum}
	goroutineActivityMu.Unlock()
	if _, backend := gls.BackendID(); !backend && reg == globalRegistry.Load() {
		gls.SetWorkerID(procNum) // so that the map is not needed
	}
}

// SwapCurrentGoroutine is SetCurrentGoroutine for a while: restore puts back
// what the goroutine had.
func SwapCurrentGoroutine(reg *ActivityRegistry, procNum int32) (restore func()) {
	id := goroutineID()
	goroutineActivityMu.Lock()
	defer goroutineActivityMu.Unlock()
	old, had := goroutineActivityMap[id]
	goroutineActivityMap[id] = goroutineActivityEntry{reg: reg, procNum: procNum}
	return func() {
		goroutineActivityMu.Lock()
		defer goroutineActivityMu.Unlock()
		if had {
			goroutineActivityMap[id] = old
		} else {
			delete(goroutineActivityMap, id)
		}
	}
}

// ClearCurrentGoroutine removes the calling goroutine's entry.
func ClearCurrentGoroutine() {
	if _, worker := gls.WorkerID(); worker {
		pprof.SetGoroutineLabels(context.Background())
	}
	id := goroutineID()
	goroutineActivityMu.Lock()
	delete(goroutineActivityMap, id)
	goroutineActivityMu.Unlock()
}

// ——— Global registry singleton (fast-path gls lookup) ———————————
//
// Fix 02 (docs/design/tpch-round5-fixes/02): a process-wide atomic pointer
// to the ActivityRegistry, set once at server startup.  LookupByBackendID
// uses gls.BackendID() for O(1) lookup without runtime.Stack, eliminating
// the last remaining hot-path goroutine-ID extractions.

var globalRegistry atomic.Pointer[ActivityRegistry]

// SetGlobalRegistry stores the process-wide ActivityRegistry for fast
// gls-based lookups.  Called once at server startup, before any connections.
func SetGlobalRegistry(reg *ActivityRegistry) {
	globalRegistry.Store(reg)
}

// LookupByBackendID returns the registry and procNum for the calling
// goroutine using gls.BackendID() — a pointer load + single label scan,
// allocation-free, NO runtime.Stack.  Returns (nil, 0, false) if gls is
// not usable on this runtime, the global registry is not set, or the
// procNum slot is not occupied.
func LookupByBackendID() (*ActivityRegistry, int32, bool) {
	reg := globalRegistry.Load()
	if reg == nil {
		return nil, 0, false
	}
	procNum, ok := gls.BackendID()
	if !ok {
		procNum, ok = gls.WorkerID()
	}
	if !ok {
		return nil, 0, false
	}
	if procNum < 0 || int(procNum) >= len(reg.slots) {
		return nil, 0, false
	}
	// Verify the slot is occupied (a registered backend).
	if reg.slots[procNum].cold.Load() == nil {
		return nil, 0, false
	}
	return reg, procNum, true
}

// LookupCurrentGoroutine returns the registry and procNum for the calling
// goroutine, or (nil, 0, false) if not registered.
// Prefers the gls-based fast path (LookupByBackendID); falls back to the
// goroutine-ID map on unsupported runtimes.
func LookupCurrentGoroutine() (*ActivityRegistry, int32, bool) {
	// Fast path: gls.BackendID() — no runtime.Stack, no map lookup.
	if reg, procNum, ok := LookupByBackendID(); ok {
		return reg, procNum, ok
	}
	// Slow path: goroutine ID → map lookup (runtime.Stack).
	return lookupCurrentGoroutineLegacy()
}

// lookupCurrentGoroutineLegacy is the original implementation using
// runtime.Stack to extract the goroutine ID.  Kept as fallback for
// unsupported runtimes and goroutines without pprof labels (e.g.
// background workers that don't call gls.SetBackendID).
func lookupCurrentGoroutineLegacy() (*ActivityRegistry, int32, bool) {
	id := goroutineID()
	goroutineActivityMu.RLock()
	entry, ok := goroutineActivityMap[id]
	goroutineActivityMu.RUnlock()
	if !ok {
		return nil, 0, false
	}
	return entry.reg, entry.procNum, true
}

// LogContext is what elog reads from MyProcPort and debug_query_string for
// one backend: the fields of its log_line_prefix and its STATEMENT line.
type LogContext struct {
	PID      string
	Database string
	User     string
	AppName  string
	Query    string // the statement being run, or the last one when idle
	// BackendStart is the backend's start (unix nanos; 0 when unknown), for
	// csvlog/jsonlog session_start and session_id.
	BackendStart int64
	BackendType  string
}

// Addresses returns both ends of the connection of procNum. An address is "" and the
// client's port "-1" for a Unix socket.
func (r *ActivityRegistry) Addresses(procNum int32) (clientAddr, clientPort, serverAddr, serverPort string) {
	if r == nil || procNum < 0 || int(procNum) >= len(r.slots) {
		return
	}
	if c := r.slots[procNum].cold.Load(); c != nil {
		return c.ClientAddr, c.ClientPort, c.ServerAddr, c.ServerPort
	}
	return
}

// LogContext returns procNum's LogContext. ok is false for a free slot.
func (r *ActivityRegistry) LogContext(procNum int32) (lc LogContext, ok bool) {
	if procNum < 0 || int(procNum) >= len(r.slots) {
		return lc, false
	}
	c := r.slots[procNum].cold.Load()
	if c == nil {
		return lc, false
	}
	lc = LogContext{PID: c.PID, Database: c.DatName, User: c.UserName,
		BackendStart: c.BackendStart, BackendType: c.BackendType}
	if p := c.ApplicationName.Load(); p != nil {
		lc.AppName = *p
	}
	if q := c.Query.Load(); q != nil {
		lc.Query = *q
	}
	return lc, true
}
