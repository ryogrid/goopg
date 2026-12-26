package storage

import (
	"log/slog"
	"math"
	"sync/atomic"
	"time"
)

// Bgwriter is the background writer goroutine (M0048-0003). It proactively
// flushes dirty buffer-pool pages to disk on a timer so that foreground
// victim-searches (evictLocked) encounter clean pages and can reuse them
// without incurring synchronous I/O.
//
// The bgwriter does NOT issue fsync — the checkpointer owns durability.
// Its sole job is to reduce the foreground "dirty-victim rate" (the
// fraction of evictions where the pool must flush synchronously).
//
// Design notes:
//   - One tick every BgwriterDelay (default 200 ms).
//   - At most BgwriterMaxPages dirty pages are written per tick.
//   - Pool.bgBufferSync chooses them (BgBufferSync).
//   - Graceful shutdown via Stop().
//   - bgwriter_delay and bgwriter_lru_maxpages are PGC_SIGHUP in PG
//     (guc_tables.c): a reload reaches the running goroutine through
//     SetDelay / SetMaxPages, as BackgroundWriterMain re-reads them after
//     ProcessMainLoopInterrupts. bgwriter_lru_maxpages = 0 stops the LRU
//     writes but, as in PG, not the process.
type Bgwriter struct {
	pool     *Pool
	delay    atomic.Int64 // time.Duration
	maxPages atomic.Int64
	lruMult  atomic.Uint64 // bgwriter_lru_multiplier, float64 bits
	sync     bgSyncState
	// kick wakes the loop after SetDelay so a new delay takes effect
	// at once, as the SIGHUP latch wakes PG's bgwriter from its sleep.
	kick   chan struct{}
	stop   chan struct{}
	done   chan struct{}
	logger *slog.Logger

	// OnLoopStart/OnLoopEnd, when set, bracket the goroutine's entire run
	// (called once each, not per-tick) so a caller can register this
	// goroutine's identity with the activity registry the same way
	// wal.Config's OnLoopStart/OnLoopEnd let initdb.Open track the WAL
	// writer goroutine (walProcNum). Without this the bgwriter's dirty-page
	// flushes (WriteDirtyPages → accountBgwriterWrite) have no registered
	// goroutine to attribute a wait event to (M0122-0003 writeback
	// simplification 3 follow-up).
	OnLoopStart func()
	OnLoopEnd   func()
}

// NewBgwriter creates a Bgwriter bound to pool. delay is the inter-tick
// interval (0 disables the goroutine). maxPages caps writes per tick.
func NewBgwriter(pool *Pool, delay time.Duration, maxPages int) *Bgwriter {
	b := &Bgwriter{
		pool:   pool,
		kick:   make(chan struct{}, 1),
		stop:   make(chan struct{}),
		done:   make(chan struct{}),
		logger: slog.Default(),
	}
	b.delay.Store(int64(delay))
	b.maxPages.Store(int64(maxPages))
	b.SetLRUMultiplier(2)
	return b
}

// SetLRUMultiplier sets bgwriter_lru_multiplier.
func (b *Bgwriter) SetLRUMultiplier(m float64) { b.lruMult.Store(math.Float64bits(m)) }

// SetDelay live-updates bgwriter_delay (a reload). A non-positive delay is
// ignored: the GUC's range starts at 10ms.
func (b *Bgwriter) SetDelay(d time.Duration) {
	if d <= 0 || time.Duration(b.delay.Swap(int64(d))) == d {
		return
	}
	select {
	case b.kick <- struct{}{}:
	default:
	}
}

// SetMaxPages live-updates bgwriter_lru_maxpages (a reload). 0 disables
// the per-tick writes.
func (b *Bgwriter) SetMaxPages(n int) { b.maxPages.Store(int64(n)) }

// Delay and MaxPages report the settings the loop currently runs with.
func (b *Bgwriter) Delay() time.Duration { return time.Duration(b.delay.Load()) }
func (b *Bgwriter) MaxPages() int        { return int(b.maxPages.Load()) }

// SetLogger wires a custom logger. Must be called before Start().
func (b *Bgwriter) SetLogger(l *slog.Logger) {
	if l != nil {
		b.logger = l
	}
}

// Start launches the bgwriter goroutine. It is a no-op when delay ≤ 0.
func (b *Bgwriter) Start() {
	go b.run()
}

// Stop signals the goroutine to exit and waits for it to finish.
func (b *Bgwriter) Stop() {
	close(b.stop)
	<-b.done
}

func (b *Bgwriter) run() {
	defer close(b.done)
	delay := b.Delay()
	if delay <= 0 {
		return
	}
	if b.OnLoopStart != nil {
		b.OnLoopStart()
	}
	if b.OnLoopEnd != nil {
		defer b.OnLoopEnd()
	}
	ticker := time.NewTicker(delay)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			mult := math.Float64frombits(b.lruMult.Load())
			if n := b.pool.bgBufferSync(&b.sync, b.MaxPages(), mult, b.Delay()); n > 0 {
				b.logger.Info("bgwriter flush", "pages", n)
			}
		case <-b.kick:
			ticker.Reset(b.Delay())
		case <-b.stop:
			return
		}
	}
}

// bgSyncState is what BgBufferSync keeps between its calls. The positions count
// the buffers since the start of the server, so they contain the passes.
type bgSyncState struct {
	valid           bool
	prevStrategy    int64
	nextToClean     int64
	smoothedAlloc   float32
	smoothedDensity float32
}

// bgBufferSync is BgBufferSync (bufmgr.c): it writes the dirty buffers that the
// clock sweep will soon reuse, as many as the recent allocations let expect. A
// buffer in use (usage count > 0) is left alone. Writing those as well made the
// sessions that load a table wait for the write-back of the same file.
func (p *Pool) bgBufferSync(st *bgSyncState, maxPages int, lruMultiplier float64, delay time.Duration) int {
	const smoothingSamples, scanWholePool = 16, 120 * time.Second

	n := int64(len(p.slots))
	strategy, recentAlloc := p.clockHand.Load(), p.numAllocs.Swap(0)
	if maxPages <= 0 || n == 0 {
		st.valid = false
		return 0
	}
	var strategyDelta int64
	if st.valid {
		strategyDelta = strategy - st.prevStrategy
	} else if st.smoothedDensity == 0 {
		st.smoothedDensity = 10
	}
	if !st.valid || st.nextToClean < strategy {
		st.nextToClean = strategy // at the start, or behind the sweep
	}
	bufsToLap := n - (st.nextToClean - strategy)
	st.prevStrategy, st.valid = strategy, true

	if strategyDelta > 0 && recentAlloc > 0 {
		st.smoothedDensity += (float32(strategyDelta)/float32(recentAlloc) - st.smoothedDensity) / smoothingSamples
	}
	reusableEst := int64(float32(n-bufsToLap) / st.smoothedDensity)

	// Follows an increase at once and a decrease slowly.
	if st.smoothedAlloc <= float32(recentAlloc) {
		st.smoothedAlloc = float32(recentAlloc)
	} else {
		st.smoothedAlloc += (float32(recentAlloc) - st.smoothedAlloc) / smoothingSamples
	}
	upcoming := int64(float64(st.smoothedAlloc) * lruMultiplier)
	if upcoming == 0 {
		st.smoothedAlloc = 0
	}
	// Some progress without allocations too: the whole pool in two minutes.
	minScan := int64(float64(n) / (float64(scanWholePool) / float64(delay)))
	upcoming = max(upcoming, minScan+reusableEst)

	toScan, reusable, written := bufsToLap, reusableEst, 0
	for toScan > 0 && reusable < upcoming {
		idx := int(st.nextToClean % n)
		st.nextToClean++
		toScan--
		s := &p.slots[idx]
		state := s.state.Load()
		if statePin(state) != 0 || stateUsage(state) != 0 {
			continue
		}
		reusable++
		if stateValid(state) && stateDirty(state) && p.writeDirtySlot(idx, s.tag) {
			if written++; written >= maxPages {
				break
			}
		}
	}

	if scanned, found := bufsToLap-toScan, reusable-reusableEst; scanned > 0 && found > 0 {
		st.smoothedDensity += (float32(scanned)/float32(found) - st.smoothedDensity) / smoothingSamples
	}
	return written
}
