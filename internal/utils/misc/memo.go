package misc

import "sync/atomic"

// changes counts the writes to any setting of the process.
var changes atomic.Uint64

// noteChange follows every write to a value that Get can return.
func noteChange() { changes.Add(1) }

// Memo is a result computed from settings of one session, for its goroutine.
type Memo[T any] struct {
	valid bool
	at    uint64
	value T
}

// Get returns compute's result, computed again only after a setting changed.
func (m *Memo[T]) Get(compute func() T) T {
	at := changes.Load()
	if !m.valid || m.at != at {
		m.value = compute()
		m.valid, m.at = true, at
	}
	return m.value
}
