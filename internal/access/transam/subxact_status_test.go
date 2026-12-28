package transam

import "testing"

// A subtransaction runs as long as its transaction does, and is aborted at once when
// it is rolled back, for all that ask for the state of an xid.
func TestSubxactStatus(t *testing.T) {
	m := NewManager()
	top, err := m.Begin(IsolationReadCommitted)
	if err != nil {
		t.Fatal(err)
	}
	topXID, err := m.AssignXID(top)
	if err != nil {
		t.Fatal(err)
	}
	kept, err := m.AllocateSubXid(topXID)
	if err != nil {
		t.Fatal(err)
	}
	undone, err := m.AllocateSubXid(topXID)
	if err != nil {
		t.Fatal(err)
	}
	check := func(when string, keptWant, undoneWant XidVisibilityStatus) {
		t.Helper()
		if got := m.ClassifyXID(kept); got != keptWant {
			t.Errorf("%s: the subtransaction has state %v, expected %v", when, got, keptWant)
		}
		if got := m.ClassifyXID(undone); got != undoneWant {
			t.Errorf("%s: the one rolled back has state %v, expected %v", when, got, undoneWant)
		}
		if got := m.HasAbortedXID(undone); got != (undoneWant == XidVisAborted) {
			t.Errorf("%s: HasAbortedXID of the one rolled back is %v", when, got)
		}
	}
	check("open", XidVisInProgress, XidVisInProgress)
	m.MarkSubxactAborted(undone)
	check("after ROLLBACK TO", XidVisInProgress, XidVisAborted)
	if err := m.Commit(top); err != nil {
		t.Fatal(err)
	}
	check("after COMMIT", XidVisCommitted, XidVisAborted)
}
