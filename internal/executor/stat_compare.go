package executor

import (
	"bytes"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
)

func init() { optimizer.CompareStatValues = compareStatValues }

// compareStatValues is optimizer.CompareStatValues.
func compareStatValues(typeName, a, b string) (int, bool) {
	switch {
	case typeName == "interval":
		x, errA := encodeIntervalBTreeKey(NewStringDatum(a), "", -1)
		y, errB := encodeIntervalBTreeKey(NewStringDatum(b), "", -1)
		return bytes.Compare(x, y), errA == nil && errB == nil
	case slices.Contains([]string{"jsonb", "inet", "cidr", "timetz", "macaddr", "macaddr8"}, typeName), catalog.IsBuiltinRangeType(typeName):
	default:
		return 0, false
	}
	c, err := statCompare(catalog.Type{Name: typeName}, nil)(NewStringDatum(a), NewStringDatum(b))
	return c, err == nil
}
