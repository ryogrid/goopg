package nbtree

import (
	"sync"
	"testing"

	"github.com/goopg/goopg/internal/storage"
)

// participant is what the cursors of both directions have in common.
type participant interface {
	Next(func(key []byte, ptr storage.ItemPointer, pos ScanPos) (bool, error)) (bool, error)
}

func participants(t *testing.T, bt *BTree, n int, backward bool, lo, hi []byte) (list []participant, shared *ParallelScan) {
	t.Helper()
	shared = &ParallelScan{}
	for range n {
		var p participant
		var err error
		if backward {
			p, err = bt.NewReverseScanCursor(lo, hi, false, false, shared)
		} else {
			p, err = bt.NewScanCursor(lo, hi, false, false, shared)
		}
		if err != nil {
			t.Fatal(err)
		}
		list = append(list, p)
	}
	return list, shared
}

// ptrOf gives the entry of a key a place that tells the entries of the test from
// those that are inserted during the scan.
func ptrOf(v int32, block int) storage.ItemPointer {
	return storage.ItemPointer{Block: storage.BlockNumber(block + int(v)/100), Offset: uint16(v%100 + 1)}
}

const duringScan = 1 << 20

func fillTree(t *testing.T, bt *BTree, n, step int32) {
	t.Helper()
	for i := range n {
		if err := bt.Insert(EncodeInt4(i*step), ptrOf(i*step, 1)); err != nil {
			t.Fatal(err)
		}
	}
}

// Each entry is returned by one participant, whatever happens to the pages between
// two reads: a page that was read or is read next splits, and pages are deleted.
func TestParallelScanReadsEachEntryOnce(t *testing.T) {
	for _, backward := range []bool{false, true} {
		for _, bounds := range [][2]int32{{-1, -1}, {500, 25000}} {
			bt, _, cleanup := newTestTree(t)
			const n, step = 3000, 10
			fillTree(t, bt, n, step)
			var lo, hi []byte
			first, last := int32(0), int32(n-1)*step
			if bounds[0] >= 0 {
				first, last = bounds[0], bounds[1]
				lo, hi = EncodeInt4(first), EncodeInt4(last)
			}
			// These become dead: whole pages of them.
			dead := func(v int32) bool { return v%6000 >= 2000 && v%6000 < 5500 }
			var tids []storage.ItemPointer
			for i := range int32(n) {
				if dead(i * step) {
					tids = append(tids, ptrOf(i*step, 1))
				}
			}
			list, shared := participants(t, bt, 3, backward, lo, hi)
			seen := map[int32]int{}
			added := 0
			for done, round := 0, 0; done < len(list); round++ {
				done = 0
				for k, p := range list {
					at := int32(-1)
					ok, err := p.Next(func(key []byte, ptr storage.ItemPointer, _ ScanPos) (bool, error) {
						v, _ := DecodeInt4(key)
						if at = v; ptr.Block < duringScan {
							seen[v]++
						}
						return true, nil
					})
					if err != nil {
						t.Fatal(err)
					}
					if !ok {
						done++
						continue
					}
					if at < 0 {
						continue
					}
					// Split the page that was read, its neighbours too.
					for j := int32(-300); j < 300; j++ {
						v := at + j*7 + int32(k) + 1
						if v < 0 || v%step == 0 {
							continue
						}
						if err := bt.Insert(EncodeInt4(v), ptrOf(v, duringScan)); err != nil {
							t.Fatal(err)
						}
						added++
					}
					if round == 1 && k == 1 {
						if _, err := bt.VacuumIndexPages(tids); err != nil {
							t.Fatal(err)
						}
					}
				}
			}
			for i := range int32(n) {
				v := i * step
				in := v >= first && v <= last
				if c := seen[v]; c > 1 || in && !dead(v) && c != 1 || !in && c != 0 {
					t.Fatalf("backward %v, bounds %v: key %d was returned %d times", backward, bounds, v, c)
				}
			}
			if shared.Pages() < 6 || added < 1000 {
				t.Fatalf("%d pages, %d inserts: not much of a test", shared.Pages(), added)
			}
			cleanup()
		}
	}
}

// The same with participants, inserts and vacuum at the same time.
func TestParallelScanConcurrently(t *testing.T) {
	for _, backward := range []bool{false, true} {
		for run := range 6 {
			bt, _, cleanup := newTestTree(t)
			const n, step = 6000, 10
			fillTree(t, bt, n, step)
			var tids []storage.ItemPointer
			dead := func(v int32) bool { return v%20000 >= 12000 }
			for i := range int32(n) {
				if dead(i * step) {
					tids = append(tids, ptrOf(i*step, 1))
				}
			}
			list, _ := participants(t, bt, 4, backward, nil, nil)
			seen := make([]map[int32]int, len(list))
			errs := make([]error, len(list)+2)
			stop := make(chan struct{})
			var scans, others sync.WaitGroup
			others.Add(2)
			go func() {
				defer others.Done()
				for i := int32(run); ; i++ {
					select {
					case <-stop:
						return
					default:
					}
					v := i * 7919 % (n * step)
					if v%step == 0 {
						continue
					}
					if errs[len(list)] = bt.Insert(EncodeInt4(v), ptrOf(v, duringScan)); errs[len(list)] != nil {
						return
					}
				}
			}()
			go func() {
				defer others.Done()
				_, errs[len(list)+1] = bt.VacuumIndexPages(tids)
			}()
			for k, p := range list {
				seen[k] = map[int32]int{}
				scans.Add(1)
				go func() {
					defer scans.Done()
					for more := true; more && errs[k] == nil; {
						more, errs[k] = p.Next(func(key []byte, ptr storage.ItemPointer, _ ScanPos) (bool, error) {
							if v, _ := DecodeInt4(key); ptr.Block < duringScan {
								seen[k][v]++
							}
							return true, nil
						})
					}
				}()
			}
			scans.Wait()
			close(stop)
			others.Wait()
			for _, err := range errs {
				if err != nil {
					t.Fatal(err)
				}
			}
			for i := range int32(n) {
				v, c := i*step, 0
				for _, m := range seen {
					c += m[v]
				}
				if c > 1 || c == 0 && !dead(v) {
					t.Fatalf("backward %v: key %d was returned %d times", backward, v, c)
				}
			}
			cleanup()
		}
	}
}

// Jump goes on elsewhere only as long as no other participant has read on.
func TestParallelScanJump(t *testing.T) {
	bt, _, cleanup := newTestTree(t)
	defer cleanup()
	fillTree(t, bt, 3000, 1)
	list, _ := participants(t, bt, 2, false, nil, nil)
	read := func(k int) (first, last int32) {
		first = -1
		if _, err := list[k].Next(func(key []byte, _ storage.ItemPointer, _ ScanPos) (bool, error) {
			last, _ = DecodeInt4(key)
			if first < 0 {
				first = last
			}
			return true, nil
		}); err != nil {
			t.Fatal(err)
		}
		return first, last
	}
	read(0)
	if err := list[0].(*ScanCursor).Jump(EncodeInt4(2000), false); err != nil {
		t.Fatal(err)
	}
	first, last := read(1)
	if first != 2000 {
		t.Fatalf("after a jump to 2000 the scan went on at %d", first)
	}
	// Participant 0 is behind now.
	if err := list[0].(*ScanCursor).Jump(EncodeInt4(2900), false); err != nil {
		t.Fatal(err)
	}
	if first, _ = read(0); first != last+1 {
		t.Fatalf("the scan went on at %d after %d", first, last)
	}
}
