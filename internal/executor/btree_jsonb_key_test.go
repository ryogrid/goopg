package executor

import (
	"bytes"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
)

// The keys must sort as jsonb_cmp does, also when more columns follow.
func TestJSONBKeySortsLikeJSONBCompare(t *testing.T) {
	values := []string{`null`, `true`, `false`, `0`, `-0`, `1`, `1.0`, `1.00`, `-1`, `-10`, `1.5`, `1e3`, `1000`, `1e-3`, `99999999999999999999999`,
		`""`, `"a"`, `"ab"`, `"a\u0001"`, `"b"`, `"é"`, `[]`, `{}`, `[null]`, `[[]]`, `[{}]`, `[1]`, `[1.0]`, `["a"]`, `[true]`, `[1, 2]`, `[1, 10]`, `[[1], 2]`, `[[1, 2]]`,
		`{"a": 1}`, `{"a": 1.0}`, `{"b": 0}`, `{"aa": 0}`, `{"a": null}`, `{"a": {}}`, `{"a": []}`, `{"b": 1, "a": 2}`, `{"a": 2, "b": 1}`, `{"b": 1, "aa": 1}`, `{"c": 1, "aa": 1}`}
	col := &catalog.Column{Name: "d", Type: catalog.Type{Name: "jsonb"}}
	key := func(s string) []byte {
		k, err := encodeBTreeKeyForColumn(nil, NewStringDatum(s), col, 0)
		if err != nil {
			t.Fatalf("%s: %v", s, err)
		}
		return k
	}
	for _, a := range values {
		for _, b := range values {
			want, err := jsonbCompare(a, b)
			if err != nil {
				t.Fatal(err)
			}
			for _, tail := range []byte{0x00, 0xff} {
				ka, kb := key(a), key(b)
				if want != 0 {
					ka, kb = append(ka, tail), append(kb, 0xff-tail)
				}
				if got := bytes.Compare(ka, kb); got != want {
					t.Errorf("%s and %s: keys compare as %d, jsonb_cmp says %d", a, b, got, want)
				}
			}
		}
	}
}
