package executor

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/goopg/goopg/internal/executor/hashsize"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/utils/activity"
)

// tupleStore keeps rows by their number, as tuplestore.c does: the first ones, up to
// work_mem, in memory and the others in one file. Any number of readers read it, each
// at its own place, while rows are added.
type tupleStore struct {
	ctx   *Context
	limit int64 // work_mem in bytes; <= 0 means unlimited
	stat  *storageStat
	own   storageStat // stat of a store that no plan node reports

	mem   []storedRow
	base  int // the number of mem[0]
	freed int // rows at the start of mem that trim gave up
	bytes int64
	count int // of all rows ever added

	w     *spillWriter
	size  int64   // of the file
	first int     // the number of the first row in the file
	index []int64 // where each storeIndexStep'th row of the file starts
	dirty bool    // rows were written since the last Flush
	ended bool    // nobody may read a transition table any more
}

type storedRow struct {
	row  Row
	size int64
}

const storeIndexStep = 64

// storageStat is what tuplestore_get_stats reports, over all rows that the stores of
// one plan node have held. It is 0 as long as there was no row.
type storageStat struct {
	used int64
	disk bool
}

// storageOverhead is the array of pointers with which tuplestore_begin_common starts.
const storageOverhead = 16*1024 + 16

func (st *storageStat) add(used int64, disk bool) {
	if !disk {
		used += storageOverhead
	}
	st.used = max(st.used, used)
	st.disk = st.disk || disk
}

// line is show_storage_info of explain.c.
func (st *storageStat) line() string {
	where := "Memory"
	if st.disk {
		where = "Disk"
	}
	return fmt.Sprintf("Storage: %s  Maximum Storage: %dkB", where, (st.used+1023)/1024)
}

// storageStat returns the place where a store of node n reports its size. which tells
// the stores of one node apart.
func (c *Context) storageStat(n optimizer.Node, which int) *storageStat {
	if c == nil {
		return &storageStat{}
	}
	if c.StorageStats == nil {
		c.StorageStats = make(map[optimizer.Node]*[2]storageStat)
	}
	st := c.StorageStats[n]
	if st == nil {
		st = new([2]storageStat)
		c.StorageStats[n] = st
	}
	return &st[which]
}

// cteStorage is storageStat for the WITH query with the given key.
func (c *Context) cteStorage(key string) *storageStat {
	if c.CTEStorage == nil {
		c.CTEStorage = make(map[string]*storageStat)
	}
	st := c.CTEStorage[key]
	if st == nil {
		st = &storageStat{}
		c.CTEStorage[key] = st
	}
	return st
}

// reset empties the store for ctx, reporting to stat if that is not nil.
func (s *tupleStore) reset(ctx *Context, stat *storageStat) {
	s.close()
	s.ctx, s.limit, s.stat = ctx, 0, stat
	if ctx != nil {
		s.limit = ctx.limits().WorkMem
	}
	if stat == nil {
		s.stat = &s.own
	}
}

// clear empties the store but keeps the memory of its list.
func (s *tupleStore) clear() {
	mem := s.mem
	clear(mem)
	s.close()
	if cap(mem) <= 1024 {
		s.mem = mem[:0]
	}
}

// append adds a row, which must own its bytes and not change its size afterwards.
func (s *tupleStore) append(row Row) error {
	s.count++
	size := estimatedRowBytes(row) + hashsize.RowSliceBytes
	// One row is always kept, so that each limit makes progress.
	if s.w == nil && (s.limit <= 0 || s.freed == len(s.mem) || s.bytes+size <= s.limit) {
		if len(s.mem) == cap(s.mem) && s.freed > len(s.mem)/2 {
			n := copy(s.mem, s.mem[s.freed:])
			clear(s.mem[n:])
			s.mem, s.base, s.freed = s.mem[:n], s.base+s.freed, 0
		}
		s.mem = append(s.mem, storedRow{row, size})
		s.bytes += size
		if s.bytes+storageOverhead > s.stat.used {
			s.stat.add(s.bytes, false)
		}
		return nil
	}
	if s.w == nil {
		w, err := newSpillWriter(s.ctx)
		if err != nil {
			return err
		}
		s.w, s.size, s.first, s.index = w, 0, s.count-1, s.index[:0]
	}
	if (s.count-1-s.first)%storeIndexStep == 0 {
		s.index = append(s.index, s.size)
	}
	if err := s.w.WriteRow(row); err != nil {
		return err
	}
	s.size += int64(len(s.w.lenBuf) + len(s.w.buf))
	s.dirty = true
	s.stat.add(s.bytes+s.size, true)
	return nil
}

// appendValue adds the value of a function whose result has one column.
func (s *tupleStore) appendValue(d Datum) error { return s.append(Row{d.MaterializeArena()}) }

// onDisk tells whether rows went to the file; further ones do too.
func (s *tupleStore) onDisk() bool { return s.w != nil }

// trim gives up the rows in memory before number to.
func (s *tupleStore) trim(to int) {
	for s.freed < len(s.mem) && s.base+s.freed < to {
		e := &s.mem[s.freed]
		s.bytes -= e.size
		*e = storedRow{}
		s.freed++
	}
	if s.freed == len(s.mem) && s.w == nil {
		s.mem, s.base, s.freed = s.mem[:0], s.base+s.freed, 0
	}
}

// close gives up the rows and removes the file.
func (s *tupleStore) close() {
	s.mem, s.base, s.freed, s.bytes, s.count = nil, 0, 0, 0, 0
	if s.w != nil {
		s.w.Close()
		s.ctx.removeSpillFile(s.w.Path())
		s.w = nil
	}
	s.dirty = false
}

// tupleReader is a place in a tupleStore. Reading on from it is cheap, also after a
// row was read again; a jump costs at most storeIndexStep rows. The zero value is a
// reader of any store.
type tupleReader struct {
	next int // the number of the row that r reads next
	last int // the number of row
	row  Row
	from storeFile
	r    *spillReader
}

// storeFile reads the file of the store, which stays open for its writer.
type storeFile struct {
	f   *os.File
	off int64
}

func (f *storeFile) Read(p []byte) (int, error) {
	n, err := f.f.ReadAt(p, f.off)
	f.off += int64(n)
	if n > 0 && err == io.EOF {
		err = nil
	}
	return n, err
}

// at returns row number i, which must be there and not trimmed. It stays valid.
func (s *tupleStore) at(r *tupleReader, i int) (Row, error) {
	if k := i - s.base; k < len(s.mem) {
		if k < s.freed {
			return nil, fmt.Errorf("internal error: row %d of a tuplestore was given up", i)
		}
		return s.mem[k].row, nil
	}
	return s.fromFile(r, i)
}

func (s *tupleStore) fromFile(r *tupleReader, i int) (Row, error) {
	if s.w == nil || i >= s.count {
		return nil, fmt.Errorf("internal error: row %d of a tuplestore of %d rows", i, s.count)
	}
	if r.r == nil {
		r.r = &spillReader{br: bufio.NewReaderSize(&r.from, hashsize.FileBufferBytes)}
		if reg, procNum, ok := activity.LookupCurrentGoroutine(); ok {
			r.r.reg, r.r.procNum, r.r.hasReg = reg, procNum, true
		}
	}
	if r.from.f != s.w.f { // another store, or it was filled again
		r.from.f, r.next, r.last, r.row = s.w.f, -1, -1, nil
	}
	if r.last == i {
		return r.row, nil
	}
	if s.dirty {
		if err := s.w.Flush(); err != nil {
			return nil, err
		}
		s.dirty = false
	}
	k := i - s.first
	if r.next < 0 || i < r.next || i-r.next > storeIndexStep {
		r.next = s.first + k - k%storeIndexStep
		r.from.off = s.index[k/storeIndexStep]
		r.r.br.Reset(&r.from)
	}
	for ; ; r.next++ {
		data, err := r.r.readFrame()
		if err == nil && r.next == i {
			r.row, err = decodeRowPayload(data, nil)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = fmt.Errorf("internal error: the file of a tuplestore ended at row %d of %d", r.next, s.count)
			}
			r.next = -1
			return nil, err
		}
		if r.next == i {
			r.next++
			r.last = i
			return r.row, nil
		}
	}
}
