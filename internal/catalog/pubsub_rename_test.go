package catalog

import (
	"errors"
	"testing"
)

// TestRenameSubscription pins AlterObjectRename_internal for
// pg_subscription: only the name changes. The OID, the slot name and the
// pg_subscription_rel rows stay, and a taken name — the subscription's own
// included — is refused. M0149-0080e.
func TestRenameSubscription(t *testing.T) {
	ps := NewPubSub()
	a, err := ps.CreateSubscription("a", "host=h", []string{"p"}, "slot_a", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ps.CreateSubscription("b", "host=h", []string{"p"}, "slot_b", true); err != nil {
		t.Fatal(err)
	}
	if _, err := ps.AddSubscriptionRel(a.OID, 42); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		from, to string
		want     error
	}{
		{"a", "b", ErrSubscriptionExists},
		{"a", "a", ErrSubscriptionExists},
		{"nosuch", "c", ErrSubscriptionNotFound},
	} {
		if _, err := ps.RenameSubscription(c.from, c.to); !errors.Is(err, c.want) {
			t.Errorf("rename %s to %s: %v, want %v", c.from, c.to, err, c.want)
		}
	}
	got, err := ps.RenameSubscription("a", "c")
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "c" || got.OID != a.OID || got.SlotName != "slot_a" {
		t.Errorf("renamed to %+v, want name c, OID %d, slot slot_a", got, a.OID)
	}
	if _, ok := ps.LookupSubscription("a"); ok {
		t.Error("the old name still resolves")
	}
	if ps.SubscriptionOID("c") != a.OID {
		t.Error("the new name does not resolve")
	}
	if _, ok := ps.LookupSubscriptionRel(a.OID, 42); !ok {
		t.Error("the rename lost the pg_subscription_rel row")
	}
	if err := ps.DropSubscription("c"); err != nil {
		t.Fatal(err)
	}
	if rels := ps.AllSubscriptionRels(); len(rels) != 0 {
		t.Errorf("DROP under the new name left %d pg_subscription_rel rows", len(rels))
	}
}
