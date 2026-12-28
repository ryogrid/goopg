package executor

import (
	"log/slog"

	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage"
)

// ReadDatabaseLocale reads the locale of a database from its row in pg_database.
func ReadDatabaseLocale(pool *storage.Pool, mgr *transam.Manager, rowOid uint32) (l catalog.DatabaseLocale, found bool) {
	if !pool.Exists(pgDatabaseRel()) { // reading would create it
		return l, false
	}
	cols := catalog.PgDatabaseColumnsPG18()
	s := frozenStore{pool: pool, mgr: mgr}
	err := s.forEach(pgDatabaseRel(), false, func(slot *storage.Slot, line uint16, data []byte) (bool, error) {
		if len(data) < 4 || pgDatabaseTupleOID(data) != rowOid {
			return false, nil
		}
		tup, err := storage.PageGetHeapTuple(slot.Page(), line)
		if err != nil {
			return false, err
		}
		row := make(Row, len(cols))
		if err := DecodeRowIntoMctxPGTuple(row, cols, tup.Data, tup.Bitmap, int(tup.Header.Infomask2&0x07FF), nil); err != nil {
			return false, err
		}
		text := func(i int) string {
			if row[i].IsNull() {
				return ""
			}
			return string([]byte(row[i].StringValue())) // the value may lie in the page
		}
		l = catalog.DatabaseLocale{Provider: 'c', Collate: text(pgDatabaseCollateOrdinal), Ctype: text(pgDatabaseCollateOrdinal + 1), Locale: text(pgDatabaseCollateOrdinal + 2)}
		if p := text(pgDatabaseProviderOrdinal); p != "" {
			l.Provider = p[0]
		}
		found = true
		return true, nil
	})
	if err != nil {
		slog.Warn("cannot read pg_database", "err", err)
	}
	return l, found && err == nil
}

// setDatabaseLocale puts the locale into a new row of pg_database.
func setDatabaseLocale(row Row, l catalog.DatabaseLocale) {
	row[pgDatabaseProviderOrdinal] = NewStringDatum(string(l.Provider))
	row[pgDatabaseCollateOrdinal] = NewStringDatum(l.Collate)
	row[pgDatabaseCollateOrdinal+1] = NewStringDatum(l.Ctype)
	if row[pgDatabaseCollateOrdinal+2] = NullDatum; l.Locale != "" {
		row[pgDatabaseCollateOrdinal+2] = NewStringDatum(l.Locale)
	}
}
