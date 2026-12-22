package catalog

import "testing"

// TestRegisterUserMappingDuringRecoveryPreservesOID pins the M0122-0007
// user-mapping registry restart-durability follow-up: replaying a CREATE
// USER MAPPING WAL record must re-populate the registry with the EXACT OID
// the pre-restart server assigned, not a freshly minted one.
func TestRegisterUserMappingDuringRecoveryPreservesOID(t *testing.T) {
	c := NewInMemory()
	const wantOID = uint32(40779)

	c.RegisterUserMappingDuringRecovery(UserMapping{UserOID: 16400, SrvName: "recovered_srv", Options: []string{"user=remote"}, OID: wantOID})

	list := c.ListUserMappings()
	if len(list) != 1 {
		t.Fatalf("ListUserMappings = %+v, want exactly 1 entry", list)
	}
	got := list[0]
	if got.OID != wantOID || got.UserOID != 16400 || got.SrvName != "recovered_srv" ||
		len(got.Options) != 1 || got.Options[0] != "user=remote" {
		t.Fatalf("recovered mapping = %+v, want oid=%d user=16400 server=recovered_srv options=[user=remote]", got, wantOID)
	}

	// A subsequent fresh (non-recovery) registration must not collide with
	// the replayed OID — nextOID must have been bumped past it.
	fresh := c.RegisterUserMapping(16401, "otherserver", nil)
	if fresh.OID <= wantOID {
		t.Fatalf("fresh RegisterUserMapping minted OID %d, want > recovered OID %d (nextOID not bumped)", fresh.OID, wantOID)
	}
}
