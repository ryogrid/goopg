package nodes

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// TestTableQualRoundTrip: every policy expression is stored as a node tree PG
// can parse and reads back unchanged: as PG stores it when goopg can write
// that, else as `false AND '<text>' IS NOT NULL`. M0149-0122.
func TestTableQualRoundTrip(t *testing.T) {
	rel := &RelationInfo{Relid: 16384, Relname: "t", Relkind: 'r', Columns: []ColumnInfo{
		{Name: "id", Attno: 1, TypeOID: OidInt4, Typmod: -1},
		{Name: "owner", Attno: 2, TypeOID: OidText, Typmod: -1, Collation: DefaultCollationOid},
	}}
	names := []string{"id", "owner"}
	for _, tc := range []struct {
		sql    string
		rel    *RelationInfo
		native bool
	}{
		{"id > 1", rel, true},
		{"id > 1 AND owner IS NOT NULL", rel, true},
		{"true", rel, true},
		{"id > 1", nil, false},
		{"id IN (1, 2)", rel, false},
		{"owner = current_user", rel, true},
		{"EXISTS (SELECT 1 FROM x WHERE x.a = 'it''s é')", rel, false},
		{"id", rel, false}, // not boolean
		// A user expression of the second form's shape is not mistaken for it.
		{"false AND 'id > 1' IS NOT NULL", rel, false},
	} {
		e, err := parser.ParseExpr(tc.sql)
		if err != nil {
			t.Fatal(err)
		}
		s := EncodeTableQual(e, tc.sql, tc.rel)
		if !strings.HasPrefix(s, "{") {
			t.Errorf("%s: not a node tree: %s", tc.sql, s)
		}
		back, src, err := DecodeTableQual(s, names)
		if err != nil {
			t.Errorf("%s: %v", tc.sql, err)
			continue
		}
		if native := src == ""; native != tc.native {
			t.Errorf("%s: stored natively = %v, want %v", tc.sql, native, tc.native)
		}
		if !tc.native {
			if src != tc.sql {
				t.Errorf("text %q, want %q", src, tc.sql)
			}
		} else if got, want := catalog.FormatExprForAttrdef(back), catalog.FormatExprForAttrdef(e); got != want {
			t.Errorf("%s: read back %s, want %s", tc.sql, got, want)
		}
	}
	if _, _, err := DecodeTableQual("id > 1", names); err == nil {
		t.Error("plain SQL text is accepted")
	}
}
