package initdb

import (
	"testing"

	"github.com/goopg/goopg/internal/catalog"
)

func TestIndexKeyFits(t *testing.T) {
	tbl := &catalog.Table{Columns: []catalog.Column{{Name: "a"}, {Name: "b", NotNull: true}, {Name: "c"}}}
	for _, c := range []struct {
		name    string
		key     []int16
		nKeys   int
		primary bool
		con     []int16
		want    bool
	}{
		{"plain", []int16{1, 3}, 2, false, nil, true},
		{"expression", []int16{0, 3}, 2, false, nil, true},
		{"behind the last column", []int16{4}, 1, false, nil, false},
		{"include behind the last column", []int16{1, 4}, 1, false, nil, false},
		{"primary key", []int16{2, 1}, 1, true, nil, true},
		{"primary key on a nullable column", []int16{1}, 1, true, nil, false},
		{"as its constraint", []int16{3, 1}, 1, false, []int16{3}, true},
		{"not as its constraint", []int16{3}, 1, false, []int16{2}, false},
	} {
		if got := indexKeyFits(tbl, c.key, c.nKeys, c.primary, c.con); got != c.want {
			t.Errorf("%s: %t, want %t", c.name, got, c.want)
		}
	}
}
