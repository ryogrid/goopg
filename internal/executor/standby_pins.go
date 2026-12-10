package executor

import (
	"sync"

	"github.com/goopg/goopg/internal/storage"
)

// Buffer pins that delay recovery (bufmgr.c HoldingBufferPinThatDelaysRecovery),
// M0149-0031c.
//
// On a hot standby, replaying a record that needs a cleanup lock on a page
// (heap prune/freeze with XLHP_CLEANUP_LOCK) waits while any backend holds a
// pin on it; past max_standby_streaming_delay the startup process cancels the
// backends holding the pin (ResolveRecoveryConflictWithBufferPin). PG finds
// them because every backend checks its own private refcount for the buffer
// the startup process waits on. goopg's buffer pool counts pins without
// owners, so a standby's heap scans register the page they hold pinned
// between rows — the pin a suspended cursor keeps — here, by proc slot. Only
// standbys track: a primary has no recovery to delay.
var (
	standbyPinsMu sync.Mutex
	standbyPins   = map[storage.BufferTag]map[int32]int{}
)

func noteStandbyPin(procNum int32, tag storage.BufferTag) {
	standbyPinsMu.Lock()
	m := standbyPins[tag]
	if m == nil {
		m = map[int32]int{}
		standbyPins[tag] = m
	}
	m[procNum]++
	standbyPinsMu.Unlock()
}

func dropStandbyPin(procNum int32, tag storage.BufferTag) {
	standbyPinsMu.Lock()
	if m := standbyPins[tag]; m != nil {
		if m[procNum]--; m[procNum] <= 0 {
			delete(m, procNum)
		}
		if len(m) == 0 {
			delete(standbyPins, tag)
		}
	}
	standbyPinsMu.Unlock()
}

// StandbyPinHolders returns the proc slots of the standby backends holding
// a pin on tag: the backends whose pin delays a cleanup lock on it.
func StandbyPinHolders(tag storage.BufferTag) []int32 {
	standbyPinsMu.Lock()
	defer standbyPinsMu.Unlock()
	var out []int32
	for p := range standbyPins[tag] {
		out = append(out, p)
	}
	return out
}

// notePin registers the scan's newly pinned page on a standby.
func (o *seqScanOp) notePin(tag storage.BufferTag) {
	if o.ctx == nil || !o.ctx.IsStandby {
		return
	}
	o.pinTag, o.pinTracked = tag, true
	noteStandbyPin(o.ctx.ProcNum, tag)
}

// dropPin unregisters the scan's pinned page before it is unpinned.
func (o *seqScanOp) dropPin() {
	if !o.pinTracked {
		return
	}
	o.pinTracked = false
	dropStandbyPin(o.ctx.ProcNum, o.pinTag)
}
