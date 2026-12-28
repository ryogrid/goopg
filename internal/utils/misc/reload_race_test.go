package misc

import (
	"sync"
	"testing"
)

// TestReloadBesideReaders: a reload changes values while other goroutines read
// them, which -race checks, and a session has one value of a setting until it
// accepts the reload. P17-226.
func TestReloadBesideReaders(t *testing.T) {
	r := BuildDefaultRegistry()
	entries := func(app, naptime, custom string) []ConfigEntry {
		return []ConfigEntry{{Name: "Application_Name", Value: app}, {Name: "autovacuum_naptime", Value: naptime}, {Name: "my.x", Value: custom}}
	}
	r.ApplyReloadEntries(entries("a", "1s", "a"))
	done := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			s := NewSessionRegistry(r)
			for {
				select {
				case <-done:
					return
				default:
				}
				_, app, _ := s.Get("application_name")
				for range 10 {
					_, app2, _ := s.Get("application_name")
					_, x, _ := s.Get("my.x")
					if v, _ := r.Get("autovacuum_naptime"); app2 != app || v.Value != "1" && v.Value != "3600" || x != "a" && x != "a longer value" {
						t.Errorf("application_name %q then %q, autovacuum_naptime %q, my.x %q", app, app2, v.Value, x)
						return
					}
				}
				s.AcceptReload()
			}
		})
	}
	for range 300 {
		r.ApplyReloadEntries(entries("a longer value", "1h", "a longer value"))
		r.ApplyReloadEntries(entries("a", "1s", "a"))
	}
	close(done)
	wg.Wait()
}

// TestAcceptReload: what a session keeps, and what it gets with the reload.
func TestAcceptReload(t *testing.T) {
	r := BuildDefaultRegistry()
	s := NewSessionRegistry(r)
	var memo Memo[string]
	get := func(name string) string { _, v, _ := s.Get(name); return v }
	workMem := func() string { return memo.Get(func() string { return get("work_mem") }) }
	old := workMem()
	if err := s.Set("statement_timeout", "5", false); err != nil {
		t.Fatal(err)
	}
	// The last entry of a name is the one that counts.
	res := r.ApplyReloadEntries([]ConfigEntry{{Name: "work_mem", Value: "1MB"}, {Name: "statement_timeout", Value: "7"}, {Name: "work_mem", Value: "2MB"}})
	if len(res.Warnings) > 0 {
		t.Fatal(res.Warnings)
	}
	if v, _ := r.Get("work_mem"); v.Value != "2048" {
		t.Errorf("work_mem of the server: %s", v.Value)
	}
	if got := workMem(); got != old {
		t.Errorf("work_mem before AcceptReload: %s, want %s", got, old)
	}
	s.AcceptReload()
	if got := workMem(); got != "2048" {
		t.Errorf("work_mem after AcceptReload: %s", got)
	}
	if got := get("statement_timeout"); got != "5" {
		t.Errorf("statement_timeout of the session: %s", got)
	}
	_ = s.Reset("statement_timeout")
	if got := get("statement_timeout"); got != "7" {
		t.Errorf("statement_timeout after RESET: %s", got)
	}
	r.ApplyReloadEntries(nil)
	s.AcceptReload()
	if got := workMem(); got != old {
		t.Errorf("work_mem no longer in the file: %s, want %s", got, old)
	}
}
