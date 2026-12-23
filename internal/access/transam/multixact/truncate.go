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

// precedes is MultiXactIdPrecedes.
func precedes(a, b MultiXactId) bool { return int32(a-b) < 0 }

// offsetsPagePrecedes is MultiXactOffsetPagePrecedes.
func offsetsPagePrecedes(page1, page2 uint32) bool {
	m1 := MultiXactId(page1*offsetsPerPage) + FirstMultiXactId + 1
	m2 := MultiXactId(page2*offsetsPerPage) + FirstMultiXactId + 1
	return precedes(m1, m2) && precedes(m1, m2+offsetsPerPage-1)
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
