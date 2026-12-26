package multixact

import (
	"errors"
	"testing"
)

func TestWraparoundLimits(t *testing.T) {
	const half = ^uint32(0) >> 1
	two := set(5, 2)
	for _, tc := range []struct {
		name string
		at   Counters
		want *WraparoundError
	}{
		{"the last id", Counters{Next: MultiXactId(1 + half - 3000000 - 1), NextOffset: 50, Oldest: 1, OldestDB: 5}, nil},
		{"no id left", Counters{Next: MultiXactId(1 + half - 3000000), NextOffset: 50, Oldest: 1, OldestDB: 5}, &WraparoundError{OldestDB: 5}},
		{"after the oldest has moved on", Counters{Next: MultiXactId(1 + half - 3000000), NextOffset: 50, Oldest: 2, OldestDB: 5}, nil},
		{"no place for members", Counters{Next: 900, NextOffset: ^uint32(0) - membersPerSegment - 1, Oldest: 1, OldestDB: 5}, &WraparoundError{OldestDB: 5, Members: 2, Left: 1}},
		{"place for the last members", Counters{Next: 900, NextOffset: ^uint32(0) - membersPerSegment - 2, Oldest: 1, OldestDB: 5}, nil},
	} {
		dir := t.TempDir()
		// The oldest one has its members at offset 1.
		if _, err := openFiles(t, dir, 1, 1).CreateFromMembers(set(3, 2)); err != nil {
			t.Fatal(err)
		}
		s, err := Open(dir, tc.at)
		if err != nil {
			t.Fatal(err)
		}
		_, err = s.CreateFromMembers(two)
		var got *WraparoundError
		if errors.As(err, &got); (got == nil) != (tc.want == nil) || got != nil && *got != *tc.want || got == nil && err != nil {
			t.Errorf("%s: %v, want %v", tc.name, err, tc.want)
		}
	}
	for _, tc := range []struct {
		boundary, start, distance uint32
		want                      bool
	}{
		{100, 10, 89, false},
		{100, 10, 90, true},
		{100, 200, 50, false},
		{100, ^uint32(0), 50, false},
		{100, ^uint32(0), 100, true},
		{100, 10, ^uint32(0) - 5, true},
	} {
		if got := offsetWouldWrap(tc.boundary, tc.start, tc.distance); got != tc.want {
			t.Errorf("offsetWouldWrap(%d, %d, %d) = %t", tc.boundary, tc.start, tc.distance, got)
		}
	}
}
