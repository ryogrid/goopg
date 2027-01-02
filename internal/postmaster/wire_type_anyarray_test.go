package postmaster

import (
	"testing"

	"github.com/goopg/goopg/internal/catalog"
)

// TestWireTypeAnyarray: a column declared anyarray (pg_attribute.attmissingval,
// pg_stats' value columns) is sent as anyarray, OID 2277, with length -1, as
// PG's RowDescription does; the other polymorphic pseudo-types still fall back
// to text, since no result column has them. M0150-0134.
func TestWireTypeAnyarray(t *testing.T) {
	if got := wireTypeOID(nil, 0, catalog.Type{Name: "anyarray"}); got != 2277 {
		t.Errorf("wireTypeOID(anyarray) = %d, want 2277", got)
	}
	for _, name := range []string{"anyelement", "anycompatiblearray", "any", "unknown"} {
		if got := wireTypeOID(nil, 0, catalog.Type{Name: name}); got != catalog.OIDText {
			t.Errorf("wireTypeOID(%s) = %d, want text", name, got)
		}
	}
}
