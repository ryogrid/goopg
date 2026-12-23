package multixact

import (
	"bytes"
	"encoding/hex"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/goopg/goopg/internal/storage"
)

func openAt(t *testing.T, dir string, next MultiXactId, offset uint32) *Store {
	t.Helper()
	s, err := Open(dir, next, offset)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// set gives n members; the last one is an updater.
func set(first uint32, n int) []Member {
	var out []Member
	for i := range n {
		out = append(out, Member{Xid: storage.TransactionID(first + uint32(i)), Status: Status(i % 2)})
	}
	out[n-1].Status = StatusUpdate
	return out
}

func create(t *testing.T, s *Store, members []Member) MultiXactId {
	t.Helper()
	id, err := s.CreateFromMembers(members)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func wantMembers(t *testing.T, s *Store, id MultiXactId, want []Member) {
	t.Helper()
	if got, ok := s.Members(id); !ok || !reflect.DeepEqual(got, want) {
		t.Fatalf("members of %d: %v %v, want %v", id, got, ok, want)
	}
}

// The files are those that PostgreSQL 18.3 has after the same two multis.
func TestFilesHavePostgresLayout(t *testing.T) {
	dir := t.TempDir()
	s := openAt(t, dir, 1, 0)
	create(t, s, []Member{{0x101, StatusForKeyShare}, {0x102, StatusNoKeyUpdate}})
	create(t, s, []Member{{0x103, StatusForShare}, {0x104, StatusForShare}, {0x105, StatusUpdate}})
	for file, want := range map[string]string{
		// multis 1, 2 and the next one start at 1, 3 and 6
		"offsets": "00000000" + "01000000" + "03000000" + "06000000" + "00000000",
		"members": "00000401" + "00000000" + "01010000" + "02010000" + "03010000" +
			"01050000" + "04010000" + "05010000" + "00000000" + "00000000",
	} {
		b, err := os.ReadFile(filepath.Join(dir, "pg_multixact", file, "0000"))
		if err != nil {
			t.Fatal(err)
		}
		w, _ := hex.DecodeString(want)
		if len(b) != storage.BlockSize || !bytes.Equal(b[:len(w)], w) {
			t.Errorf("%s: %d bytes, %x, want %x", file, len(b), b[:len(w)], w)
		}
	}
}

// Multis outlive the store, also those made after the last checkpoint: next and
// offset are then too low in pg_control.
func TestStoreReopened(t *testing.T) {
	for _, tc := range []struct {
		name   string
		next   MultiXactId
		offset uint32
	}{
		{"first ids", 1, 0},
		{"over a page and a segment of offsets", offsetsPerPage*pagesPerSegment - 100, 77},
		{"over a segment of members", 50, membersPerPage*pagesPerSegment - 500},
		{"wraparound of both", ^MultiXactId(0) - 100, ^uint32(0) - 500},
		{"offset 0 is the end of a multi", 9, ^uint32(0) - 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			s := openAt(t, dir, tc.next, tc.offset)
			want := map[MultiXactId][]Member{}
			for i := range 300 {
				members := set(uint32(1000*i+3), 2+i%9)
				want[create(t, s, members)] = members
			}
			if err := s.Sync(); err != nil {
				t.Fatal(err)
			}
			if len(want) != 300 {
				t.Fatalf("%d ids for 300 sets", len(want))
			}
			again := openAt(t, dir, tc.next, tc.offset)
			n1, o1, _ := s.Counters()
			if n2, o2, _ := again.Counters(); n1 != n2 || o1 != o2 {
				t.Fatalf("next %d at %d, want %d at %d", n2, o2, n1, o1)
			}
			for id, members := range want {
				wantMembers(t, again, id, members)
			}
			if id := create(t, again, set(7, 3)); uint32(id) != n1 {
				t.Fatalf("new id %d, want %d", id, n1)
			}
		})
	}
}

// What is left of an earlier use after the next id is not taken for multis.
func TestStoreTrimsOffsets(t *testing.T) {
	dir := t.TempDir()
	s := openAt(t, dir, 10, 0)
	if err := s.files.setOffset(13, 4711); err != nil {
		t.Fatal(err)
	}
	create(t, s, set(100, 2))
	create(t, s, set(200, 2))
	if next := openAt(t, dir, 10, 0).Next(); next != 12 {
		t.Fatalf("next id %d, want 12", next)
	}
}

// Memory has only some of the multis.
func TestStoreMemoryIsBounded(t *testing.T) {
	s := openAt(t, t.TempDir(), 1, 0)
	first := create(t, s, set(5, 2))
	for i := range 3 * cacheSize {
		create(t, s, set(uint32(10+3*i), 2))
	}
	if n := len(s.cur.byID) + len(s.old.byID); n > 2*cacheSize {
		t.Fatalf("%d multis in memory", n)
	}
	wantMembers(t, s, first, set(5, 2))
}

// A directory of a goopg that had its multis in memory only: the ids in its rows
// are unknown, and stay so.
func TestUnknownMultis(t *testing.T) {
	dir := t.TempDir()
	s := openAt(t, dir, 20, 0)
	for range 2 {
		for _, id := range []MultiXactId{0, 1, 19, 20, 21, 1 << 30} {
			if m, ok := s.Members(id); ok {
				t.Errorf("multi %d: %v", id, m)
			}
		}
	}
	id := create(t, s, set(5, 2))
	if id != 20 {
		t.Fatalf("id %d", id)
	}
	wantMembers(t, s, id, set(5, 2))
	if _, ok := openAt(t, dir, 20, 0).Members(19); ok {
		t.Error("multi 19 is known")
	}
}
