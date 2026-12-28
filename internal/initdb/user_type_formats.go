package initdb

import (
	"fmt"

	"github.com/goopg/goopg/internal/catalog"
)

const (
	// enumOIDsFeature says that the values of enum types are stored as the OIDs of
	// their labels. Earlier versions stored the labels.
	enumOIDsFeature = "enum-oids"
	// compositeTuplesFeature says that composite values are stored as tuples. Earlier
	// versions stored their text.
	compositeTuplesFeature = "composite-tuples"
	// rangeBoundsFeature says that ranges and multiranges are stored with their bounds in
	// stored form. Earlier versions stored their text.
	rangeBoundsFeature = "range-bounds"
)

// checkUserTypeFormats refuses a data directory with values that this version
// would read wrongly. One of an earlier version without such types can be used;
// record says to note in it that later ones have the format of this version.
func checkUserTypeFormats(dataDir string, cat *catalog.InMemory, record bool) error {
	have := readGoopgFeatures(dataDir)
	if len(have) == 0 {
		return nil
	}
	refuse := func(what, name string) error {
		return fmt.Errorf("goopg: database files are incompatible with server: "+
			"the data directory was initialized by an earlier version, which stored the values of %s types such as \"%s\" in another format; "+
			"dump it with that version and load the dump into a new data directory", what, name)
	}
	var missing []string
	if !have[enumOIDsFeature] {
		if enums := cat.AllEnums(); len(enums) > 0 {
			return refuse("enum", enums[0].Name)
		}
		missing = append(missing, enumOIDsFeature)
	}
	if !have[compositeTuplesFeature] {
		if name := cat.UsedRowType(); name != "" {
			return refuse("composite", name)
		}
		missing = append(missing, compositeTuplesFeature)
	}
	if !have[rangeBoundsFeature] {
		if name := cat.UsedRangeType(); name != "" {
			return refuse("range", name)
		}
		missing = append(missing, rangeBoundsFeature)
	}
	if !record || len(missing) == 0 {
		return nil
	}
	return addGoopgFeature(dataDir, missing...)
}
