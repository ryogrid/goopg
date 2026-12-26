package optimizer

import (
	"testing"

	"github.com/goopg/goopg/internal/catalog"
)

// provesUnique has the index tests of relation_has_unique_index_for and
// get_relation_info.
func TestProvesUnique(t *testing.T) {
	ok := catalog.Index{Unique: true, Columns: []string{"a"}}
	if !provesUnique(&ok, false) {
		t.Fatal("a plain unique index must prove uniqueness")
	}
	if provesUnique(&ok, true) {
		t.Fatal("the index of an inheritance parent says nothing about the children")
	}
	for name, mod := range map[string]func(*catalog.Index){
		"not unique":       func(i *catalog.Index) { i.Unique = false },
		"deferrable":       func(i *catalog.Index) { i.Deferrable = true },
		"partial":          func(i *catalog.Index) { i.HasPredicate = true },
		"expression key":   func(i *catalog.Index) { i.Columns = []string{"a", ""} },
		"user's own class": func(i *catalog.Index) { i.ColOpClasses = []string{"my_ops"} },
	} {
		idx := ok
		mod(&idx)
		if provesUnique(&idx, false) {
			t.Errorf("%s: proven unique", name)
		}
	}
	ok.ColOpClasses = []string{"text_pattern_ops"}
	if !provesUnique(&ok, false) {
		t.Error("text_pattern_ops has the equality of text_ops")
	}
}

func TestSameBtreeFamily(t *testing.T) {
	ty := func(n string) catalog.Type { return catalog.Type{Name: n} }
	for _, c := range []struct {
		a, b catalog.Type
		want bool
	}{
		{ty("int4"), ty("int8"), true},
		{ty("int2"), ty("integer"), true},
		{ty("numeric"), ty("numeric"), true},
		{ty("text"), ty("varchar"), true},
		{ty("date"), ty("timestamptz"), true},
		{ty("uuid"), ty("uuid"), true},
		{ty("int4"), ty("numeric"), false},
		{ty("int8"), ty("float8"), false},
		{ty("text"), ty("bpchar"), false},
		{ty("int4"), catalog.Type{Name: "int4", IsArray: true}, false},
		{ty(""), ty("int4"), false},
	} {
		if got := sameBtreeFamily(c.a, c.b); got != c.want {
			t.Errorf("sameBtreeFamily(%v, %v) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}
