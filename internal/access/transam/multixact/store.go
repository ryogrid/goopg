package multixact

import (
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/goopg/goopg/internal/storage"
)

// Liveness supplies transaction liveness to the otherwise-pure member store.
//
// Building a MultiXact from an existing one (Expand) drops members that are no
// longer of interest — exactly the running transactions plus any *committed*
// updater (MultiXactIdExpand, multixact.c:545-570). Whether a transaction is
// running or committed is a runtime concern this leaf package deliberately does
// not own (mirroring MembersConflict's injected isCurrent callback); the wiring
// layer supplies it.
//
// A nil field is treated conservatively, matching MembersConflict's nil
// convention: IsInProgress defaults to "yes, still running" (so no member is
// dropped) and DidCommit defaults to "no". A zero Liveness{} therefore keeps
// every member — the liveness-agnostic answer used in tests and by callers that
// pre-filter their member lists.
type Liveness struct {
	IsInProgress func(storage.TransactionID) bool
	DidCommit    func(storage.TransactionID) bool
}

func (l Liveness) isInProgress(xid storage.TransactionID) bool {
	if l.IsInProgress == nil {
		return true
	}
	return l.IsInProgress(xid)
}

func (l Liveness) didCommit(xid storage.TransactionID) bool {
	if l.DidCommit == nil {
		return false
	}
	return l.DidCommit(xid)
}

// ErrMultipleUpdaters is returned when a member set would contain more than one
// updating member. Mirrors the upstream elog(ERROR) in
// MultiXactIdCreateFromMembers (multixact.c:848): a well-formed MultiXact names
// at most one updater (plus any number of pure lockers).
var ErrMultipleUpdaters = errors.New("multixact: new multixact has more than one updating member")

// cacheSize bounds each of the store's two generations of multis in memory.
const cacheSize = 4096

// Store hands out MultiXactIds and gives the members of each. They are in
// pg_multixact (slru.go) and, for speed, in memory; a store without files, for
// tests, has them in memory only.
//
// A MultiXactId never changes: one more member makes a new one (Expand). Else
// whoever waits for one could miss the member (MultiXactIdExpand, multixact.c).
// The same set gets the same id while it is in memory (mXactCacheGetBySet).
//
// A checkpoint removes those that no table can have any more (Truncate).
type Store struct {
	// mu is an RWMutex because Members is called for every row with a multi,
	// while creation is rare (review/260831 TA-8).
	mu         sync.RWMutex
	next       MultiXactId
	published  atomic.Uint32 // next, for Next
	nextOffset uint32
	oldest     MultiXactId
	oldestDB   uint32
	limits     limits
	files      *files
	logRecord  func(info uint8, data []byte) error
	trimmed    bool
	cur, old   generation
}

type generation struct {
	byID  map[MultiXactId][]Member
	bySet map[string]MultiXactId
}

func newGeneration() generation {
	return generation{byID: make(map[MultiXactId][]Member), bySet: make(map[string]MultiXactId)}
}

// remember must be called with mu held.
func (s *Store) remember(id MultiXactId, sorted []Member) {
	if s.files != nil && len(s.cur.byID) >= cacheSize {
		s.old, s.cur = s.cur, newGeneration()
	}
	s.cur.byID[id] = sorted
	if len(sorted) == 0 {
		return
	}
	s.cur.bySet[setKey(sorted)] = id
}

// NewStore returns an empty Store that hands out MultiXactIds starting at
// FirstMultiXactId.
func NewStore() *Store { return NewStoreAt(FirstMultiXactId) }

// NewStoreAt returns an empty Store whose first handed-out MultiXactId is next
// (clamped up to FirstMultiXactId, since InvalidMultiXactId must never be
// allocated). Use this to seed the allocator from pg_control's nextMulti when
// wiring the store into a running cluster.
func NewStoreAt(next MultiXactId) *Store {
	if next < FirstMultiXactId {
		next = FirstMultiXactId
	}
	s := &Store{cur: newGeneration()}
	s.setNext(next)
	return s
}

func (s *Store) setNext(next MultiXactId) {
	s.next = next
	s.published.Store(uint32(next))
}

// Next reports the MultiXactId that will be assigned to the next freshly-created
// set (analogous to pg_control's nextMXact). A re-used set does not advance it.
func (s *Store) Next() MultiXactId { return MultiXactId(s.published.Load()) }

// AdvancePast makes sure that multi is not given out (MultiXactAdvanceNextMXact).
func (s *Store) AdvancePast(multi MultiXactId) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if int32(multi-s.next) >= 0 {
		s.setNext(nextMulti(multi))
		s.trimmed = false
	}
}

// Counters is MultiXactGetCheckptMulti.
func (s *Store) Counters() Counters {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return Counters{Next: s.next, NextOffset: s.nextOffset, Oldest: s.oldest, OldestDB: s.oldestDB}
}

// Members returns a copy of the members of multi. ok is false if the store does
// not know it: goopg did not write its multis to pg_multixact at first, so
// directories exist with rows whose multi nobody knows any more.
func (s *Store) Members(multi MultiXactId) (members []Member, ok bool) {
	s.mu.RLock()
	ms, found := s.cur.byID[multi]
	if !found {
		ms, found = s.old.byID[multi]
	}
	s.mu.RUnlock()
	if !found {
		ms = s.load(multi)
	}
	if len(ms) == 0 {
		return nil, false
	}
	out := make([]Member, len(ms))
	copy(out, ms)
	return out, true
}

// load gets multi from the files, or nil. That there is none is remembered too,
// or each row that has the multi would read the files.
func (s *Store) load(multi MultiXactId) []Member {
	if s.files == nil || multi == InvalidMultiXactId {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	members, err := s.files.lookup(multi)
	if err != nil && !errors.Is(err, errUnknown) {
		slog.Error("could not read pg_multixact", "multi", multi, "err", err)
		return nil
	}
	members = sortedMembers(members)
	if err == nil || int32(multi-s.next) < 0 {
		s.remember(multi, members)
	}
	return members
}

// Create constructs a MultiXactId representing exactly two members. Mirrors
// MultiXactIdCreate (multixact.c:430): the two members must differ in xid or in
// status (an identical pair is a caller bug). Both xids must be valid.
func (s *Store) Create(m1, m2 Member) (MultiXactId, error) {
	if m1.Xid == m2.Xid && m1.Status == m2.Status {
		return InvalidMultiXactId, fmt.Errorf("multixact: Create needs two distinct members, got %v twice", m1)
	}
	return s.CreateFromMembers([]Member{m1, m2})
}

// CreateFromMembers makes a new MultiXactId from the given member set, or
// re-uses an existing id if the identical set was created before (the
// mXactCacheGetBySet behavior). Mirrors MultiXactIdCreateFromMembers
// (multixact.c:811): it validates that at most one member is an updater
// (ErrMultipleUpdaters otherwise) and that every member xid is valid. The input
// slice is not modified (it is copied before sorting).
func (s *Store) CreateFromMembers(members []Member) (MultiXactId, error) {
	if len(members) == 0 {
		return InvalidMultiXactId, errors.New("multixact: cannot create from an empty member set")
	}
	updaters := 0
	for _, m := range members {
		if m.Xid == storage.InvalidTransactionID {
			return InvalidMultiXactId, errors.New("multixact: member has an invalid xid")
		}
		if !m.Status.Valid() {
			return InvalidMultiXactId, fmt.Errorf("multixact: member has an invalid status %d", m.Status)
		}
		if m.Status.IsUpdate() {
			updaters++
		}
	}
	if updaters > 1 {
		return InvalidMultiXactId, ErrMultipleUpdaters
	}

	sorted := sortedMembers(members)
	key := setKey(sorted)

	s.mu.Lock()
	defer s.mu.Unlock()
	if existing, ok := s.cur.bySet[key]; ok {
		return existing, nil
	}
	if existing, ok := s.old.bySet[key]; ok {
		return existing, nil
	}
	id, end := s.next, max(s.nextOffset, 1)
	if err := s.checkLimits(end, len(sorted)); err != nil {
		return InvalidMultiXactId, err
	}
	// The records come before the change of any page that has the id.
	if err := s.logCreate(id, end, sorted); err != nil {
		return InvalidMultiXactId, err
	}
	if s.files != nil {
		var err error
		if !s.trimmed {
			if err = s.files.trim(id); err != nil {
				return InvalidMultiXactId, fmt.Errorf("could not write pg_multixact: %w", err)
			}
			s.trimmed = true
		}
		if end, err = s.files.record(id, end, sorted); err != nil {
			return InvalidMultiXactId, fmt.Errorf("could not write MultiXactId %d to pg_multixact: %w", id, err)
		}
	}
	s.nextOffset = end
	s.setNext(nextMulti(id))
	s.remember(id, sorted)
	return id, nil
}

// Expand adds a member to a pre-existing MultiXactId, returning a (usually new)
// MultiXactId. Mirrors MultiXactIdExpand (multixact.c:483):
//
//   - If add is already a member with the same status, multi is returned as-is.
//   - Otherwise a NEW MultiXactId is created (existing ids are never mutated)
//     from the surviving old members plus add. A member survives if it is still
//     in progress, or it is a *committed* updater (an aborted update is dropped;
//     keeping a second updater would violate the single-updater invariant).
//   - If multi has no resolvable members (the obsolete case — every member
//     stopped running between the caller's check and now), a singleton MultiXact
//     of just add is created.
//
// add's xid must be valid; multi must not be InvalidMultiXactId.
func (s *Store) Expand(multi MultiXactId, add Member, live Liveness) (MultiXactId, error) {
	if multi == InvalidMultiXactId {
		return InvalidMultiXactId, errors.New("multixact: Expand of InvalidMultiXactId")
	}
	if add.Xid == storage.InvalidTransactionID {
		return InvalidMultiXactId, errors.New("multixact: Expand with an invalid xid")
	}
	if !add.Status.Valid() {
		return InvalidMultiXactId, fmt.Errorf("multixact: Expand with an invalid status %d", add.Status)
	}

	members, ok := s.Members(multi)
	if !ok || len(members) == 0 {
		// Obsolete: create a singleton (multixact.c:509-527).
		return s.CreateFromMembers([]Member{add})
	}

	// Already a member with the same status: nothing to do (multixact.c:533-543).
	for _, m := range members {
		if m.Xid == add.Xid && m.Status == add.Status {
			return multi, nil
		}
	}

	// Keep members still of interest (multixact.c:561-570).
	survivors := make([]Member, 0, len(members)+1)
	for _, m := range members {
		if live.isInProgress(m.Xid) || (m.Status.IsUpdate() && live.didCommit(m.Xid)) {
			survivors = append(survivors, m)
		}
	}
	survivors = append(survivors, add)
	return s.CreateFromMembers(survivors)
}

// sortedMembers returns a copy of members sorted by (xid, status). Mirrors
// mxactMemberComparator (multixact.c:1652): a plain ascending order (XID
// wraparound order is deliberately NOT used — it violates the triangle
// inequality, breaking qsort). The canonical order makes set comparison a byte
// compare (setKey).
func sortedMembers(members []Member) []Member {
	out := make([]Member, len(members))
	copy(out, members)
	sort.Slice(out, func(i, j int) bool {
		if out[i].Xid != out[j].Xid {
			return out[i].Xid < out[j].Xid
		}
		return out[i].Status < out[j].Status
	})
	return out
}

// setKey encodes an already-sorted member set into a canonical string key so two
// identical sets hash to the same MultiXactId (the mXactCacheGetBySet memcmp on
// the sorted array, multixact.c:1704). Five bytes per member: xid (uint32 LE) +
// status (uint8).
func setKey(sorted []Member) string {
	var b strings.Builder
	b.Grow(len(sorted) * 5)
	var buf [5]byte
	for _, m := range sorted {
		binary.LittleEndian.PutUint32(buf[:4], uint32(m.Xid))
		buf[4] = byte(m.Status)
		b.Write(buf[:])
	}
	return b.String()
}
