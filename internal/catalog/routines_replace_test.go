package catalog

import (
	"errors"
	"testing"
)

// CreateReplacing replaces the routine that its caller has looked at, no other one:
// that may belong to somebody else.
func TestCreateReplacingReplacesOnlyTheCheckedRoutine(t *testing.T) {
	rs := NewRoutines()
	routine := func(owner uint32) *Routine { return &Routine{Name: "f", Schema: "public", Language: "sql", Owner: owner} }
	first, err := rs.CreateReplacing(routine(100), 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rs.CreateReplacing(routine(200), 0); !errors.Is(err, ErrRoutineExists) {
		t.Fatalf("a function that appeared after the check was replaced: %v", err)
	}
	if _, err := rs.CreateReplacing(routine(200), first.OID+1); !errors.Is(err, ErrRoutineExists) {
		t.Fatalf("another function than the checked one was replaced: %v", err)
	}
	if again, err := rs.CreateReplacing(routine(100), first.OID); err != nil || again.OID != first.OID {
		t.Fatalf("the checked function was not replaced: %v", err)
	}
}

// A schema that does not exist is not public.
func TestObjectsOfMissingSchemaAreNotFoundInPublic(t *testing.T) {
	c := NewInMemory()
	if _, err := c.CreateCollation(&UserCollation{Name: "co"}, "public", false); err != nil {
		t.Fatal(err)
	}
	if c.FindCollation("co", "public") == nil || c.FindCollation("co", "") == nil {
		t.Fatal("collation in public not found")
	}
	if c.FindCollation("co", "nosuch") != nil || c.SetCollationOwner("co", "nosuch", 200) || c.DropCollation("co", "nosuch") {
		t.Fatal("nosuch.co is taken for public.co")
	}
}
