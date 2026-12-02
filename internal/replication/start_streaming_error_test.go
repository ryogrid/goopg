package replication

import (
	"errors"
	"fmt"
	"testing"
)

// errorPayload builds an ErrorResponse body from (field, value) pairs.
func errorPayload(pairs ...string) []byte {
	var b []byte
	for i := 0; i+1 < len(pairs); i += 2 {
		b = append(b, pairs[i][0])
		b = append(b, pairs[i+1]...)
		b = append(b, 0)
	}
	return append(b, 0)
}

// TestStartStreamingErrorMessage: a refused START_REPLICATION is reported as
// PG's walreceiver reports it, "could not start WAL streaming: " followed by
// libpq's error message with its DETAIL line (019_replslot_limit.pl looks
// for that DETAIL in the standby log). M0149-0078e.
func TestStartStreamingErrorMessage(t *testing.T) {
	p := errorPayload("S", "ERROR", "V", "ERROR", "C", "55000",
		"M", `can no longer access replication slot "rep1"`,
		"D", `This replication slot has been invalidated due to "wal_removed".`,
		"F", "slot.c", "L", "660", "R", "ReplicationSlotAcquire")
	var err error = fmt.Errorf("dial: %w", newStartStreamingError(p))
	var sse *StartStreamingError
	if !errors.As(err, &sse) {
		t.Fatalf("errors.As failed for %v", err)
	}
	want := "could not start WAL streaming: ERROR:  can no longer access replication slot \"rep1\"\n" +
		"DETAIL:  This replication slot has been invalidated due to \"wal_removed\"."
	if got := sse.LogMessage(); got != want {
		t.Errorf("LogMessage =\n%q\nwant\n%q", got, want)
	}
	if got, want := sse.Error(), `walreceiver: START_REPLICATION rejected: 55000: can no longer access replication slot "rep1"`; got != want {
		t.Errorf("Error = %q, want %q", got, want)
	}

	// libpq's order: message (with the position), DETAIL, HINT, QUERY,
	// CONTEXT; a missing severity prints no prefix.
	got := pqErrorMessage(errorPayload("M", "m", "P", "7", "W", "c", "H", "h", "D", "d", "q", "q1"))
	if want := "m at character 7\nDETAIL:  d\nHINT:  h\nQUERY:  q1\nCONTEXT:  c"; got != want {
		t.Errorf("pqErrorMessage = %q, want %q", got, want)
	}
}
