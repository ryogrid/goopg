package catalog

import (
	"sync"
	"testing"
)

func TestRightsKeptUntilCatalogChanges(t *testing.T) {
	c := NewInMemory()
	calls := 0
	get := func(role string) uint64 {
		return c.Rights(RightsKey{Role: role, Schema: "s"}, func() uint64 { calls++; return uint64(len(role)) })
	}
	for range 3 {
		if a, b := get("x"), get("yy"); a != 1 || b != 2 {
			t.Fatalf("rights %d, %d", a, b)
		}
	}
	if calls != 2 {
		t.Errorf("computed %d times, want 2", calls)
	}
	c.RegisterSchema("other")
	if get("x"); calls != 3 {
		t.Errorf("computed %d times after a change, want 3", calls)
	}
}

// An answer that was computed before a change is not kept after it.
func TestRightsComputedDuringChange(t *testing.T) {
	c := NewInMemory()
	key := RightsKey{Role: "x", Rel: 1}
	c.Rights(key, func() uint64 { c.RegisterSchema("s"); return 1 })
	if got := c.Rights(key, func() uint64 { return 2 }); got != 2 {
		t.Errorf("rights %d from before the change", got)
	}
}

func TestRightsConcurrent(t *testing.T) {
	c := NewInMemory()
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 200 {
				if i%20 == 0 {
					c.RegisterSchema("s")
				}
				if got := c.Rights(RightsKey{Role: "x", Rel: uint32(i % 5)}, func() uint64 { return uint64(i % 5) }); got != uint64(i%5) {
					t.Errorf("rights %d of relation %d", got, i%5)
				}
			}
		}()
	}
	wg.Wait()
}
