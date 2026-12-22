package storage

import (
	"testing"
	"time"
)

// TestInvalidateRelWaitsForWriter: the bgwriter and the checkpointer write a
// page under its content lock, without a pin. Discarding the relation's pages
// must wait for such a write: the caller rebuilds the file next, and the old
// page landed on the new one (a rolled-back TRUNCATE lost rows). M0146-0205.
func TestInvalidateRelWaitsForWriter(t *testing.T) {
	rel := RelFileNode{DBOid: 16384, RelOid: 7420, Fork: MainFork}
	for _, tc := range []struct {
		name  string
		setup func(p *Pool, wait func())
		write func(p *Pool)
	}{
		{"bgwriter", func(p *Pool, wait func()) { p.OnBgwriterWriteWait = wait }, func(p *Pool) { p.WriteDirtyPages(10) }},
		{"checkpointer", func(p *Pool, wait func()) { p.OnCheckpointerWriteWait = wait }, func(p *Pool) { _ = p.FlushAll() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr := NewManager(ManagerConfig{DataDir: t.TempDir()})
			pool, err := NewPool(mgr, PoolConfig{Slots: 4})
			if err != nil {
				t.Fatal(err)
			}
			s, _, err := pool.PinNew(rel)
			if err != nil {
				t.Fatal(err)
			}
			s.Lock()
			s.Page()[BlockSize-1] = 'O' // the page to be discarded
			s.Unlock()
			pool.MarkDirty(s)
			pool.Unpin(s)

			writing, proceed := make(chan struct{}), make(chan struct{})
			tc.setup(pool, func() { close(writing); <-proceed })
			written := make(chan struct{})
			go func() { tc.write(pool); close(written) }()
			<-writing

			rebuilt := make(chan error, 1)
			go func() {
				pool.InvalidateRel(rel)
				page := make([]byte, BlockSize)
				page[BlockSize-1] = 'N'
				rebuilt <- mgr.WriteBlock(rel, 0, page)
			}()
			select {
			case <-rebuilt:
				t.Error("InvalidateRel returned while the page was being written")
			case <-time.After(50 * time.Millisecond):
			}
			close(proceed)
			<-written
			select {
			case err := <-rebuilt:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("InvalidateRel did not return after the write")
			}
			got := make([]byte, BlockSize)
			if err := mgr.ReadBlock(rel, 0, got); err != nil {
				t.Fatal(err)
			}
			if got[BlockSize-1] != 'N' {
				t.Errorf("block 0 holds %q, the discarded page, want N", got[BlockSize-1])
			}
		})
	}
}
