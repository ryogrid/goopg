//go:build goopg_latchcheck

package storage

import (
	"bytes"
	"fmt"
	"runtime"
	"slices"
	"strconv"
	"sync"
)

// The check of the content locks, for tests: a goroutine that takes the lock of a page
// a second time waits for itself as soon as another one waits between the two, and a
// lock that is held while a row is returned is held for as long as the client likes.
//
//	go test -tags goopg_latchcheck ./internal/executor
//	GOFLAGS=-tags=goopg_latchcheck go test ./internal/testport   # its servers, too

// heldLatches has the slots whose lock a goroutine holds, a *[]*Slot for its ID. Only
// the goroutine itself reads and changes it.
var heldLatches sync.Map

func latchesOf(id uint64) *[]*Slot {
	if held, ok := heldLatches.Load(id); ok {
		return held.(*[]*Slot)
	}
	return nil
}

func goroutineID() uint64 {
	var buf [64]byte
	s := bytes.TrimPrefix(buf[:runtime.Stack(buf[:], false)], []byte("goroutine "))
	id, err := strconv.ParseUint(string(s[:bytes.IndexByte(s, ' ')]), 10, 64)
	if err != nil {
		panic(err)
	}
	return id
}

// latchTake is called before the goroutine waits for the lock of s.
func latchTake(s *Slot) {
	id := goroutineID()
	if held := latchesOf(id); held != nil && slices.Contains(*held, s) {
		panic(fmt.Sprintf("the lock of page %v is taken twice", s.tag))
	}
	latchAdd(id, s)
}

// latchTook is called after a lock was taken without waiting.
func latchTook(s *Slot) { latchAdd(goroutineID(), s) }

func latchAdd(id uint64, s *Slot) {
	if held := latchesOf(id); held != nil {
		*held = append(*held, s)
	} else {
		heldLatches.Store(id, &[]*Slot{s})
	}
}

func latchDrop(s *Slot) {
	id := goroutineID()
	held := latchesOf(id)
	if held == nil {
		return
	}
	if i := slices.Index(*held, s); i >= 0 {
		*held = slices.Delete(*held, i, i+1)
	}
	if len(*held) == 0 {
		heldLatches.Delete(id)
	}
}

// AssertNoLatch panics if the goroutine holds the lock of a page.
func AssertNoLatch(when string) {
	if held := latchesOf(goroutineID()); held != nil {
		panic(fmt.Sprintf("the lock of page %v is held while %s", (*held)[0].tag, when))
	}
}
