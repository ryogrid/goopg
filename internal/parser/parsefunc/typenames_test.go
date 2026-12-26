package parsefunc

import (
	"testing"

	"github.com/goopg/goopg/internal/parser/sqlkeywords"
)

// TestCatalogTypeNames: sqlkeywords, which the parser can import, has the names of
// all types of pg_catalog.
func TestCatalogTypeNames(t *testing.T) {
	c := NewCatalog(nil)
	n := 0
	for oid, info := range c.types {
		if info.TypType == 'c' || info.Subscript == 'a' && info.Elem != 0 && info.Name[0] == '_' {
			continue
		}
		if n++; !sqlkeywords.IsCatalogTypeName(info.Name) {
			t.Errorf("%s (%d) is not in the list", info.Name, oid)
		}
	}
	if n < 80 {
		t.Errorf("only %d types", n)
	}
	if sqlkeywords.IsCatalogTypeName("integer") || !sqlkeywords.IsBuiltinTypeName("integer[]") || sqlkeywords.IsBuiltinTypeName("mood") {
		t.Error("integer is a name that goopg uses, but not one in pg_type")
	}
}
