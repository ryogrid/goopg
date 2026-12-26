package multixact

import (
	"encoding/binary"
	"reflect"
	"slices"
	"testing"
)

// TestTruncate pins TruncateMultiXact: the segments that no multi from the new
// oldest one on needs are removed, after a record that does the same elsewhere.
func TestTruncate(t *testing.T) {
	const perSegment = offsetsPerPage * pagesPerSegment
	s, err := Open(t.TempDir(), Counters{Next: 1, NextOffset: 1, Oldest: 1, OldestDB: 1})
	if err != nil {
		t.Fatal(err)
	}
	// Offsets of one segment and a bit, and members of three.
	if err := s.CatchUp(false); err != nil {
		t.Fatal(err)
	}
	f := s.files
	record := func(multi MultiXactId, offset uint32) []Member {
		m := set(1000+uint32(multi), 2)
		if _, err := f.record(multi, offset, m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	record(1, 1)
	record(perSegment-1, membersPerSegment+10)
	oldest := record(perSegment+5, 2*membersPerSegment+7)
	s.nextOffset = 2*membersPerSegment + 9
	s.setNext(perSegment + 6)

	segments := func() [2][]uint32 {
		offsets, err := f.offsets.segments()
		if err != nil {
			t.Fatal(err)
		}
		members, err := f.members.segments()
		if err != nil {
			t.Fatal(err)
		}
		return [2][]uint32{offsets, members}
	}
	if got, want := segments(), [2][]uint32{{0, 1}, {0, 1, 2}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("segments %v, want %v", got, want)
	}
	var records [][]byte
	s.SetWAL(func(info uint8, data []byte) error {
		if info != RecordTruncate || !slices.Contains(segments()[0], 0) {
			t.Errorf("record %#x, segments %v", info, segments())
		}
		records = append(records, data)
		return nil
	})
	for range 2 { // the second time there is nothing to do
		if err := s.Truncate(perSegment+5, 7); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := segments(), [2][]uint32{{1}, {2}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("segments after Truncate %v, want %v", got, want)
	}
	if c := s.Counters(); c.Oldest != perSegment+5 || c.OldestDB != 7 {
		t.Fatalf("counters %+v", c)
	}
	wantMembers(t, s, perSegment+5, oldest)
	var want []byte
	for _, v := range []uint32{7, 1, perSegment + 5, 1, 2*membersPerSegment + 7} {
		want = binary.LittleEndian.AppendUint32(want, v)
	}
	if len(records) != 1 || !slices.Equal(records[0], want) {
		t.Fatalf("records %v, want %v", records, want)
	}

	// Elsewhere.
	dir := t.TempDir()
	other := openAt(t, dir, 1, 1)
	f = other.files
	record(1, 1)
	record(perSegment-1, membersPerSegment+10)
	record(perSegment+5, 2*membersPerSegment+7)
	if err := Redo(dir, RecordTruncate, records[0]); err != nil {
		t.Fatal(err)
	}
	if got, want := segments(), [2][]uint32{{1}, {2}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("segments after redo %v, want %v", got, want)
	}
	if err := other.CatchUp(false); err != nil {
		t.Fatal(err)
	}
	if c := other.Counters(); c.Oldest != perSegment+5 || c.OldestDB != 7 {
		t.Fatalf("counters after redo %+v", c)
	}

	// The files do not say where the members begin: only the limit moves on.
	lost := openAt(t, t.TempDir(), 100, 50)
	if err := lost.Truncate(60, 5); err != nil || lost.Counters().Oldest != 60 {
		t.Fatalf("%+v, %v", lost.Counters(), err)
	}
	// Neither back nor past the next one.
	for _, to := range []MultiXactId{50, 101} {
		if err := lost.Truncate(to, 5); err != nil || lost.Counters().Oldest != 60 {
			t.Fatalf("to %d: %+v, %v", to, lost.Counters(), err)
		}
	}
}

// TestFreezeMaxAge pins MultiXactMemberFreezeThreshold.
func TestFreezeMaxAge(t *testing.T) {
	const max = 400_000_000
	fresh, err := Open(t.TempDir(), Counters{Next: 1, Oldest: 1, OldestDB: 1})
	if err != nil {
		t.Fatal(err)
	}
	if got := fresh.FreezeMaxAge(max); got != max {
		t.Errorf("without a multi: age %d, want %d", got, max)
	}
	for _, tc := range []struct {
		nextOffset uint32
		want       int64
	}{
		{1000, max}, {1 << 31, max}, {1<<31 + 1<<29 + 1, 500}, {1<<31 + 1<<30 + 1, 0}, {1<<32 - 1, 0},
	} {
		s, err := Open(t.TempDir(), Counters{Next: 1, NextOffset: 1, Oldest: 1, OldestDB: 1})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.CatchUp(false); err != nil {
			t.Fatal(err)
		}
		if _, err := s.files.record(1, 1, set(1000, 2)); err != nil {
			t.Fatal(err)
		}
		s.nextOffset = tc.nextOffset
		s.setNext(1001)
		if got := s.FreezeMaxAge(max); got < tc.want-1 || got > tc.want+1 {
			t.Errorf("members up to %d: age %d, want %d", tc.nextOffset, got, tc.want)
		}
	}
}
