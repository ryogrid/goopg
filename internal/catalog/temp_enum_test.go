package catalog

import "testing"

// TestTempEnumPerSession checks that pg_temp enums are keyed by their owning
// session: two sessions may register the same name, one session may not
// register it twice, a permanent enum of that name can coexist, and backend
// exit (DropSessionTempObjects) removes only that session's temp enums.
func TestTempEnumPerSession(t *testing.T) {
	c := NewInMemory()
	if _, err := c.RegisterTempEnum("e", []string{"a"}, "s1", 900); err != nil {
		t.Fatal(err)
	}
	if _, err := c.RegisterTempEnum("e", []string{"b"}, "s2", 901); err != nil {
		t.Fatalf("a second session's pg_temp.e must not collide: %v", err)
	}
	if _, err := c.RegisterTempEnum("E", []string{"c"}, "s1", 900); err == nil {
		t.Fatal("the same session registering pg_temp.e twice must fail")
	}
	if _, err := c.RegisterEnum("e", []string{"p"}); err != nil {
		t.Fatalf("a permanent e may coexist with temp ones: %v", err)
	}
	c.DropSessionTempObjects("s1")
	if c.tempEnumCount != 1 {
		t.Fatalf("tempEnumCount = %d after s1 exit, want 1", c.tempEnumCount)
	}
	c.DropSessionTempObjects("s2")
	if c.tempEnumCount != 0 {
		t.Fatalf("tempEnumCount = %d after s2 exit, want 0", c.tempEnumCount)
	}
	if et, ok := c.LookupEnum("e", DefaultDBOid); !ok || et.TempOwner != "" || et.Values[0].Label != "p" {
		t.Fatalf("after both exits the permanent e remains: %+v %v", et, ok)
	}
}
