package multixact

import (
	"fmt"
	"log/slog"
)

// Counters is what a checkpoint records.
type Counters struct {
	Next       MultiXactId
	NextOffset uint32
	// Oldest is the oldest multi that a table can still have, and OldestDB the
	// database with that table.
	Oldest   MultiXactId
	OldestDB uint32
}

// WraparoundError says that a new multi would come too near to Oldest: its id, or
// if Members is set the place for that many members, of which Left are free.
type WraparoundError struct {
	OldestDB      uint32
	Members, Left uint32
}

func (e *WraparoundError) Error() string {
	if e.Members != 0 {
		return `multixact "members" limit exceeded`
	}
	return fmt.Sprintf("database is not accepting commands that assign new MultiXactIds to avoid wraparound data loss in database with OID %d", e.OldestDB)
}

// limits are the bounds of the counters (SetMultiXactIdLimit and
// SetOffsetVacuumLimit).
type limits struct {
	set        bool
	warn, stop MultiXactId
	// offsetStop is not known if the files do not have the oldest multi.
	offsetKnown  bool
	oldestOffset uint32
	offsetStop   uint32
}

// checkLimits says whether a multi with n members can be made at offset. The
// caller holds mu.
func (s *Store) checkLimits(offset uint32, n int) error {
	if s.oldest == InvalidMultiXactId {
		return nil
	}
	if !s.limits.set {
		if err := s.setLimits(); err != nil {
			return err
		}
	}
	if !Precedes(s.next, s.limits.stop) {
		return &WraparoundError{OldestDB: s.oldestDB}
	}
	if !Precedes(s.next, s.limits.warn) && uint32(s.next)%1000000 == 0 {
		slog.Warn("the database must be vacuumed to avoid wraparound of MultiXactIds", "oid", s.oldestDB, "left", uint32(s.limits.stop-s.next))
	}
	if s.limits.offsetKnown && offsetWouldWrap(s.limits.offsetStop, offset, uint32(n)) {
		return &WraparoundError{OldestDB: s.oldestDB, Members: uint32(n), Left: s.limits.offsetStop - offset - 1}
	}
	return nil
}

func (s *Store) setLimits() error {
	back := func(m MultiXactId, n uint32) MultiXactId {
		if m -= MultiXactId(n); m < FirstMultiXactId {
			m -= FirstMultiXactId
		}
		return m
	}
	wrap := s.oldest + ^MultiXactId(0)>>1
	if wrap < FirstMultiXactId {
		wrap += FirstMultiXactId
	}
	l := limits{set: true, warn: back(wrap, 40000000), stop: back(wrap, 3000000)}
	oldestOffset := max(s.nextOffset, 1)
	if s.oldest != s.next {
		oldestOffset = 0
		if s.files != nil {
			var err error
			if oldestOffset, err = s.files.start(s.oldest); err != nil {
				return fmt.Errorf("could not read pg_multixact: %w", err)
			}
		}
	}
	if l.offsetKnown, l.oldestOffset = oldestOffset != 0, oldestOffset; l.offsetKnown {
		l.offsetStop = oldestOffset - oldestOffset%membersPerSegment - membersPerSegment
	} else {
		slog.Info("MultiXact member wraparound protections are disabled because the oldest checkpointed MultiXact does not exist on disk", "multi", s.oldest)
	}
	s.limits = l
	return nil
}

// FreezeMaxAge is MultiXactMemberFreezeThreshold: the age from that on multis have
// to be frozen, which is maxAge, or less if the members need much of their space.
func (s *Store) FreezeMaxAge(maxAge int64) int64 {
	const all = uint32(1<<32 - 1)
	const safe, danger = all / 2, all - all/4
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.oldest == InvalidMultiXactId {
		return maxAge
	}
	if !s.limits.set {
		if err := s.setLimits(); err != nil {
			return 0 // the worst
		}
	}
	if !s.limits.offsetKnown {
		return 0
	}
	members := max(s.nextOffset, 1) - s.limits.oldestOffset // 0 before the first multi
	if members <= safe {
		return maxAge
	}
	multis := int64(uint32(s.next - s.oldest))
	victims := int64(float64(multis) * float64(members-safe) / float64(danger-safe))
	return min(max(multis-victims, 0), maxAge)
}

func (f *files) start(multi MultiXactId) (uint32, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.offset(multi)
}

// offsetWouldWrap is MultiXactOffsetWouldWrap: distance members from start reach
// boundary.
func offsetWouldWrap(boundary, start, distance uint32) bool {
	finish := start + distance
	if finish < start {
		finish++ // offset 0 is not used
	}
	if start < boundary {
		return finish >= boundary || finish < start
	}
	return finish >= boundary && finish < start
}
