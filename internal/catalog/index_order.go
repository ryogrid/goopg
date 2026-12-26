package catalog

import "sync"

// IndexOrder is the pending or finished check of the order of an index that an
// earlier version may have filled under another comparison.
type IndexOrder struct {
	wrong func() bool
}

// NewIndexOrder runs ordered once, at the first call of Wrong.
func NewIndexOrder(ordered func() bool) *IndexOrder {
	return &IndexOrder{wrong: sync.OnceValue(func() bool { return !ordered() })}
}

// Wrong reports whether the index must not be used until it is built anew.
func (o *IndexOrder) Wrong() bool { return o != nil && o.wrong() }
