package regex

import (
	"fmt"
	"testing"
)

func TestCacheIsBounded(t *testing.T) {
	for i := range 3 * cacheEntries {
		if _, err := Cached(fmt.Sprintf("x%d", i), Advanced, CtypeC, nil); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(*cache.m.Load()); n > cacheEntries {
		t.Errorf("%d entries", n)
	}
}
