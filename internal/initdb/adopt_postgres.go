package initdb

import (
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage"
)

// adoptPostgresCluster records the capabilities of a cluster that a PostgreSQL
// server made, before goopg opens it for the first time. Without the marker
// file it would pass for a cluster of a goopg from before those formats: NULL
// keys would be left out of its indexes, and money, macaddr and the like read
// and written in goopg's old form.
func adoptPostgresCluster(dataDir string) error {
	if _, err := goopgFeaturesRaw(dataDir); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if pg, err := madeByPostgres(dataDir); err != nil || !pg {
		return err
	}
	return addGoopgFeature(dataDir, catalog.NullKeyedIndexEntriesFeature, storage.HeapLinePointerLifecycleFeature,
		catalog.FixedLengthGeoTidFeature, catalog.FixedLengthMoneyFeature, catalog.FixedLengthAclItemFeature,
		catalog.ExpressionIndexTupleKeysFeature, enumOIDsFeature, compositeTuplesFeature, rangeBoundsFeature)
}

// madeByPostgres looks at pg_class_relname_nsp_index of template1: PostgreSQL
// stores its names as cstrings, goopg's initdb in their full width. If the
// index has moved to another file the answer is no.
func madeByPostgres(dataDir string) (bool, error) {
	f, err := os.Open(filepath.Join(dataDir, "base", "1", "2663"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close()
	page := make(storage.Page, storage.BlockSize)
	if _, err := f.ReadAt(page, storage.BlockSize); errors.Is(err, io.EOF) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	n, err := storage.PageLinePointerCount(page)
	if err != nil {
		return false, nil // not a page of either
	}
	const indexVarMask = 0x4000
	item, err := storage.PageGetItemRawAllowDead(page, uint16(n))
	return err == nil && len(item) > 8 && binary.LittleEndian.Uint16(item[6:])&indexVarMask != 0, nil
}
