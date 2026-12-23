package executor

import (
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/utils/adt/array"
)

// An array column is its "{…}" text from the heap decode on, with the elements in the
// canonical style. The output function gives it the session's.
//
// Expected strings are PostgreSQL 18.3's, captured live. M0119-0006.

func tstzArrayCol() catalog.Column {
	return catalog.Column{Name: "c", Type: catalog.Type{Name: "timestamptz", IsArray: true}}
}

// TestArrayOutputHonoursSessionStyle: the same stored blob, read under four sessions,
// has the four texts of PG.
func TestArrayOutputHonoursSessionStyle(t *testing.T) {
	col := tstzArrayCol()
	const lit = `{"2020-06-15 10:00:00+00","2020-01-15 10:00:00+00"}`
	blob, err := encodeArrayValuePG(col.Type, NewStringDatum(lit))
	if err != nil {
		t.Fatalf("heap encode: %v", err)
	}
	cases := []struct {
		name string
		st   OutputStyle
		want string
	}{
		{"default (UTC/ISO)", OutputStyle{DateStyle: "ISO", DateOrder: "MDY", Zone: "UTC"},
			`{"2020-06-15 10:00:00+00","2020-01-15 10:00:00+00"}`},
		{"Asia/Kolkata ISO", OutputStyle{DateStyle: "ISO", DateOrder: "MDY", Zone: "Asia/Kolkata"},
			`{"2020-06-15 15:30:00+05:30","2020-01-15 15:30:00+05:30"}`},
		{"America/Los_Angeles ISO (DST both sides)", OutputStyle{DateStyle: "ISO", DateOrder: "MDY", Zone: "America/Los_Angeles"},
			`{"2020-06-15 03:00:00-07","2020-01-15 02:00:00-08"}`},
		{"Postgres MDY + LA", OutputStyle{DateStyle: "Postgres", DateOrder: "MDY", Zone: "America/Los_Angeles"},
			`{"Mon Jun 15 03:00:00 2020 PDT","Wed Jan 15 02:00:00 2020 PST"}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d, _, err := decodeArrayValuePGStyled(col.Type, blob, array.DefaultOutputStyle())
			if err != nil {
				t.Fatalf("heap decode: %v", err)
			}
			if got := outputTextStyled(nil, col.Type, d, &c.st); got != c.want {
				t.Errorf("output = %q, want %q", got, c.want)
			}
		})
	}
}

// TestArrayOutputStyleOnlyNamesRoles: what a scan decodes does not depend on the
// session, except for the names of the roles in an aclitem, which is text.
func TestArrayOutputStyleOnlyNamesRoles(t *testing.T) {
	if st := arrayOutputStyle(nil); st.RegOut != nil {
		t.Error("RegOut without a catalog")
	}
	st := arrayOutputStyle(regCopyCat(t))
	if st.RegOut == nil || !st.RegAsOID {
		t.Errorf("RegOut bound = %v, RegAsOID = %v, want both", st.RegOut != nil, st.RegAsOID)
	}
}

// TestColsHaveArray pins the cost guard: only a scan of a relation with an aclitem
// column resolves the style.
func TestColsHaveArray(t *testing.T) {
	cols := []catalog.Column{
		{Name: "a", Type: catalog.Type{Name: "int4"}},
		{Name: "b", Type: catalog.Type{Name: "timestamptz"}},
		tstzArrayCol(),
	}
	if colsHaveArray(cols) {
		t.Error("colsHaveArray = true without an aclitem column")
	}
	if !colsHaveArray(append(cols, catalog.Column{Name: "acl", Type: catalog.Type{Name: "aclitem", IsArray: true}})) {
		t.Error("colsHaveArray = false with an aclitem[] column")
	}
}
