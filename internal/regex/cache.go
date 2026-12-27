package regex

import (
	"math/rand/v2"
	"strings"
	"sync"
	"sync/atomic"
)

type cacheKey struct {
	pattern string
	flags   int
	ctype   *Ctype
}

// cache keeps compiled expressions, as RE_compile_and_cache does, but for
// all sessions and the workers of a parallel query together. Readers take no
// lock: a new expression makes a new map.
var cache struct {
	m    atomic.Pointer[map[cacheKey]*Regex]
	lock sync.Mutex
	size int // sum of the sizes in the map
}

const (
	cacheEntries = 256
	cacheSize    = 64 << 20
)

// Cached is Compile for an expression that is used again.
func Cached(pattern string, flags int, ctype *Ctype, check Interrupter) (*Regex, error) {
	key := cacheKey{pattern, flags, ctype}
	c := &cache
	if m := c.m.Load(); m != nil {
		if re := (*m)[key]; re != nil {
			return re, nil
		}
	}
	re, err := Compile(pattern, flags, ctype, check)
	if err != nil {
		return nil, err
	}
	key.pattern = strings.Clone(pattern) // it can stand in memory of the query

	c.lock.Lock()
	defer c.lock.Unlock()
	next := make(map[cacheKey]*Regex, cacheEntries)
	c.size = re.Size()
	if m := c.m.Load(); m != nil {
		drop := len(*m) >= cacheEntries
		for k, old := range *m {
			// Half of a full map goes, chosen by chance: which entry was used
			// last is not known.
			if drop && rand.IntN(2) == 0 || k == key || c.size+old.Size() > cacheSize {
				continue
			}
			next[k] = old
			c.size += old.Size()
		}
	}
	next[key] = re
	c.m.Store(&next)
	return re, nil
}
