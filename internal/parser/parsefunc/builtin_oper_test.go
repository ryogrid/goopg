package parsefunc

import (
	"testing"

	"github.com/goopg/goopg/internal/catalog"
)

// builtinOper must give an operator with an unknown argument as the list of
// candidates does (binary_oper_exact).
func TestBuiltinOperUnknownArgument(t *testing.T) {
	c := NewCatalog(catalog.NewInMemory())
	n := 0
	for name, opers := range c.operByName {
		cands := c.operators(name, 'b')
		for _, o := range opers {
			if o.Kind != 'b' {
				continue
			}
			for _, in := range [][2]uint32{{o.Left, UnknownOID}, {UnknownOID, o.Right}} {
				typ := in[0]
				if typ == UnknownOID {
					typ = in[1]
				}
				if got, want := c.builtinOper(name, in[0], in[1]), exactOper(cands, typ, typ); got != want {
					t.Errorf("%s(%d, %d) = %d, want %d", name, in[0], in[1], got, want)
				}
				n++
			}
		}
	}
	if n == 0 {
		t.Fatal("no operators")
	}
}
