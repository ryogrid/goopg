package executor

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/regex"
)

// Sessions and parallel workers use the same compiled expressions at the same
// time, also while others enter the cache.
func TestRegexCacheConcurrentUse(t *testing.T) {
	var wg sync.WaitGroup
	for w := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 2000 {
				n := (i*7 + w) % (2 * regexCacheEntries)
				if i%2 == 0 {
					n = i % 5
				}
				s := fmt.Sprintf("xx%dyy", n)
				out, err := regexpReplace(nil, "", s, fmt.Sprintf("x*(%d)(y)", n), `<\1>`, regex.Advanced, 0, 1)
				if want := fmt.Sprintf("<%d>y", n); err != nil || out != want {
					t.Errorf("%s: %q, %v", s, out, err)
					return
				}
			}
		}()
	}
	wg.Wait()
	if n := len(*regexCache.m.Load()); n > regexCacheEntries {
		t.Errorf("%d entries in the cache", n)
	}
}

func TestRegexCancel(t *testing.T) {
	c, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	ctx := &Context{Ctx: c}
	start := time.Now()
	// The back references make it try all ways to divide the string.
	var text strings.Builder
	for i := range 200 {
		fmt.Fprint(&text, i)
	}
	_, err := regexMatches(ctx, "", `^(.+)(.+)(.+)(.+)\4\3\2\1$`, text.String(), regex.Advanced)
	if ee, ok := err.(*ExecError); !ok || ee.Code != "57014" {
		t.Errorf("error %v", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("cancelled after %v", d)
	}
}
