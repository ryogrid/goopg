package multixact

import (
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"

	"github.com/goopg/goopg/internal/storage"
)

// The records of RM_MULTIXACT_ID (multixact.h).
const (
	RecordZeroOffsetsPage uint8 = 0x00
	RecordZeroMembersPage uint8 = 0x10
	RecordCreate          uint8 = 0x20
	RecordTruncate        uint8 = 0x30
)

// ErrUnknownRecord: PostgreSQL has no such record.
var ErrUnknownRecord = errors.New("multixact: unknown record type")

// SetWAL gives the store the function that writes a record. Before that, and in
// recovery, it writes none.
func (s *Store) SetWAL(logRecord func(info uint8, data []byte) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.logRecord = logRecord
}

// logCreate writes the records of a new multi in the order of
// GetNewMultiXactId: the new offsets page if the next multi is the first of one,
// the new members pages, and the multi itself.
func (s *Store) logCreate(multi MultiXactId, offset uint32, members []Member) error {
	if s.logRecord == nil {
		return nil
	}
	zero := func(info uint8, page uint32) error {
		return s.logRecord(info, binary.LittleEndian.AppendUint64(nil, uint64(page)))
	}
	if next := uint32(multi) + 1; next%offsetsPerPage == 0 {
		if err := zero(RecordZeroOffsetsPage, next/offsetsPerPage); err != nil {
			return err
		}
	}
	err := eachPage(offset, len(members), func(page uint32, group, _ int, slots []int, _ []byte) error {
		// Offset 0 is never used, so 1 is the first of its page.
		if group == 0 && slots[0] == 0 || offset == 1 && page == 0 {
			return zero(RecordZeroMembersPage, page)
		}
		return nil
	})
	if err != nil {
		return err
	}
	data := binary.LittleEndian.AppendUint32(nil, uint32(multi))
	data = binary.LittleEndian.AppendUint32(data, offset)
	data = binary.LittleEndian.AppendUint32(data, uint32(len(members)))
	for _, m := range members {
		data = binary.LittleEndian.AppendUint32(data, uint32(m.Xid))
		data = binary.LittleEndian.AppendUint32(data, uint32(m.Status))
	}
	return s.logRecord(RecordCreate, data)
}

// Redo is multixact_redo for the data directory dir.
func Redo(dir string, info uint8, data []byte) error {
	f, err := filesOf(dir)
	if err != nil {
		return fmt.Errorf("multixact: %w", err)
	}
	le := binary.LittleEndian
	switch info {
	case RecordZeroOffsetsPage, RecordZeroMembersPage:
		if len(data) < 8 {
			return fmt.Errorf("multixact: zero page record of %d bytes", len(data))
		}
		page := int64(le.Uint64(data))
		if page < 0 || page > int64(^uint32(0)/offsetsPerPage) && info == RecordZeroOffsetsPage || page > int64(^uint32(0)/membersPerPage) {
			return fmt.Errorf("multixact: zero page record for page %d", page)
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		zeros := make([]byte, storage.BlockSize)
		if info == RecordZeroMembersPage {
			return f.members.write(uint32(page), 0, zeros)
		}
		// Older servers wrote this record after the multi before the page, whose
		// end is on the page already.
		skip := f.made == page
		f.zeroed, f.made = page, -1
		if skip {
			return nil
		}
		return f.offsets.write(uint32(page), 0, zeros)
	case RecordCreate:
		if len(data) < 12 {
			return fmt.Errorf("multixact: create record of %d bytes", len(data))
		}
		multi, offset, n := le.Uint32(data), le.Uint32(data[4:]), le.Uint32(data[8:])
		data = data[12:]
		if uint64(len(data)) < 8*uint64(n) || n == 0 || multi == uint32(InvalidMultiXactId) {
			return fmt.Errorf("multixact: create record of MultiXactId %d with %d members in %d bytes", multi, int32(n), len(data))
		}
		members := make([]Member, n)
		for i := range members {
			status := le.Uint32(data[8*i+4:])
			if status > uint32(StatusUpdate) {
				return fmt.Errorf("multixact: create record of MultiXactId %d with status %d", multi, status)
			}
			members[i] = Member{Xid: storage.TransactionID(le.Uint32(data[8*i:])), Status: Status(status)}
		}
		end, err := f.record(MultiXactId(multi), offset, members)
		if err != nil {
			return fmt.Errorf("multixact: %w", err)
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if next := nextMulti(MultiXactId(multi)); f.next == InvalidMultiXactId || int32(next-f.next) > 0 {
			f.next, f.nextOffset = next, end
		}
		if f.made >= 0 {
			slog.Info("expected to see an XLOG_MULTIXACT_ZERO_OFF_PAGE record for a page that was implicitly initialized earlier", "page", f.made)
			f.made = -1
		}
		if next := multi + 1; next%offsetsPerPage == 0 && f.zeroed != int64(next/offsetsPerPage) {
			f.made = int64(next / offsetsPerPage)
		}
		return nil
	case RecordTruncate:
		t, err := decodeTruncation(data)
		if err != nil {
			return err
		}
		f.mu.Lock()
		f.oldest, f.oldestDB = t.end, t.oldestDB
		latest := uint32(f.next) / offsetsPerPage
		if f.next == InvalidMultiXactId { // none since redo began
			latest = uint32(t.end) / offsetsPerPage
		}
		f.mu.Unlock()
		if err := f.truncate(t, latest); err != nil {
			return fmt.Errorf("multixact: %w", err)
		}
		return nil
	}
	return ErrUnknownRecord
}
