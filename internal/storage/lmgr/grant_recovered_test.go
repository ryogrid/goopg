package lmgr

import "testing"

// A prepared transaction's lock from before the restart works like any other.
func TestGrantRecovered(t *testing.T) {
	lm := New()
	tag := LockTag{DB: 5, Rel: 16384}
	lm.GrantRecovered(7, tag, RowExclusiveLock)
	lm.GrantRecovered(8, tag, RowExclusiveLock)
	if err := lm.TryAcquire(9, tag, AccessExclusiveLock); err == nil {
		t.Fatal("AccessExclusiveLock was granted")
	}
	if err := lm.TryAcquire(9, tag, RowExclusiveLock); err != nil {
		t.Fatal(err)
	}
	lm.ReleaseAll(9)
	lm.ReleaseAll(7)
	if err := lm.TryAcquire(9, tag, AccessExclusiveLock); err == nil {
		t.Fatal("AccessExclusiveLock was granted while a second transaction has the lock")
	}
	lm.ReleaseAll(8)
	if err := lm.TryAcquire(9, tag, AccessExclusiveLock); err != nil {
		t.Fatal(err)
	}
	lm.ReleaseAll(9)

	// A strong lock keeps weak ones out, their fast path too.
	lm.GrantRecovered(7, tag, AccessExclusiveLock)
	if err := lm.TryAcquire(9, tag, AccessShareLock); err == nil {
		t.Fatal("AccessShareLock was granted")
	}
	lm.ReleaseAll(7)
	if err := lm.TryAcquire(9, tag, AccessShareLock); err != nil {
		t.Fatal(err)
	}
}
