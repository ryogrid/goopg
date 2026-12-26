package executor

import (
	"bytes"
	"testing"

	"github.com/goopg/goopg/internal/storage"
)

// index_form_tuple's form of one text key: a short varlena up to 126 bytes, a
// long one from there on.
func TestTextIndexKey(t *testing.T) {
	for _, n := range []int{0, 1, 125, 126, 127, 300} {
		key := string(bytes.Repeat([]byte("k"), n))
		tup := buildIndexTupleTextKey(storage.ItemPointer{Block: 1, Offset: 2}, key)
		if len(tup)%8 != 0 {
			t.Errorf("%d bytes: tuple of %d bytes", n, len(tup))
		}
		if got := string(indexKeyText(tup[sysIndexTupleHoff:])); got != key {
			t.Errorf("%d bytes: read back %d", n, len(got))
		}
		if long := tup[sysIndexTupleHoff]&1 == 0; long != (n > 126) {
			t.Errorf("%d bytes: long header %v", n, long)
		}
	}
	name := func(s string) []byte { return buildIndexTupleTextKey(storage.ItemPointer{}, s)[sysIndexTupleHoff:] }
	if cmpKeyText(name("a"), name("ab")) >= 0 || cmpKeyText(name("b"), name("ab")) <= 0 || cmpKeyText(name("x.y"), name("x.y")) != 0 {
		t.Error("order of text keys")
	}
}
