package misc

import "testing"

// A Memo sees a setting change by every way there is to change one.

// A Memo sees a setting change by every way there is to change one.
func TestMemoSeesEveryChange(t *testing.T) {
	r := BuildDefaultRegistry()
	s := NewSessionRegistry(r)
	other := NewSessionRegistry(r)
	var m Memo[string]
	calls := 0
	read := func() string {
		_, a, _ := s.Get("work_mem")
		_, b, _ := s.Get("random_page_cost")
		return a + " " + b
	}
	check := func(what string) {
		t.Helper()
		if got, want := m.Get(func() string { calls++; return read() }), read(); got != want {
			t.Errorf("after %s: memo %q, settings %q", what, got, want)
		}
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check("start")
	must(s.SetStartup("work_mem", "1000"))
	check("SetStartup")
	must(s.Set("work_mem", "2000", false))
	check("SET")
	s.BeginTransaction()
	must(s.Set("work_mem", "3000", true))
	check("SET LOCAL")
	s.EndTransaction(true)
	check("COMMIT")
	s.BeginTransaction()
	must(s.Set("work_mem", "3000", false))
	check("SET in a transaction")
	s.BeginSubxact()
	must(s.Set("work_mem", "3500", false))
	check("SET in a subtransaction")
	s.EndSubxacts(0, false)
	check("ROLLBACK TO")
	s.EndTransaction(false)
	check("ROLLBACK")
	level, err := s.PushSaveLevel([]string{"work_mem=4000"})
	must(err)
	check("PushSaveLevel")
	s.PopSaveLevel(level)
	check("PopSaveLevel")
	must(s.Reset("work_mem"))
	check("RESET")
	must(s.Set("random_page_cost", "7", false))
	check("SET of the other")
	s.ResetAll()
	check("RESET ALL")
	r.ApplyReloadEntries([]ConfigEntry{{Name: "random_page_cost", Value: "9"}})
	check("reload")
	r.ApplyReloadEntries(nil)
	check("reload without the entry")
	must(r.ApplyConfigEntries([]ConfigEntry{{Name: "random_page_cost", Value: "8"}}))
	check("configuration file")
	must(r.Set("random_page_cost", "6", SourceDefault))
	check("Registry.Set")

	before := calls
	for range 3 {
		check("nothing")
	}
	_, _, _ = other.Get("work_mem")
	if calls != before {
		t.Errorf("computed %d times without a change", calls-before)
	}
}
