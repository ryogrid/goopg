package initdb

import (
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/storage"
)

// attributeTail are the columns of pg_attribute past its fixed part that a
// column needs back. attacl is reloadColumnACLs'.
var attributeTail = func() (t struct{ statTarget, options, fdwOptions, missingVal int }) {
	cols := executor.PGAttributeColumnsPG18()
	t.statTarget, t.options = columnIndex(cols, "attstattarget"), columnIndex(cols, "attoptions")
	t.fdwOptions, t.missingVal = columnIndex(cols, "attfdwoptions"), columnIndex(cols, "attmissingval")
	return t
}()

// hasAttributeTail spares nearly every row of pg_attribute the full decode.
func hasAttributeTail(ht storage.HeapTuple) bool {
	natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
	for _, i := range []int{attributeTail.statTarget, attributeTail.options, attributeTail.fdwOptions, attributeTail.missingVal} {
		if i < natts && (i/8 >= len(ht.Bitmap) || ht.Bitmap[i/8]&(1<<(i%8)) != 0) {
			return true
		}
	}
	return false
}

func readAttributeTail(row *catalog.PGAttributeRow, ht storage.HeapTuple) error {
	cols := executor.PGAttributeColumnsPG18()
	d := make(executor.Row, len(cols))
	natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
	if err := executor.DecodeRowIntoMctxPGTuple(d, cols, ht.Data, ht.Bitmap, natts, nil); err != nil {
		return err
	}
	if v := d[attributeTail.statTarget]; !v.IsNull() && v.Int >= 0 {
		n := int(v.Int)
		row.StatTarget = &n
	}
	if v := d[attributeTail.options]; !v.IsNull() {
		row.Options = strings.Clone(v.StringValue())
	}
	if v := d[attributeTail.fdwOptions]; !v.IsNull() {
		row.FDWOptions = strings.Clone(v.StringValue())
	}
	if v := d[attributeTail.missingVal]; !v.IsNull() && row.AttHasMissing {
		row.MissingVal = strings.Clone(v.StringValue())
	}
	return nil
}

func optionsFromLiteral(lit string) []string {
	return decodeOptions(executor.NewStringDatum(lit))
}

// columnCollation is the COLLATE clause of a column, "" if it has its type's
// collation.
func columnCollation(cat *catalog.InMemory, row catalog.PGAttributeRow) string {
	if row.AttCollation == 0 || row.AttCollation == executor.TypeCollation(cat, row.AttTypID) {
		return ""
	}
	return cat.ResolveIndexColumnCollationName(row.AttCollation)
}

// tableOfHeapRow finds the table that a row in heapDBOid's catalogs is about.
// CREATE DATABASE keeps the OIDs of the template's tables, so an OID alone may
// name a table in several databases. The other databases are searched only for
// rows that older versions stored in the default one.
func tableOfHeapRow(cat *catalog.InMemory, oid, heapDBOid uint32) (*catalog.Table, uint32, bool) {
	db := catalog.NamespaceDBOid(heapDBOid)
	if t, ok := cat.LookupTableByOID(oid, db); ok {
		return t, db, true
	}
	return cat.LookupTableByOIDAllDBs(oid)
}
