package initdb

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
)

// Older versions wrote the schema of a function without its quotes, and other
// expressions as something that nothing can read. The first is understood, the
// second is an error where the default is needed; both gave NULL.
func TestDefaultsOfOlderVersions(t *testing.T) {
	cat := catalog.NewInMemory()
	cat.RegisterSchema("S x")
	e := parseUnquotedDefault(cat, "S x.dflt(1)", catalog.DefaultDBOid)
	if e == nil || catalog.FormatExprForAttrdef(e) != `"S x".dflt(1)` {
		t.Errorf("S x.dflt(1) reads as %v", e)
	}
	if e := parseUnquotedDefault(cat, "&{12 0xc000 false}", catalog.DefaultDBOid); e != nil {
		t.Errorf("garbage reads as %v", e)
	}
	bad := catalog.UnreadableDefault("public.t", "c", "&{12}")
	if text := catalog.FormatExprForAttrdef(bad); text != "&{12}" {
		t.Errorf("the text became %q", text)
	}
	if _, err := optimizer.ResolveColumnDefault(bad, cat); err == nil || !strings.Contains(err.Error(), `the default of column "c" of table public.t cannot be read`) {
		t.Errorf("using it: %v", err)
	}
}
