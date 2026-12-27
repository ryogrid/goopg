package executor

import "github.com/goopg/goopg/internal/catalog"

// testEnumDatum is a label at a place in the order of its type.
func testEnumDatum(order float64, label string) Datum {
	return NewEnumDatum(&catalog.EnumValue{Label: label, SortOrder: order, OID: 16400 + 2*uint32(2*order)})
}
