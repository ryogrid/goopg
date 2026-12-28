package postmaster

import (
	"sync"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/utils/misc"
)

// The loops of the logical replication workers see a reload of the configuration
// without a new statement, and keep what their subscription sets.
func TestWorkerSettingSeesReload(t *testing.T) {
	reg := misc.BuildDefaultRegistry()
	s := &Server{cfg: Config{Registry: reg, Catalog: catalog.NewInMemory()}}
	setting := s.workerSetting(catalog.Subscription{})
	const name = "debug_logical_replication_streaming"
	if v, _ := setting(name); v != "buffered" {
		t.Fatalf("before the reload: %q", v)
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 1000 {
				setting(name)
			}
		})
	}
	reg.ApplyReloadEntries([]misc.ConfigEntry{{Name: name, Value: "immediate"}, {Name: "session_replication_role", Value: "origin"}})
	if v, _ := setting(name); v != "immediate" {
		t.Errorf("after the reload: %q", v)
	}
	if v, _ := setting("session_replication_role"); v != "replica" {
		t.Errorf("session_replication_role: %q", v)
	}
	wg.Wait()
}
