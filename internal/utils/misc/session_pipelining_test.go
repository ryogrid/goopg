package misc

import "testing"

// TestSessionPipelining checks XACT_FLAGS_PIPELINING's effect on
// IsTransactionBlock: once an Execute completes (SetPipelining(true)) the
// next statement is in the pipeline's implicit block, and Sync clears it.
// M0095-0004i5a.
func TestSessionPipelining(t *testing.T) {
	s := NewSessionRegistry(BuildDefaultRegistry())
	if s.InTransactionBlock() {
		t.Fatal("a fresh session is not in a block")
	}
	s.SetPipelining(true)
	if !s.InTransactionBlock() {
		t.Fatal("a pipelined statement is in the implicit block")
	}
	s.SetPipelining(false)
	if s.InTransactionBlock() {
		t.Fatal("Sync ends the pipeline's block")
	}
}
