package multixact

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"

	"github.com/goopg/goopg/internal/common/fileperm"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/storage/file"
)

// The layout of pg_multixact (multixact.c). offsets has for each multi the
// position of its first member, members has groups of four flag bytes and four
// xids.
const (
	pagesPerSegment = 32 // SLRU_PAGES_PER_SEGMENT
	offsetsPerPage  = storage.BlockSize / 4
	membersPerGroup = 4
	groupSize       = membersPerGroup + 4*membersPerGroup
	groupsPerPage   = storage.BlockSize / groupSize
	membersPerPage  = groupsPerPage * membersPerGroup
)

// slru is one of the two directories. It writes through: a multi is in the files
// before a heap page can have it. sync makes the files durable, at a checkpoint.
type slru struct {
	dir     string
	dirty   map[string]struct{}
	newFile bool
}

func openSLRU(dir string) (*slru, error) {
	if err := os.MkdirAll(dir, fileperm.Dir()); err != nil {
		return nil, err
	}
	return &slru{dir: dir, dirty: map[string]struct{}{}}, nil
}

func (s *slru) locate(page uint32) (path string, pos int64) {
	return filepath.Join(s.dir, fmt.Sprintf("%04X", page/pagesPerSegment)), int64(page%pagesPerSegment) * storage.BlockSize
}

// read gives zeros for what is not there.
func (s *slru) read(page uint32, off int, buf []byte) error {
	clear(buf)
	path, pos := s.locate(page)
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.ReadAt(buf, pos+int64(off)); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

// write extends the file to whole pages, as PostgreSQL expects it.
func (s *slru) write(page uint32, off int, buf []byte) error {
	path, pos := s.locate(page)
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, fileperm.File())
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if fi.Size() == 0 {
		s.newFile = true
	}
	s.dirty[path] = struct{}{}
	if end := pos + storage.BlockSize; fi.Size() < end {
		if err := f.Truncate(end); err != nil {
			return err
		}
	}
	_, err = f.WriteAt(buf, pos+int64(off))
	return err
}

func (s *slru) sync() error {
	fsync := func(path string) error {
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		return file.Sync(f)
	}
	for path := range s.dirty {
		if err := fsync(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		delete(s.dirty, path)
	}
	if s.newFile {
		if err := fsync(s.dir); err != nil {
			return err
		}
		s.newFile = false
	}
	return nil
}

// files is pg_multixact. Redo and the Store use the same one, so that a
// checkpoint makes durable what either has written.
type files struct {
	mu               sync.Mutex
	offsets, members *slru

	// The counters after the last record of redo.
	next       MultiXactId
	nextOffset uint32
	oldest     MultiXactId
	oldestDB   uint32

	// WAL of older servers (see Redo): the offsets page that the last record
	// zeroed, and the one that a new multi had to make instead.
	zeroed, made int64
}

var open = struct {
	sync.Mutex
	m map[string]*files
}{m: map[string]*files{}}

// filesOf returns the pg_multixact of the data directory dir.
func filesOf(dir string) (*files, error) {
	dir = filepath.Clean(dir)
	open.Lock()
	defer open.Unlock()
	if f := open.m[dir]; f != nil {
		return f, nil
	}
	offsets, err := openSLRU(filepath.Join(dir, "pg_multixact", "offsets"))
	if err != nil {
		return nil, err
	}
	members, err := openSLRU(filepath.Join(dir, "pg_multixact", "members"))
	if err != nil {
		return nil, err
	}
	f := &files{offsets: offsets, members: members, zeroed: -1, made: -1}
	open.m[dir] = f
	return f, nil
}

func (f *files) sync() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.members.sync(); err != nil {
		return err
	}
	return f.offsets.sync()
}

func nextMulti(multi MultiXactId) MultiXactId {
	return max(multi+1, FirstMultiXactId)
}

func (f *files) offset(multi MultiXactId) (uint32, error) {
	var b [4]byte
	err := f.offsets.read(uint32(multi)/offsetsPerPage, int(uint32(multi)%offsetsPerPage)*4, b[:])
	return binary.LittleEndian.Uint32(b[:]), err
}

func (f *files) setOffset(multi MultiXactId, offset uint32) error {
	page, entry := uint32(multi)/offsetsPerPage, int(uint32(multi)%offsetsPerPage)
	b := binary.LittleEndian.AppendUint32(nil, offset)
	if entry == 0 || multi == FirstMultiXactId {
		// The page is new. Open would take for multis what an earlier use left
		// there.
		b = append(b, make([]byte, storage.BlockSize-(entry+1)*4)...)
	}
	return f.offsets.write(page, entry*4, b)
}

// trim clears the page after next (TrimMultiXact), for the same reason.
func (f *files) trim(next MultiXactId) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	page, entry := uint32(next)/offsetsPerPage, int(uint32(next)%offsetsPerPage)
	if entry == offsetsPerPage-1 {
		return nil
	}
	return f.offsets.write(page, (entry+1)*4, make([]byte, storage.BlockSize-(entry+1)*4))
}

// eachPage calls fn for every page that has some of the n members from offset:
// first is the index of the page's first one, group its group, and buf is for
// their groups.
func eachPage(offset uint32, n int, fn func(page uint32, group, first int, slots []int, buf []byte) error) error {
	for i := 0; i < n; {
		at := offset + uint32(i)
		page, inPage := at/membersPerPage, int(at%membersPerPage)
		count := min(n-i, membersPerPage-inPage)
		if left := ^uint32(0) - at; uint32(count-1) > left {
			count = int(left) + 1 // the offsets start again in the middle of the last page
		}
		group := inPage / membersPerGroup
		slots := make([]int, count)
		for k := range slots {
			slots[k] = inPage + k - group*membersPerGroup
		}
		buf := make([]byte, (slots[count-1]/membersPerGroup+1)*groupSize)
		if err := fn(page, group, i, slots, buf); err != nil {
			return err
		}
		i += count
	}
	return nil
}

// place gives the positions of a member's flags and xid in buf.
func place(slot int) (flags, xid int) {
	base := slot / membersPerGroup * groupSize
	k := slot % membersPerGroup
	return base + k, base + membersPerGroup + 4*k
}

// record is RecordNewMultiXact, with the members first: a multi whose end is
// known is complete. It returns the offset after the last member.
func (f *files) record(multi MultiXactId, offset uint32, members []Member) (end uint32, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	err = eachPage(offset, len(members), func(page uint32, group, first int, slots []int, buf []byte) error {
		if err := f.members.read(page, group*groupSize, buf); err != nil {
			return err
		}
		for k, slot := range slots {
			flags, xid := place(slot)
			buf[flags] = byte(members[first+k].Status)
			binary.LittleEndian.PutUint32(buf[xid:], uint32(members[first+k].Xid))
		}
		return f.members.write(page, group*groupSize, buf)
	})
	if err != nil {
		return 0, err
	}
	end = max(offset+uint32(len(members)), 1) // 0 means "not set"
	if err := f.setOffset(multi, offset); err != nil {
		return 0, err
	}
	return end, f.setOffset(nextMulti(multi), end)
}

// errUnknown: the files do not have the multi.
var errUnknown = errors.New("multixact: unknown MultiXactId")

// lookup is GetMultiXactIdMembers.
func (f *files) lookup(multi MultiXactId) ([]Member, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	offset, err := f.offset(multi)
	if err != nil {
		return nil, err
	}
	end, err := f.offset(nextMulti(multi))
	if err != nil {
		return nil, err
	}
	n := end - offset
	if offset == 0 || end == 0 || n == 0 || n > 1<<24 {
		return nil, errUnknown
	}
	out := make([]Member, 0, n)
	err = eachPage(offset, int(n), func(page uint32, group, first int, slots []int, buf []byte) error {
		if err := f.members.read(page, group*groupSize, buf); err != nil {
			return err
		}
		for k, slot := range slots {
			flags, xid := place(slot)
			m := Member{Xid: storage.TransactionID(binary.LittleEndian.Uint32(buf[xid:])), Status: Status(buf[flags])}
			if m.Xid == storage.InvalidTransactionID {
				if offset+uint32(first+k) == 0 {
					continue // the last multi before the wraparound ended here
				}
				return errUnknown
			}
			if !m.Status.Valid() {
				return errUnknown
			}
			out = append(out, m)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Open returns the store of the data directory dir. from is from pg_control; redo
// moves it on (CatchUp).
func Open(dir string, from Counters) (*Store, error) {
	f, err := filesOf(dir)
	if err != nil {
		return nil, fmt.Errorf("multixact: %w", err)
	}
	s := NewStoreAt(from.Next)
	s.files = f
	s.nextOffset, s.oldest, s.oldestDB = from.NextOffset, max(from.Oldest, FirstMultiXactId), max(from.OldestDB, 1)
	return s, nil
}

// CatchUp takes over the counters from redo when recovery ends. With scan it also
// looks into the files, for a directory of a goopg that wrote them but no WAL
// records. Else what the files have after the last record is not used: a standby
// does not have it.
func (s *Store) CatchUp(scan bool) error {
	if s.files == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.files.mu.Lock()
	defer s.files.mu.Unlock()
	s.trimmed = false
	if f := s.files; f.next != InvalidMultiXactId && int32(f.next-s.next) > 0 {
		s.nextOffset = f.nextOffset
		s.setNext(f.next)
	}
	if f := s.files; f.oldest != InvalidMultiXactId && Precedes(s.oldest, f.oldest) {
		s.oldest, s.oldestDB = f.oldest, f.oldestDB
	}
	s.limits = limits{}
	if !scan {
		return nil
	}
	for {
		end, err := s.files.offset(nextMulti(s.next))
		if err != nil {
			return fmt.Errorf("multixact: %w", err)
		}
		if end == 0 {
			return nil
		}
		s.nextOffset = end
		s.setNext(nextMulti(s.next))
	}
}

// Sync makes the multis durable that were made before it (CheckPointMultiXact).
func (s *Store) Sync() error {
	if s.files == nil {
		return nil
	}
	return s.files.sync()
}
