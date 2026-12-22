package misc

import "testing"

// TestSubxactRestoresSettings: aborting a subtransaction undoes SET, SET LOCAL
// and RESET made in it and in those released into it (AtEOXact_GUC). The values
// were checked against PostgreSQL 18.3.
func TestSubxactRestoresSettings(t *testing.T) {
	s := NewSessionRegistry(BuildDefaultRegistry())
	set := func(value string, local bool) {
		t.Helper()
		if err := s.Set("work_mem", value, local); err != nil {
			t.Fatal(err)
		}
	}
	want := func(value string) {
		t.Helper()
		if got := saveLevelEff(t, s, "work_mem"); got != value {
			t.Fatalf("work_mem = %q, want %q", got, value)
		}
	}
	set("1MB", false)
	s.BeginTransaction()
	set("2MB", false)
	s.BeginSubxact()
	set("3MB", false)
	set("4MB", true)
	s.EndSubxacts(0, false)
	want("2MB")

	set("3MB", true)
	s.BeginSubxact()
	if err := s.Reset("work_mem"); err != nil {
		t.Fatal(err)
	}
	s.EndSubxacts(0, false)
	want("3MB") // the SET LOCAL from before

	s.BeginSubxact()
	s.BeginSubxact()
	set("5MB", false)
	s.EndSubxacts(1, true)
	want("5MB")
	s.EndSubxacts(0, false)
	want("3MB")

	s.BeginSubxact()
	set("6MB", false)
	s.EndSubxacts(0, true)
	want("6MB")
	s.EndTransaction(false)
	want("1MB")
}

// TestSubxactAndRoutineSettings: a routine's SET clause and a plain SET in its
// body, with the subtransaction around the call and inside the routine.
func TestSubxactAndRoutineSettings(t *testing.T) {
	s := NewSessionRegistry(BuildDefaultRegistry())
	call := func(body func()) {
		t.Helper()
		level, err := s.PushSaveLevel([]string{"work_mem=2MB"})
		if err != nil {
			t.Fatal(err)
		}
		body()
		s.PopSaveLevel(level)
	}
	want := func(value string) {
		t.Helper()
		if got := saveLevelEff(t, s, "work_mem"); got != value {
			t.Fatalf("work_mem = %q, want %q", got, value)
		}
	}
	set := func() {
		if err := s.Set("work_mem", "5MB", false); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Set("work_mem", "1MB", false); err != nil {
		t.Fatal(err)
	}
	s.BeginTransaction()

	s.BeginSubxact()
	call(set)
	want("5MB")
	s.EndSubxacts(0, false)
	want("1MB")

	call(func() {
		s.BeginSubxact()
		set()
		s.EndSubxacts(0, false)
		want("2MB")
	})
	want("1MB")

	call(func() {
		s.BeginSubxact()
		set()
		s.EndSubxacts(0, true)
	})
	want("5MB")
}
