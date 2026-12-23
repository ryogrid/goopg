package executor

import (
	"bytes"
	"encoding/binary"
	"math/rand"
	"testing"

	"github.com/goopg/goopg/internal/access/nbtree"
	"github.com/goopg/goopg/internal/storage"
)

// textOrder is a stand-in for the text comparison an earlier version made of
// the bytes of an integer key.
func textOrder(a, b []byte) int { return bytes.Compare(a, b) }

func TestBtreeIsOrdered(t *testing.T) {
	mgr := storage.NewManager(storage.ManagerConfig{DataDir: t.TempDir()})
	pool, err := storage.NewPool(mgr, storage.PoolConfig{Slots: 512})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pool.Close(); _ = mgr.Close() }()
	desc := func(cmp func(a, b []byte) int) *nbtree.PGIndexKeyDesc {
		return &nbtree.PGIndexKeyDesc{Attrs: []nbtree.PGKeyAttr{{
			PGIndexAttr: nbtree.PGIndexAttr{Len: 4, ByVal: true, AlignBy: 4, Storage: 'p'}, Compare: cmp}}}
	}
	integer, text := desc(nbtree.PGCompareInt4), desc(textOrder)
	insert := func(rel storage.RelFileNode, d *nbtree.PGIndexKeyDesc, k int32) {
		t.Helper()
		tree, err := nbtree.OpenWithOptions(pool, rel, nbtree.Options{KeyDesc: d})
		if err != nil {
			t.Fatal(err)
		}
		v := make([]byte, 4)
		binary.LittleEndian.PutUint32(v, uint32(k))
		tid := storage.ItemPointer{Block: storage.BlockNumber(k / 200), Offset: uint16(k%200 + 1)}
		key, err := nbtree.FormPGIndexTuple(d.Physical(), [][]byte{v}, []bool{false}, tid)
		if err != nil {
			t.Fatal(err)
		}
		if err := tree.Insert(key, tid); err != nil {
			t.Fatal(err)
		}
	}
	ordered := func(rel storage.RelFileNode) bool {
		t.Helper()
		n, err := pool.NBlocks(rel)
		if err != nil {
			t.Fatal(err)
		}
		return btreeIsOrdered(func(blk storage.BlockNumber) (storage.Page, error) {
			s, err := pool.Pin(storage.BufferTag{Rel: rel, Block: blk})
			if err != nil {
				return nil, err
			}
			defer pool.Unpin(s)
			return bytes.Clone(s.Page()), nil
		}, n, nbtree.IndexFormatFor(integer))
	}
	const n = 20000
	keys := rand.New(rand.NewSource(1)).Perm(n)
	for i, c := range []struct {
		name  string
		build *nbtree.PGIndexKeyDesc
		late  *nbtree.PGIndexKeyDesc // inserts key n+77 afterwards
		want  bool
	}{
		{"built and extended as integers", integer, integer, true},
		{"built as text", text, nil, false},
		{"one entry inserted as text", integer, text, false},
	} {
		rel := storage.RelFileNode{DBOid: 1, RelOid: uint32(100 + i), Fork: storage.MainFork}
		if _, err := nbtree.CreateWithOptions(pool, rel, nbtree.Options{KeyDesc: c.build}); err != nil {
			t.Fatal(err)
		}
		if !ordered(rel) {
			t.Errorf("%s: an empty tree is not in order", c.name)
		}
		for _, k := range keys {
			insert(rel, c.build, int32(k))
		}
		if c.late != nil {
			if !ordered(rel) {
				t.Errorf("%s: not in order before the last insert", c.name)
			}
			insert(rel, c.late, n+77)
		}
		if got := ordered(rel); got != c.want {
			t.Errorf("%s: ordered %t, want %t", c.name, got, c.want)
		}
	}
}
