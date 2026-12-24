package multixact

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
)

const membersPerSegment = membersPerPage * pagesPerSegment

// Precedes is MultiXactIdPrecedes.
func Precedes(a, b MultiXactId) bool { return int32(a-b) < 0 }

// offsetsPagePrecedes is MultiXactOffsetPagePrecedes.
func offsetsPagePrecedes(page1, page2 uint32) bool {
	m1 := MultiXactId(page1*offsetsPerPage) + FirstMultiXactId + 1
	m2 := MultiXactId(page2*offsetsPerPage) + FirstMultiXactId + 1
	return Precedes(m1, m2) && Precedes(m1, m2+offsetsPerPage-1)
}

func (s *slru) segments() (segs []uint32, err error) {
	ents, err := os.ReadDir(s.dir)
	for _, e := range ents {
		if n, perr := strconv.ParseUint(e.Name(), 16, 32); perr == nil {
			segs = append(segs, uint32(n))
		}
	}
	return segs, err
}

func (s *slru) removeSegment(seg uint32) error {
	path := filepath.Join(s.dir, fmt.Sprintf("%04X", seg))
	delete(s.dirty, path)
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// truncation is xl_multixact_truncate: the multis from start to end, without it,
// and their members are not needed any more.
type truncation struct {
	oldestDB               uint32
	start, end             MultiXactId
	startMember, endMember uint32
}

func (t truncation) encode() []byte {
	var b []byte
	for _, v := range []uint32{t.oldestDB, uint32(t.start), uint32(t.end), t.startMember, t.endMember} {
		b = binary.LittleEndian.AppendUint32(b, v)
	}
	return b
}

func decodeTruncation(data []byte) (truncation, error) {
	if len(data) < 20 {
		return truncation{}, fmt.Errorf("multixact: truncate record of %d bytes", len(data))
	}
	v := func(i int) uint32 { return binary.LittleEndian.Uint32(data[4*i:]) }
	return truncation{oldestDB: v(0), start: MultiXactId(v(1)), end: MultiXactId(v(2)), startMember: v(3), endMember: v(4)}, nil
}

// truncate removes the segments that t makes superfluous: PerformMembersTruncation
// and PerformOffsetsTruncation. latest is the offsets page in use.
func (f *files) truncate(t truncation, latest uint32) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	const lastSegment = ^uint32(0) / membersPerSegment
	for seg := t.startMember / membersPerSegment; seg != t.endMember/membersPerSegment; {
		if err := f.members.removeSegment(seg); err != nil {
			return err
		}
		if seg++; seg > lastSegment {
			seg = 0
		}
	}
	// One back, or the page may not exist yet.
	before := t.end - 1
	if before < FirstMultiXactId {
		before = ^MultiXactId(0)
	}
	cutoff := uint32(before) / offsetsPerPage
	if offsetsPagePrecedes(latest, cutoff) {
		slog.Info("could not truncate directory: apparent wraparound", "dir", f.offsets.dir)
		return nil
	}
	segs, err := f.offsets.segments()
	if err != nil {
		return err
	}
	for _, seg := range segs {
		first := seg * pagesPerSegment
		if offsetsPagePrecedes(first, cutoff) && offsetsPagePrecedes(first+pagesPerSegment-1, cutoff) {
			if err := f.offsets.removeSegment(seg); err != nil {
				return err
			}
		}
	}
	return nil
}

// Truncate is TruncateMultiXact and SetMultiXactIdLimit: no table has a multi
// before oldest any more, and nothing that runs has read one from it. The oldest
// one left can be in the database db. A checkpoint must not start meanwhile.
func (s *Store) Truncate(oldest MultiXactId, db uint32) error {
	s.mu.Lock()
	from, next, nextOffset, logRecord := s.oldest, s.next, s.nextOffset, s.logRecord
	if s.files == nil || from == InvalidMultiXactId || !Precedes(from, oldest) || Precedes(next, oldest) {
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()
	t, ok, err := s.files.truncationTo(from, oldest, next, nextOffset)
	if err != nil {
		return fmt.Errorf("could not read pg_multixact: %w", err)
	}
	t.oldestDB = db
	if ok && logRecord != nil {
		if err := logRecord(RecordTruncate, t.encode()); err != nil {
			return err
		}
	}
	s.mu.Lock()
	s.oldest, s.oldestDB, s.limits = oldest, db, limits{}
	s.mu.Unlock()
	if !ok {
		return nil
	}
	return s.files.truncate(t, uint32(next)/offsetsPerPage)
}

// truncationTo finds the members of the multis from from to to. ok is false if
// that cannot be done, or if there is nothing to remove.
func (f *files) truncationTo(from, to, next MultiXactId, nextOffset uint32) (t truncation, ok bool, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t = truncation{start: from, end: to}
	segs, err := f.offsets.segments()
	if err != nil || len(segs) == 0 {
		return t, false, err
	}
	first := segs[0] * pagesPerSegment
	for _, seg := range segs[1:] {
		if page := seg * pagesPerSegment; offsetsPagePrecedes(page, first) {
			first = page
		}
	}
	if earliest := max(MultiXactId(first*offsetsPerPage), FirstMultiXactId); Precedes(from, earliest) {
		return t, false, nil
	}
	if t.startMember, err = f.offset(from); err != nil {
		return t, false, err
	}
	if t.startMember == 0 {
		slog.Info("oldest MultiXact not found, skipping truncation", "multi", from)
		return t, false, nil
	}
	if t.endMember = nextOffset; to != next {
		if t.endMember, err = f.offset(to); err != nil {
			return t, false, err
		}
	}
	if t.endMember == 0 {
		slog.Info("cannot truncate up to MultiXact because it has invalid offset, skipping truncation", "multi", to)
		return t, false, nil
	}
	return t, true, nil
}
