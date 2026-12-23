package executor

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
)

// A catalog column that refers to pg_attribute.attnum has to be in the list of
// what DROP COLUMN renumbers.
func TestRenumberedCatalogsAreComplete(t *testing.T) {
	names := map[uint32]string{
		2604: "pg_attrdef", 2606: "pg_constraint", 2610: "pg_index", 2619: "pg_statistic",
		2620: "pg_trigger", 3350: "pg_partitioned_table", 3381: "pg_statistic_ext",
	}
	found := 0
	for _, fk := range sysFKRelationships {
		if fk.PKTable != catalog.AttributeRelationId {
			continue
		}
		for i, col := range fk.PKCols {
			if strings.TrimSpace(col) != "attnum" {
				continue
			}
			found++
			if names[fk.FKTable] == "" {
				t.Errorf("catalog %d refers to pg_attribute.attnum and is not known here", fk.FKTable)
				continue
			}
			name := names[fk.FKTable] + "." + strings.TrimSpace(fk.FKCols[i])
			if _, ok := renumberedCatalogs[name]; !ok {
				t.Errorf("DROP COLUMN does not renumber %s", name)
			}
		}
	}
	if found < 8 {
		t.Errorf("only %d references to pg_attribute.attnum", found)
	}
}
