package storage

import "sync/atomic"

// BufferUsage counts the blocks that one participant of a statement uses, as
// pgBufferUsage counts those of a backend or of a parallel worker (instrument.c). The
// counters of the Pool are those of the whole server.
type BufferUsage struct {
	Hit, Read, Dirtied, Written atomic.Int64
	// ReadTime and WriteTime are nanoseconds, with track_io_timing only. The time to
	// extend a file is time to write.
	ReadTime, WriteTime   atomic.Int64
	TempRead, TempWritten atomic.Int64
}

// add is BufferUsageAdd.
func (u *BufferUsage) add(o *BufferUsage) {
	u.Hit.Add(o.Hit.Load())
	u.Read.Add(o.Read.Load())
	u.Dirtied.Add(o.Dirtied.Load())
	u.Written.Add(o.Written.Load())
	u.ReadTime.Add(o.ReadTime.Load())
	u.WriteTime.Add(o.WriteTime.Load())
	u.TempRead.Add(o.TempRead.Load())
	u.TempWritten.Add(o.TempWritten.Load())
}

// ForStatement is the pool for one statement, which can count what the statement uses.
func (p *Pool) ForStatement() *Pool {
	if p == nil {
		return nil
	}
	return &Pool{poolState: p.poolState}
}

// ForWorker is the pool for a participant of the statement that runs beside it. It has
// counters of its own if the statement counts.
func (p *Pool) ForWorker() *Pool {
	w := p.ForStatement()
	if w != nil && p.usage != nil {
		w.usage = &BufferUsage{}
	}
	return w
}

// CountUsage makes the statement count. The function that it returns ends that. No
// participant may run when either is called.
func (p *Pool) CountUsage() (end func()) {
	if p == nil || p.usage != nil {
		return func() {}
	}
	p.usage = &BufferUsage{}
	return func() { p.usage = nil }
}

// Usage has the counters of the statement or participant, nil if it does not count.
func (p *Pool) Usage() *BufferUsage {
	if p == nil {
		return nil
	}
	return p.usage
}

// AddWorker adds what a participant that has ended used (InstrAccumParallelQuery).
func (p *Pool) AddWorker(w *Pool) {
	if p == nil || w == nil || p.usage == nil || w.usage == nil || p.usage == w.usage {
		return
	}
	p.usage.add(w.usage)
}

func (p *Pool) countHit() {
	p.sharedHitCount.Add(1)
	if p.usage != nil {
		p.usage.Hit.Add(1)
	}
}

func (p *Pool) countRead() {
	p.sharedReadCount.Add(1)
	if p.usage != nil {
		p.usage.Read.Add(1)
	}
}

func (p *Pool) countDirtied() {
	p.sharedDirtiedCount.Add(1)
	if p.usage != nil {
		p.usage.Dirtied.Add(1)
	}
}

func (p *Pool) countWritten() {
	p.sharedWrittenCount.Add(1)
	if p.usage != nil {
		p.usage.Written.Add(1)
	}
}
