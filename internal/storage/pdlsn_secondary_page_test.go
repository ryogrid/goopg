package storage

import (
	"errors"
	"testing"
	"time"
)

// newChangePool returns a pool with n pinned, initialised and locked pages of
// one relation, and a counter that hands out record LSNs.
func newChangePool(t *testing.T, checksums bool, n int) (*Pool, []*Slot, *LSN, *int) {
	t.Helper()
	mgr := NewManager(ManagerConfig{DataDir: t.TempDir(), ChecksumsEnabled: checksums})
	t.Cleanup(func() { mgr.Close() })
	lsn, separate := LSN(100), 0
	image := func(RelFileNode, BlockNumber, Page) (LSN, error) {
		separate++
		lsn += 10
		return lsn, nil
	}
	pool, err := NewPool(mgr, PoolConfig{Slots: 8, LogPageImage: image, LogHintPageImage: image, FullPageWrites: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Close() })
	rel := RelFileNode{DBOid: 16384, RelOid: 626, Fork: MainFork}
	slots := make([]*Slot, n)
	for i := range slots {
		s, _, err := pool.PinNew(rel)
		if err != nil {
			t.Fatal(err)
		}
		s.Lock()
		if err := InitPage(s.Page()); err != nil {
			t.Fatal(err)
		}
		slots[i] = s
	}
	t.Cleanup(func() {
		for _, s := range slots {
			s.Unlock()
			pool.Unpin(s)
		}
	})
	return pool, slots, &lsn, &separate
}

// TestLogChangeDecidesPerPage pins XLogRecordAssemble's rule for a record that
// registers several pages: each page on its first change since the redo pointer
// goes into the record itself, a page redo rebuilds never does, no separate
// image record is written, and every page ends up with the record's LSN, which
// the WAL-before-data rule and a replaying PG depend on.
func TestLogChangeDecidesPerPage(t *testing.T) {
	pool, s, lsn, separate := newChangePool(t, false, 3)
	var got []Page
	record := func(images []Page) (LSN, error) {
		got = append([]Page(nil), images...)
		*lsn += 10
		return *lsn, nil
	}
	check := func(name string, want ...bool) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("%s: %d images, want %d", name, len(got), len(want))
		}
		for i := range want {
			if (got[i] != nil) != want[i] {
				t.Errorf("%s: image of block %d present %v, want %v", name, i, got[i] != nil, want[i])
			}
		}
		if *separate != 0 {
			t.Errorf("%s: %d separate image records", name, *separate)
		}
	}
	all := []ChangeBlock{{Slot: s[0]}, {Slot: s[1], WillInit: true}, {}, {Slot: s[2]}}
	if err := pool.LogChange(record, all...); err != nil {
		t.Fatal(err)
	}
	check("first change", true, false, false, true)
	for i := range s {
		if l := MustHeader(s[i].Page()).LSN(); l != *lsn {
			t.Errorf("page %d has LSN %d, want the record's %d", i, l, *lsn)
		}
	}
	if err := pool.LogChange(record, all...); err != nil {
		t.Fatal(err)
	}
	check("second change", false, false, false, false)

	// Only page 0 changes again after the next checkpoint: page 2 keeps
	// owing its image, although a record names it.
	pool.PublishRedoRecPtr(uint64(*lsn) + 1)
	*lsn += 10
	if err := pool.LogChange(record, ChangeBlock{Slot: s[0]}); err != nil {
		t.Fatal(err)
	}
	check("after a checkpoint", true)
	if err := pool.LogChange(record, ChangeBlock{Slot: s[0]}, ChangeBlock{Slot: s[2]}); err != nil {
		t.Fatal(err)
	}
	check("one page already imaged", false, true)

	pool.PublishRedoRecPtr(uint64(*lsn) + 1)
	*lsn += 10
	pool.SetFullPageWrites(false)
	if err := pool.LogChange(record, all...); err != nil {
		t.Fatal(err)
	}
	check("full_page_writes off", false, false, false, false)

	before := MustHeader(s[0].Page()).LSN()
	fail := errors.New("no WAL")
	if err := pool.LogChange(func([]Page) (LSN, error) { return 0, fail }, all...); !errors.Is(err, fail) {
		t.Fatalf("emitter error lost: %v", err)
	}
	if l := MustHeader(s[0].Page()).LSN(); l != before {
		t.Errorf("failed record moved the page LSN from %d to %d", before, l)
	}
}

// TestLoggedPageIsDirtyBeforeRedoMoves: a checkpoint that takes its redo
// pointer after a record must find the record's page dirty. Otherwise it
// completes without writing the page, and replay starts after the record.
func TestLoggedPageIsDirtyBeforeRedoMoves(t *testing.T) {
	emit := func(lsn *LSN) (LSN, error) { *lsn += 10; return *lsn, nil }
	for name, change := range map[string]func(p *Pool, s *Slot, lsn *LSN, inside func()) error{
		"LogChange": func(p *Pool, s *Slot, lsn *LSN, inside func()) error {
			return p.LogChange(func([]Page) (LSN, error) { inside(); return emit(lsn) }, ChangeBlock{Slot: s})
		},
		"MarkDirtyChangeRecordImage": func(p *Pool, s *Slot, lsn *LSN, inside func()) error {
			return p.MarkDirtyChangeRecordImage(s, func(Page) (LSN, error) { inside(); return emit(lsn) })
		},
	} {
		pool, s, lsn, _ := newChangePool(t, false, 1)
		s[0].Unlock()
		if err := pool.FlushAll(); err != nil {
			t.Fatal(err)
		}
		s[0].Lock()
		dirty := make(chan bool, 1)
		inside := func() {
			go pool.PublishRedoBarrier(func() uint64 {
				dirty <- s[0].state.Load()&slotDirtyBit != 0
				return 1
			})
			time.Sleep(20 * time.Millisecond) // the barrier waits for the lock
		}
		if err := change(pool, s[0], lsn, inside); err != nil {
			t.Fatal(err)
		}
		if !<-dirty {
			t.Errorf("%s: the page was clean when the redo pointer moved past its record", name)
		}
	}
}

// TestHintImage pins MarkBufferDirtyHint: with data checksums or wal_log_hints
// the first hint on a clean page after a checkpoint logs its image and moves
// pd_lsn; without them, or on a page dirty already, nothing is logged.
func TestHintImage(t *testing.T) {
	for _, tc := range []struct {
		checksums, logHints bool
		want                int
	}{{false, false, 0}, {true, false, 1}, {false, true, 1}} {
		pool, s, lsn, separate := newChangePool(t, tc.checksums, 1)
		pool.SetWALLogHints(tc.logHints)
		page := s[0].Page()
		s[0].Unlock()
		if err := pool.FlushAll(); err != nil {
			t.Fatal(err)
		}
		s[0].Lock()
		pool.PublishRedoRecPtr(uint64(*lsn) + 1)
		*lsn += 10
		*separate = 0
		before := MustHeader(page).LSN()
		pool.MarkDirtyHint(s[0])
		pool.MarkDirtyHint(s[0])
		if *separate != tc.want {
			t.Errorf("checksums %v, wal_log_hints %v: %d images, want %d", tc.checksums, tc.logHints, *separate, tc.want)
		}
		if moved := MustHeader(page).LSN() != before; moved != (tc.want == 1) {
			t.Errorf("checksums %v, wal_log_hints %v: page LSN moved %v", tc.checksums, tc.logHints, moved)
		}
		if s[0].state.Load()&slotDirtyBit == 0 {
			t.Error("the hint left the page clean")
		}
	}
}
