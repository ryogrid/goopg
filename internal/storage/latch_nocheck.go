//go:build !goopg_latchcheck

package storage

func latchTake(*Slot) {}
func latchTook(*Slot) {}
func latchDrop(*Slot) {}

// AssertNoLatch does nothing unless goopg is built with the tag goopg_latchcheck.
func AssertNoLatch(string) {}
